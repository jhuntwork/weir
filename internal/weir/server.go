package weir

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"
)

// asyncTools are the tools that can block for a long time. They run in their
// own goroutines so a later request, such as job_cancel, is still served.
// Every other request is handled inline, in arrival order, so a client may
// pipeline dependent calls such as job_start then job_get.
var asyncTools = map[string]bool{"run": true, "find": true, "report": true, "job_wait": true, "job_cancel": true, "log_query": true}

// maxInFlight bounds concurrently running async requests. A request beyond it
// is answered at once with busyMessage, so the reader never waits.
const maxInFlight = 16

// shutdownDrain is how long in-flight requests may keep running after stdin
// closes before they are cancelled.
var shutdownDrain = 10 * time.Second

// JSON-RPC 2.0 over stdio, per MCP spec.

type request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type serverInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type initializeResult struct {
	ProtocolVersion string     `json:"protocolVersion"`
	Capabilities    any        `json:"capabilities"`
	ServerInfo      serverInfo `json:"serverInfo"`
	Instructions    string     `json:"instructions,omitempty"`
}

// Tool is the public description sent to clients via tools/list.
type Tool struct {
	Name        string           `json:"name"`
	Description string           `json:"description"`
	InputSchema any              `json:"inputSchema"`
	Annotations *ToolAnnotations `json:"annotations,omitempty"`
}

// ToolAnnotations are the MCP hints a client uses to decide when to ask before
// calling a tool. They have to be true: weir may run any command, so run is not
// read-only, and a harness should be able to see that.
type ToolAnnotations struct {
	ReadOnlyHint    *bool `json:"readOnlyHint,omitempty"`
	DestructiveHint *bool `json:"destructiveHint,omitempty"`
	IdempotentHint  *bool `json:"idempotentHint,omitempty"`
	OpenWorldHint   *bool `json:"openWorldHint,omitempty"`
}

func ptr(b bool) *bool { return &b }

// annotationsFor is what each tool does to the world. run and job_start run
// arbitrary programs, so they are destructive and open-world. The read tools only
// read weir's own state or the file tree.
func annotationsFor(name string) *ToolAnnotations {
	switch name {
	case "run", "job_start":
		return &ToolAnnotations{ReadOnlyHint: ptr(false), DestructiveHint: ptr(true), OpenWorldHint: ptr(true)}
	case "job_cancel", "job_cleanup":
		return &ToolAnnotations{ReadOnlyHint: ptr(false), DestructiveHint: ptr(true), IdempotentHint: ptr(true), OpenWorldHint: ptr(false)}
	case "find", "report", "job_get", "job_wait", "job_list", "job_logs", "log_query", "log_list":
		return &ToolAnnotations{ReadOnlyHint: ptr(true), DestructiveHint: ptr(false), IdempotentHint: ptr(true), OpenWorldHint: ptr(false)}
	}
	return nil
}

// ToolResult is what MCP clients expect from tools/call.
type ToolResult struct {
	// Private metadata from the same snapshot used to render the answer.
	jobID, logID, outcome string
	stepViews             []StepView
	Content               []ContentBlock `json:"content"`
	IsError               bool           `json:"isError,omitempty"`
}

const maxSerializedResponseBytes = 256 * 1024

type ContentBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type toolHandler func(ctx context.Context, params json.RawMessage) *ToolResult

// Server is an MCP server with registered tools.
type Server struct {
	config   *Config
	version  string
	tools    []Tool
	handlers map[string]toolHandler
	metrics  *MetricsCollector
	jobs     *JobManager
	logs     *LogStore  // nil when logging is disabled
	writeMu  sync.Mutex // serializes responses written by concurrent handlers
}

func NewServer(cfg *Config, version string, metrics *MetricsCollector) *Server {
	if metrics != nil {
		metrics.mu.Lock()
		metrics.serverVersion = version
		metrics.mu.Unlock()
	}
	s := &Server{
		config:   cfg,
		version:  version,
		handlers: make(map[string]toolHandler),
		metrics:  metrics,
	}
	jobs, err := NewJobManager(cfg)
	if err != nil {
		// Recording jobs on disk is bookkeeping. Without a usable directory, jobs
		// still run; they just do not survive a restart.
		fmt.Fprintf(os.Stderr, "[weir] jobs will not be recorded on disk: %v\n", err)
		cfg.Jobs.Dir = ""
		jobs, err = NewJobManager(cfg)
	}
	if err != nil {
		panic(fmt.Sprintf("weir jobs: %v", err)) // not reachable without a directory
	}
	jobs.metrics = metrics
	s.jobs = jobs
	if cfg.Logs.Root != "" {
		logs, err := NewLogStore(cfg.Logs, defaultLogEnv())
		if err != nil {
			// Logging is an aid, not a requirement: run without it.
			fmt.Fprintf(os.Stderr, "[weir] log store disabled: %v\n", err)
		} else {
			s.logs = logs
			s.jobs.UseLogs(logs)
		}
	}
	s.registerTools()
	s.registerJobTools()
	s.registerLogTools()
	s.registerReportTool()
	return s
}

// Serve runs the JSON-RPC loop on stdin/stdout.
func (s *Server) Serve(ctx context.Context) error {
	return s.serve(ctx, os.Stdin, os.Stdout)
}

func (s *Server) serve(ctx context.Context, in io.Reader, out io.Writer) error {
	defer s.jobs.Shutdown()
	reader := newRequestReader(in, maxRequestBytes)

	enc := json.NewEncoder(out)

	reqCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go s.housekeeping(reqCtx)
	var inFlight sync.WaitGroup
	slots := make(chan struct{}, maxInFlight)
	cancelSlots := make(chan struct{}, maxCancelsInFlight)
	pending := newInflight()

	var scanErr error
	for {
		line, err := reader.next()
		if errors.Is(err, errRequestTooLarge) {
			// One oversized request must not end the session and every job in it.
			// Drop it, answer it if its id can be found, and keep reading.
			s.writeError(enc, line, -32600, fmt.Sprintf("request too large: weir reads requests up to %d MiB, and this one was dropped. Nothing was run. Send a large input as a file the command reads instead.", maxRequestBytes>>20))
			continue
		}
		if err != nil {
			if err != io.EOF {
				scanErr = err
			}
			break
		}
		if len(line) == 0 {
			continue
		}

		var req request
		if err := json.Unmarshal(line, &req); err != nil {
			s.writeError(enc, nil, -32700, fmt.Sprintf("parse error: %v", err))
			continue
		}

		if req.Method == "notifications/cancelled" {
			pending.cancelFromNotification(req.Params)
			continue
		}

		if tool, async := s.asyncTool(&req); async {
			// The reader never waits for a slot: a full house is answered at
			// once, so a cancel, a quick request, or end of input is never stuck
			// behind a long wait.
			sem := slots
			if tool == "job_cancel" {
				sem = cancelSlots
			}
			select {
			case sem <- struct{}{}:
			default:
				s.writeResult(enc, req.ID, errorResult(busyMessage))
				continue
			}
			reqCtx, cancelReq := context.WithCancel(reqCtx)
			gate := &cancelGate{inner: out}
			key := requestKey(req.ID)
			pending.add(key, flight{cancel: cancelReq, gate: gate})
			inFlight.Add(1)
			go func() {
				defer inFlight.Done()
				defer func() { <-sem }()
				defer pending.remove(key)
				defer cancelReq()
				s.handle(reqCtx, json.NewEncoder(gate), &req)
			}()
			continue
		}
		s.handle(reqCtx, enc, &req)
	}

	// Stdin is closed. Let in-flight requests answer, then cancel stragglers
	// such as a long job_wait so shutdown is prompt.
	drained := make(chan struct{})
	go func() {
		inFlight.Wait()
		close(drained)
	}()
	select {
	case <-drained:
	case <-time.After(shutdownDrain):
		cancel()
		<-drained
	}

	if scanErr != nil {
		return fmt.Errorf("read request: %w", scanErr)
	}
	return nil
}

// protocolVersions are the MCP revisions weir speaks, newest first. Tool
// annotations, which weir sends, arrived in 2025-03-26.
var protocolVersions = []string{"2025-06-18", "2025-03-26", "2024-11-05"}

// negotiateProtocol answers the version a client asks for when weir speaks it,
// and otherwise the newest weir speaks, as the MCP lifecycle asks. The client
// then decides whether it can go on.
func negotiateProtocol(params json.RawMessage) string {
	var p struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	_ = json.Unmarshal(params, &p)
	for _, v := range protocolVersions {
		if v == p.ProtocolVersion {
			return v
		}
	}
	return protocolVersions[0]
}

// busyMessage is the answer to a request that arrives when every slot is taken.
var busyMessage = fmt.Sprintf("Weir is busy: %d requests are already running, so this one was not started. Nothing was run. Wait for one of them to return (a job_wait or a run finishing), or stop a job with job_cancel, then send it again.", maxInFlight)

// asyncTool reports whether a request is a tools/call for a tool that may block,
// and which tool it is.
func (s *Server) asyncTool(req *request) (string, bool) {
	if req.Method != "tools/call" {
		return "", false
	}
	var p struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(req.Params, &p); err != nil {
		return "", false
	}
	return p.Name, asyncTools[p.Name]
}

func (s *Server) handle(ctx context.Context, enc *json.Encoder, req *request) {
	switch req.Method {
	case "initialize":
		var p struct {
			ClientInfo struct {
				Name    string `json:"name"`
				Version string `json:"version"`
			} `json:"clientInfo"`
		}
		_ = json.Unmarshal(req.Params, &p)
		s.metrics.SetClient(p.ClientInfo.Name, p.ClientInfo.Version)
		s.writeResult(enc, req.ID, initializeResult{
			ProtocolVersion: negotiateProtocol(req.Params),
			Capabilities:    map[string]any{"tools": map[string]any{}},
			ServerInfo:      serverInfo{Name: "weir", Version: s.version},
			Instructions:    s.instructions(),
		})
	case "notifications/initialized":
		// No response required.
	case "ping":
		s.writeResult(enc, req.ID, struct{}{})
	case "tools/list":
		s.writeResult(enc, req.ID, map[string]any{"tools": s.tools})
	case "tools/call":
		s.handleToolCall(ctx, enc, req)
	default:
		if len(req.ID) > 0 && string(req.ID) != "null" {
			s.writeError(enc, req.ID, -32601, "method not found: "+req.Method)
		}
	}
}

func (s *Server) handleToolCall(ctx context.Context, enc *json.Encoder, req *request) {
	var p struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(req.Params, &p); err != nil {
		s.writeError(enc, req.ID, -32602, "invalid params: "+err.Error())
		return
	}
	h, ok := s.handlers[p.Name]
	if !ok {
		s.writeError(enc, req.ID, -32601, "unknown tool: "+p.Name)
		return
	}
	start := time.Now()
	var result *ToolResult
	if tool, ok := s.toolDefinition(p.Name); ok {
		if err := validateToolArguments(p.Name, tool.InputSchema, p.Arguments); err != nil {
			result = errorResult(err.Error())
		}
	}
	if result == nil {
		result = h(ctx, p.Arguments)
	}
	wireBytes := s.writeResult(enc, req.ID, result)
	if s.metrics != nil {
		event := callMetricsEvent(p.Name, result, time.Since(start), ctx.Err() != nil)
		if !event.Cancelled {
			event.WireBytes = wireBytes
		}
		event.recordSelectors(p.Arguments)
		s.metrics.Record(event)
	}
}

func (s *Server) toolDefinition(name string) (Tool, bool) {
	for _, tool := range s.tools {
		if tool.Name == name {
			return tool, true
		}
	}
	return Tool{}, false
}

// callMetricsEvent is the record of one answered tools/call: which tool, how
// long the answer took, and how much text it returned, which is what the call
// cost the caller's context. A cancelled call sent no answer.
func callMetricsEvent(tool string, result *ToolResult, took time.Duration, cancelled bool) MetricsEvent {
	event := MetricsEvent{Event: "call", Tool: tool, Allowed: true, DurationMs: took.Milliseconds(), Cancelled: cancelled}
	if result != nil {
		event.JobID, event.LogID, event.Outcome = result.jobID, result.logID, result.outcome
		if result.IsError && event.Outcome == "" {
			event.Outcome = "error"
		}
	}
	if cancelled {
		event.Outcome = "cancelled"
	}
	if result != nil && !cancelled {
		event.StepViews = result.stepViews
		for _, c := range result.Content {
			event.ResponseBytes += len(c.Text)
		}
		event.IsError = result.IsError
	}
	return event
}

func (s *Server) writeResult(enc *json.Encoder, id json.RawMessage, result any) int {
	return s.writeResponse(enc, response{JSONRPC: "2.0", ID: id, Result: result})
}

func (s *Server) writeError(enc *json.Encoder, id json.RawMessage, code int, msg string) {
	s.writeResponse(enc, response{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: code, Message: msg}})
}

func boundedResponseBytes(resp response) []byte {
	data, err := json.Marshal(resp)
	if err == nil && len(data)+1 <= maxSerializedResponseBytes {
		return data
	}

	fallback := response{
		JSONRPC: resp.JSONRPC,
		ID:      resp.ID,
		Result: &ToolResult{
			Content: []ContentBlock{{
				Type: "text",
				Text: "Weir response exceeded the serialized response limit and was replaced with this error.",
			}},
			IsError: true,
		},
	}
	data, err = json.Marshal(fallback)
	if err != nil {
		return []byte(`{"jsonrpc":"2.0","error":{"code":-32603,"message":"failed to encode response"}}`)
	}
	return data
}

func (s *Server) writeResponse(enc *json.Encoder, resp response) int {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	data := boundedResponseBytes(resp)
	if err := enc.Encode(json.RawMessage(data)); err != nil {
		fmt.Fprintln(os.Stderr, "weir: write response:", err)
		return 0
	}
	// boundedResponseBytes already returns compact, escaped JSON. Encode appends LF.
	return len(data) + 1
}

func (s *Server) register(t Tool, h toolHandler) {
	if t.Annotations == nil {
		t.Annotations = annotationsFor(t.Name)
	}
	s.tools = append(s.tools, t)
	s.handlers[t.Name] = h
}

func textResult(text string) *ToolResult {
	return &ToolResult{Content: []ContentBlock{{Type: "text", Text: text}}}
}

func errorResult(msg string) *ToolResult {
	return &ToolResult{
		Content: []ContentBlock{{Type: "text", Text: msg}},
		IsError: true,
	}
}
