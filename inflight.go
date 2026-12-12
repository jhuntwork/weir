package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"sync"
	"sync/atomic"
)

// maxCancelsInFlight is reserved for job_cancel, which must get through even
// when every ordinary slot is taken by a long wait.
const maxCancelsInFlight = 8

// cancelGate is the writer one in-flight request answers through. Once its
// client has cancelled the request, the answer is dropped: the MCP spec says a
// cancelled request should not be answered.
type cancelGate struct {
	inner     io.Writer
	cancelled atomic.Bool
}

func (g *cancelGate) Write(p []byte) (int, error) {
	if g.cancelled.Load() {
		return len(p), nil
	}
	return g.inner.Write(p)
}

type flight struct {
	cancel context.CancelFunc
	gate   *cancelGate
}

// inflightRequests tracks the async requests that can still be cancelled.
type inflightRequests struct {
	mu sync.Mutex
	m  map[string]flight
}

func newInflight() *inflightRequests { return &inflightRequests{m: map[string]flight{}} }

func requestKey(raw json.RawMessage) string { return string(bytes.TrimSpace(raw)) }

func (f *inflightRequests) add(key string, fl flight) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.m[key] = fl
}

func (f *inflightRequests) remove(key string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.m, key)
}

// cancelFromNotification handles notifications/cancelled. An id that is not in
// flight (already answered, never seen, malformed) is ignored.
func (f *inflightRequests) cancelFromNotification(params json.RawMessage) {
	var p struct {
		RequestID json.RawMessage `json:"requestId"`
	}
	if json.Unmarshal(params, &p) != nil || len(p.RequestID) == 0 {
		return
	}
	f.mu.Lock()
	fl, ok := f.m[requestKey(p.RequestID)]
	f.mu.Unlock()
	if !ok {
		return
	}
	fl.gate.cancelled.Store(true)
	fl.cancel()
}
