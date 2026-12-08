package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// The exact error body observed from llama-server (trimmed to the relevant
// fragment): the history we sent contained a tool-call arguments string with
// a raw LF inside a JSON string literal, and nlohmann/json refused to parse
// it back.
const realServerErrBody = `{"error":{"code":500,"message":"Failed to parse tool call arguments as JSON: [json.exception.parse_error.101] parse error at line 2, column 0: syntax error while parsing value - invalid string: control character U+000A (LF) must be escaped to \\u000A or \\n; last read: '\"pa<U+000A>'","type":"server_error"}}`

func TestIsEndpointParseError(t *testing.T) {
	_, _, _, err := HandleAPIErrorFromLlamaServer(500, realServerErrBody)
	if err == nil {
		t.Fatal("expected error from HandleAPIErrorFromLlamaServer")
	}
	if !isEndpointParseError(err) {
		t.Fatalf("real server error not classified as endpoint-parse: %v", err)
	}
	// Must NOT match unrelated failures.
	for _, other := range []error{
		errContextExceeded,
		fmt.Errorf("unexpected end of JSON input"), // a generic parse failure
	} {
		if isEndpointParseError(other) {
			t.Fatalf("false positive for %v", other)
		}
	}
	if isEndpointParseError(nil) {
		t.Fatal("nil must not match")
	}
}

func TestSanitizeToolCallArguments_RepairsRawLF(t *testing.T) {
	// Reproduces the observed poison: raw LF inside the "path" string value,
	// exactly the "last read: '\"pa<U+000A>'" position from the server error.
	poisoned := "{\"path\": \"src/main.go\npackage main\"}"
	st := newCharStats()
	fixed := sanitizeToolCallArguments(poisoned, st)

	if st.total() == 0 {
		t.Fatal("expected stats to record the repair")
	}
	// No raw control bytes may remain inside string literals...
	if strings.Contains(fixed, "\n") && strings.Count(fixed, `\n`) == 0 {
		t.Fatal("raw LF survived")
	}
	// ...and the repaired value must be strict-JSON parseable.
	var v map[string]any
	if err := json.Unmarshal([]byte(fixed), &v); err != nil {
		t.Fatalf("repaired args still unparsable: %v (%q)", err, fixed)
	}
	if v["path"] != "src/main.go\npackage main" {
		t.Fatalf("decoded value changed: %q", v["path"])
	}
	// Clean args must pass through byte-identical.
	clean := `{"command": "ls -la"}`
	if got := sanitizeToolCallArguments(clean, newCharStats()); got != clean {
		t.Fatalf("clean args were modified: %q", got)
	}
}

func TestSanitizeMessagesForEndpoint_EndToEnd(t *testing.T) {
	msgs := []Message{
		{Role: "user", Content: "fix the code"},
		{Role: "assistant", ToolCalls: []ToolCall{{
			Index: 0, ID: "call_1", Type: "function",
			Function: struct {
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
			}{Name: "create_file", Arguments: "{\"path\": \"a.txt\nhello\"}"},
		}}},
		{Role: "tool", ToolCallID: "call_1", Name: "create_file", Content: "ok"},
	}

	st := newCharStats()
	fixed := sanitizeMessagesForEndpoint(msgs, st)

	if st.total() == 0 {
		t.Fatal("expected the raw LF in tool args to be repaired")
	}
	// Every tool-call arguments string in the fixed history must now be
	// strict-parseable — the property llama-server requires.
	for _, m := range fixed {
		for _, tc := range m.ToolCalls {
			var v any
			if err := json.Unmarshal([]byte(tc.Function.Arguments), &v); err != nil {
				t.Fatalf("history still unparsable for llama-server: %v", err)
			}
		}
	}
	// The original slice must not have been mutated in place.
	if !strings.Contains(msgs[1].ToolCalls[0].Function.Arguments, "\n") {
		t.Fatal("input messages were mutated")
	}
}
