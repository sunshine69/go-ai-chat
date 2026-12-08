package main

import (
	"encoding/json"
	"testing"
)

// 7. sanitizeMessagesForEndpoint must preserve tool-call ID/Type/Index.
//
// It used to build a fresh slice with make() and assign only the Function
// field, so every ID/Type/Index was silently zeroed. A tool_call whose ID is
// empty can never be paired with its tool result, and the endpoint rejects
// such a history ("tool_call_id not found") — i.e. the endpoint-parse RECOVERY
// path re-poisoned the very history it was trying to clean.
func TestFixSanitizerPreservesToolCallIDs(t *testing.T) {
	bad := `{"path":"a` + "\n" + `b"}` // raw LF inside a string literal
	tc := mkTC2("run_terminal_command", bad)
	tc.ID = "call_keep_me"
	tc.Type = "function"
	tc.Index = 3

	msgs := []Message{
		{Role: "assistant", ToolCalls: []ToolCall{tc}},
		{Role: "tool", ToolCallID: "call_keep_me", Content: "result"},
	}

	out := sanitizeMessagesForEndpoint(msgs, newCharStats())
	got := out[0].ToolCalls[0]

	if got.ID != "call_keep_me" {
		t.Fatalf("tool-call ID destroyed by sanitizer: got %q", got.ID)
	}
	if got.Type != "function" || got.Index != 3 {
		t.Fatalf("Type/Index destroyed: %q / %d", got.Type, got.Index)
	}
	if !json.Valid([]byte(got.Function.Arguments)) {
		t.Fatalf("arguments still invalid after sanitize: %q", got.Function.Arguments)
	}
	if out[1].ToolCallID != "call_keep_me" {
		t.Fatalf("tool-result ID changed: %q", out[1].ToolCallID)
	}
}

//  8. A broken escape (`\` immediately followed by a raw control byte), which is
//     exactly what cutting an argument string at a byte offset leaves behind,
//     must be repaired rather than passed through verbatim.
func TestFixBrokenEscapeIsRepaired(t *testing.T) {
	for _, in := range []string{
		`{"cmd":"line one\` + "\n" + `line two"}`,
		`{"cmd":"tab\` + "\t" + `here"}`,
	} {
		if json.Valid([]byte(in)) {
			t.Fatalf("test input unexpectedly already valid: %q", in)
		}
		st := newCharStats()
		got := sanitizeToolCallArguments(in, st)
		if !json.Valid([]byte(got)) {
			t.Fatalf("broken escape not repaired:\n in=%q\nout=%q", in, got)
		}
		var v map[string]string
		if err := json.Unmarshal([]byte(got), &v); err != nil {
			t.Fatalf("unparseable: %v", err)
		}
		if st.total() == 0 {
			t.Fatalf("repair happened but was not reported")
		}
	}
}

//  9. Control bytes OUTSIDE a string literal are invalid JSON and must be
//     dropped, not left for the endpoint to choke on.
func TestFixControlBytesOutsideLiteralsDropped(t *testing.T) {
	in := "{\"a\":\"x\"}\n\x00"
	if json.Valid([]byte(in)) {
		t.Fatalf("input unexpectedly valid")
	}
	got := sanitizeToolCallArguments(in, newCharStats())
	if !json.Valid([]byte(got)) {
		t.Fatalf("not repaired: %q", got)
	}
}
