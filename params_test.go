package main

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestFindUnknownParameterSuggestsName(t *testing.T) {
	s := newLoggedServer(t, nil)
	tool, ok := s.toolDefinition("find")
	if !ok {
		t.Fatal("find tool is not registered")
	}
	raw, err := json.Marshal(map[string]any{"pattern": "error-drop*", "path": "/tmp"})
	if err != nil {
		t.Fatal(err)
	}
	if err := validateToolArguments("find", tool.InputSchema, raw); err == nil {
		t.Fatal("unknown find parameter was accepted")
	} else {
		message := err.Error()
		for _, want := range []string{"unknown parameter", "pattern", "did you mean", "name", "glob matched against the basename"} {
			if !strings.Contains(message, want) {
				t.Errorf("error %q lacks %q", message, want)
			}
		}
	}
}

func TestFindCallRejectsUnknownParameterBeforeSearching(t *testing.T) {
	s := newLoggedServer(t, nil)
	text := callToolThroughServer(t, s, "find", map[string]any{
		"pattern": "error-drop*", "path": "/path/that/does/not/exist",
	})
	if !strings.Contains(text, "unknown parameter") || !strings.Contains(text, "pattern") || !strings.Contains(text, "name") {
		t.Fatalf("unexpected response: %q", text)
	}
	if strings.Contains(text, "does not exist") {
		t.Fatalf("the handler ran after the unknown parameter: %q", text)
	}
}

func TestUnknownParameterValidationAllowsMapsAndDeclaredNestedFields(t *testing.T) {
	s := newLoggedServer(t, nil)
	for _, args := range []map[string]any{
		{"command": "echo hi", "env": map[string]string{"MODE": "test"}},
		{"command": "printf hi", "filters": []map[string]string{{"type": "head", "expr": "1"}}},
	} {
		raw, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		tool, ok := s.toolDefinition("run")
		if !ok {
			t.Fatal("run tool is not registered")
		}
		if err := validateToolArguments("run", tool.InputSchema, raw); err != nil {
			t.Errorf("valid arguments rejected: %v", err)
		}
	}
}

func TestUnknownNestedParameterIsRejected(t *testing.T) {
	s := newLoggedServer(t, nil)
	tool, ok := s.toolDefinition("run")
	if !ok {
		t.Fatal("run tool is not registered")
	}
	raw, err := json.Marshal(map[string]any{
		"command": "printf hi",
		"filters": []map[string]string{{"type": "head", "expr": "1", "pat": "ignored"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := validateToolArguments("run", tool.InputSchema, raw); err == nil || !strings.Contains(err.Error(), "filters[0].pat") {
		t.Fatalf("error = %v", err)
	}
}

func TestUnknownParameterValidationSuggestsCloseTypo(t *testing.T) {
	s := newLoggedServer(t, nil)
	tool, ok := s.toolDefinition("run")
	if !ok {
		t.Fatal("run tool is not registered")
	}
	raw, err := json.Marshal(map[string]any{"comman": "echo hi"})
	if err != nil {
		t.Fatal(err)
	}
	if err := validateToolArguments("run", tool.InputSchema, raw); err == nil || !strings.Contains(err.Error(), "command") {
		t.Fatalf("error = %v", err)
	}
}

func callToolThroughServer(t *testing.T, s *Server, name string, args map[string]any) string {
	t.Helper()
	arguments, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	params, err := json.Marshal(map[string]any{"name": name, "arguments": json.RawMessage(arguments)})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	s.handleToolCall(context.Background(), json.NewEncoder(&out), &request{ID: json.RawMessage("1"), Params: params})
	var response struct {
		Result ToolResult `json:"result"`
	}
	if err := json.Unmarshal(out.Bytes(), &response); err != nil {
		t.Fatalf("response: %v (%s)", err, out.String())
	}
	if len(response.Result.Content) == 0 {
		t.Fatalf("response has no content: %s", out.String())
	}
	return response.Result.Content[0].Text
}
