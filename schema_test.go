package main

import (
	"encoding/json"
	"testing"
)

// Clients validate the tool list: an input schema's required, when present,
// must be an array, and properties an object. A null in either makes a client
// such as Claude Code drop every tool.
func TestEveryToolSchemaIsValidJSONSchema(t *testing.T) {
	s := newShapedServer(t)
	if len(s.tools) == 0 {
		t.Fatal("no tools registered")
	}
	for _, tool := range s.tools {
		data, err := json.Marshal(tool.InputSchema)
		if err != nil {
			t.Fatalf("%s: %v", tool.Name, err)
		}
		var schema map[string]any
		if err := json.Unmarshal(data, &schema); err != nil {
			t.Fatalf("%s: %v", tool.Name, err)
		}
		if schema["type"] != "object" {
			t.Errorf("%s: type is %v, want object", tool.Name, schema["type"])
		}
		if _, ok := schema["properties"].(map[string]any); !ok {
			t.Errorf("%s: properties is %v, want an object", tool.Name, schema["properties"])
		}
		if req, present := schema["required"]; present {
			if _, ok := req.([]any); !ok {
				t.Errorf("%s: required is %v, want an array", tool.Name, req)
			}
		}
	}
}
