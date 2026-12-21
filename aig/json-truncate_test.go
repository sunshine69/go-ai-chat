package main

import (
	"encoding/json"
	"strings"
	"testing"
)

// The context truncation cut tool-call arguments with a blind byte slice,
// which lands mid-string (missing closing quote) and the strict endpoint
// parser rejects the WHOLE history with parse_error.101 — unrecoverable via
// the charset sanitizer. truncateJSONArgs must always return valid JSON.
func TestTruncateJSONArgsAlwaysValid(t *testing.T) {
	// The exact poison seen in the wild: a cut inside a command string.
	args := `{"command":"grep -rln \"gluu_ext_b\" .","description":"find refs"}`
	for _, budgetTok := range []int{2, 4, 8, 16, 32, 64} {
		got := truncateJSONArgs(args, budgetTok)
		var v any
		if err := json.Unmarshal([]byte(got), &v); err != nil {
			t.Fatalf("budget %d tokens: not valid JSON (%v): %s", budgetTok, err, got)
		}
	}
}

func TestTruncateJSONArgsShortCircuit(t *testing.T) {
	args := `{"a":1}`
	if got := truncateJSONArgs(args, 1000); got != args {
		t.Fatalf("short args were altered: %s", got)
	}
	if got := truncateJSONArgs("", 4); got != "" {
		t.Fatalf("empty args altered: %q", got)
	}
}

// A cut that severs a string literal mid-way must come out parseable, with
// the marker visible so the model knows the value was truncated.
func TestRepairTruncatedJSONSeveredString(t *testing.T) {
	// Exactly what cutToFit produced in the bug report.
	severed := "{\"command\":\"grep -rln \\\"gluu_ext_b\n…[truncated to fit context limit]"
	got := repairTruncatedJSON(severed)
	var v any
	if err := json.Unmarshal([]byte(got), &v); err != nil {
		t.Fatalf("severed string not repaired: %v — %s", err, got)
	}
}

func TestRepairTruncatedJSONStructures(t *testing.T) {
	cases := []struct{ in, want string }{
		{`{"a":`, `{"a":`},                      // truncated key → collapses to {}
		{`{"a"`, `{"a"`},                        // dangling key → {}
		{`{"a":1,`, `{"a":1}`},                  // trailing comma dropped
		{`[1,2,`, `[1,2]`},                      // array trailing comma
		{`"hello wor`, `"hello wor"`},           // plain string cut
		{`"a\"b`, `"a\"b"`},                     // dangling escape dropped
		{`{"a":[1,{"b":2`, `{"a":[1,{"b":2}]}`}, // nested containers closed
		{`{"a":tru`, `{"a":true}`},              // partial literal dropped
	}
	for _, c := range cases {
		got := repairTruncatedJSON(c.in)
		if !json.Valid([]byte(got)) {
			t.Fatalf("repairTruncatedJSON(%s) = %s — invalid JSON", c.in, got)
		}
	}
}

// truncateToTarget must now leave tool-call arguments parseable after a cut —
// the end-to-end regression for the parse_error.101 session killer.
func TestTruncateToTargetKeepsArgumentsValidJSON(t *testing.T) {
	bigArgs := strings.Repeat(`"grep -rln \"gluu_ext_b\" . --include=*.go"`, 200)
	tc := testToolCall("t1", "text_grep")
	tc.Function.Arguments = bigArgs
	msgs := []Message{
		msg("system", "s", ""),
		msg("user", "ask", ""),
		{Role: "assistant", Content: "calling", ToolCalls: []ToolCall{tc}},
		{Role: "tool", Content: big(2000), ToolCallID: "t1"},
		msg("user", "current request", ""),
	}
	out := truncateToTarget(msgs, 900, len(msgs))
	for _, m := range out {
		for _, tc := range m.ToolCalls {
			var v any
			if err := json.Unmarshal([]byte(tc.Function.Arguments), &v); err != nil {
				t.Fatalf("truncated tool-call arguments not valid JSON: %v — %s", err, tc.Function.Arguments)
			}
		}
	}
}
