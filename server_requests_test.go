package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

// rawResponse waits for the response line with the given id.
func (r *testRPC) rawResponse(id string, within time.Duration) (map[string]json.RawMessage, bool) {
	r.t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		for _, line := range strings.Split(r.out.String(), "\n") {
			var resp map[string]json.RawMessage
			if json.Unmarshal([]byte(line), &resp) == nil && string(resp["id"]) == id {
				return resp, true
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	return nil, false
}

// MCP asks every server to answer ping with an empty result.
func TestServerAnswersPing(t *testing.T) {
	r := startTestServer(t)
	r.send(`{"jsonrpc":"2.0","id":7,"method":"ping"}`)
	resp, ok := r.rawResponse("7", 3*time.Second)
	if !ok {
		t.Fatal("no response to ping")
	}
	if resp["error"] != nil || string(resp["result"]) != "{}" {
		t.Fatalf("ping should get an empty result: %v", resp)
	}
}

// A request bigger than a megabyte, such as a long script on stdin, is read.
func TestServerReadsALargeRequest(t *testing.T) {
	r := startTestServer(t)
	stdin := strings.Repeat("x", 2<<20)
	r.call(2, "run", fmt.Sprintf(`{"command":"sh -c \"wc -c\"","stdin":%q}`, stdin))
	text, ok := r.response(2, 10*time.Second)
	if !ok {
		t.Fatal("no response to a 2 MiB request")
	}
	if !strings.Contains(text, fmt.Sprint(2<<20)) {
		t.Fatalf("the command should have read all of stdin: %q", text)
	}
}

// A request over the limit is answered with an error, and the session goes on:
// it must not end weir and every job running in it.
func TestServerSurvivesARequestOverTheLimit(t *testing.T) {
	r := startTestServer(t)
	r.call(2, "run", fmt.Sprintf(`{"command":"sh -c \"wc -c\"","stdin":%q}`, strings.Repeat("x", maxRequestBytes)))
	resp, ok := r.rawResponse("2", 10*time.Second)
	if !ok {
		t.Fatal("the oversized request got no answer")
	}
	if resp["error"] == nil || !strings.Contains(string(resp["error"]), "too large") {
		t.Fatalf("the oversized request should be refused as too large: %v", resp)
	}
	r.call(3, "run", `{"command":"sh -c \"echo still-here\""}`)
	text, ok := r.response(3, 5*time.Second)
	if !ok || !strings.Contains(text, "still-here") {
		t.Fatalf("weir should keep serving after an oversized request: %q", text)
	}
}

func TestRequestIDIsNotTakenFromTheArguments(t *testing.T) {
	if id := requestID([]byte(`{"jsonrpc":"2.0","method":"tools/call","params":{"arguments":{"id":"abc"}`)); id != nil {
		t.Fatalf("an id inside params must not be used: %s", id)
	}
	if id := requestID([]byte(`{"jsonrpc":"2.0","id":12,"method":"tools/call","params":{`)); string(id) != "12" {
		t.Fatalf("got id %q", id)
	}
}

func TestInitializeNegotiatesTheProtocolVersion(t *testing.T) {
	for asked, want := range map[string]string{
		`{"protocolVersion":"2024-11-05"}`: "2024-11-05",
		`{"protocolVersion":"2025-03-26"}`: "2025-03-26",
		`{"protocolVersion":"2025-06-18"}`: "2025-06-18",
		`{"protocolVersion":"2099-01-01"}`: protocolVersions[0],
		`{}`:                               protocolVersions[0],
	} {
		if got := negotiateProtocol(json.RawMessage(asked)); got != want {
			t.Errorf("asked %s, got %s, want %s", asked, got, want)
		}
	}
}
