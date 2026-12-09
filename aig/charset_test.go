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

// The exact error body observed from llama-server when a stored assistant
// tool call has empty id/type strings: the message parser switches on the
// tool call type tag and refuses the empty one.
const unsupportedToolCallErrBody = `{"error":{"code":500,"message":"Failed to parse messages: Unsupported tool call type: {\"index\":0,\"id\":\"\",\"type\":\"\",\"function\":{\"name\":\"run_terminal_command\",\"arguments\":\"{\\\"command\\\":\\\"ls\\\"}\"}}","type":"server_error"}}`

func TestIsUnsupportedToolCallError(t *testing.T) {
	_, _, _, err := HandleAPIErrorFromLlamaServer(500, unsupportedToolCallErrBody)
	if err == nil {
		t.Fatal("expected error from HandleAPIErrorFromLlamaServer")
	}
	if !isUnsupportedToolCallError(err) {
		t.Fatalf("real server error not classified as unsupported-tool-call: %v", err)
	}
	// The two classes are mutually exclusive on their respective messages.
	if isEndpointParseError(err) {
		t.Fatalf("unsupported-tool-call error must not match endpoint-parse: %v", err)
	}
	for _, other := range []error{
		errContextExceeded,
		fmt.Errorf("connection refused"),
	} {
		if isUnsupportedToolCallError(other) {
			t.Fatalf("false positive for %v", other)
		}
	}
	if isUnsupportedToolCallError(nil) {
		t.Fatal("nil must not match")
	}
}

func TestRepairToolCallsForEndpoint_NormalizesShape(t *testing.T) {
	// Reproduces the observed poison: the model streamed tool-call deltas
	// without id/type, so the stored assistant message is
	// {"index":0,"id":"","type":"","function":{...}} — exactly what the
	// server refused to parse back.
	msgs := []Message{
		{Role: "user", Content: "review the capture error handling"},
		{Role: "assistant", ToolCalls: []ToolCall{{
			Index: 0, ID: "", Type: "",
			Function: struct {
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
			}{Name: "run_terminal_command", Arguments: `{"command":"ls"}`},
		}}},
		{Role: "tool", ToolCallID: "", Name: "run_terminal_command", Content: "file list"},
	}

	fixed := repairToolCallsForEndpoint(msgs)

	tc := fixed[1].ToolCalls[0]
	if tc.Type != "function" {
		t.Errorf("type = %q, want %q", tc.Type, "function")
	}
	if tc.ID == "" {
		t.Error("id must be backfilled, still empty")
	}
	if fixed[2].ToolCallID != tc.ID {
		t.Errorf("tool result id %q not paired with call id %q", fixed[2].ToolCallID, tc.ID)
	}
	// The repaired shape must serialize with non-empty id/type — the exact
	// properties the server's parser rejected.
	b, _ := json.Marshal(fixed[1].ToolCalls)
	if strings.Contains(string(b), `"id":""`) || strings.Contains(string(b), `"type":""`) {
		t.Errorf("repaired tool call still has empty id/type on the wire: %s", b)
	}
	// Input slice must not be mutated in place.
	if msgs[1].ToolCalls[0].Type != "" || msgs[1].ToolCalls[0].ID != "" {
		t.Fatal("input messages were mutated")
	}
	// Clean tool calls pass through untouched.
	clean := []Message{{Role: "assistant", ToolCalls: []ToolCall{{
		Index: 0, ID: "call_1", Type: "function",
		Function: struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		}{Name: "read_file", Arguments: `{"path":"a.go"}`},
	}}}}
	fc := repairToolCallsForEndpoint(clean)
	if fc[0].ToolCalls[0].ID != "call_1" || fc[0].ToolCalls[0].Type != "function" {
		t.Fatalf("clean tool call was modified: %+v", fc[0].ToolCalls[0])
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
// A generic "Failed to parse messages" rejection that is NOT about tool-call
// shape must not enter the unsupported-tool-call repair class: the structural
// pass cannot fix it and the retry would just loop until the budget died.
func TestIsUnsupportedToolCallError_GenericParseMessagesNotMatched(t *testing.T) {
	for _, other := range []error{
		fmt.Errorf("API Error: Failed to parse messages: unknown role at index 3"),
		fmt.Errorf("API Error: Failed to parse messages: malformed tool result payload"),
	} {
		if isUnsupportedToolCallError(other) {
			t.Fatalf("false positive for %v", other)
		}
	}
}

// Two id-less tool results after one assistant tool-call turn must pair
// positionally: result k gets the k-th synthesized call id. The old
// backfill counted every tool message in the whole slice, so the second
// result was never paired (k too large) and stayed dangling.
func TestRepairToolCallsForEndpoint_MultipleOrphanResultsPairPositionally(t *testing.T) {
	msgs := []Message{
		{Role: "user", Content: "run two things"},
		{Role: "assistant", ToolCalls: []ToolCall{
			{ID: "", Type: "", Function: struct {
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
			}{Name: "a", Arguments: `{}`}},
			{ID: "", Type: "", Function: struct {
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
			}{Name: "b", Arguments: `{}`}},
		}},
		{Role: "tool", ToolCallID: "", Name: "a", Content: "res-a"},
		{Role: "tool", ToolCallID: "", Name: "b", Content: "res-b"},
	}

	fixed := repairToolCallsForEndpoint(msgs)

	callA := fixed[1].ToolCalls[0]
	callB := fixed[1].ToolCalls[1]
	if fixed[2].ToolCallID != callA.ID {
		t.Errorf("first result id %q not paired with first call id %q", fixed[2].ToolCallID, callA.ID)
	}
	if fixed[3].ToolCallID != callB.ID {
		t.Errorf("second result id %q not paired with second call id %q", fixed[3].ToolCallID, callB.ID)
	}
	if callA.ID == callB.ID {
		t.Errorf("synthetic ids collided: %q", callA.ID)
	}
}
