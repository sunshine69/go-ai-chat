package main

import (
	"encoding/json"
	"strings"
	"testing"
)

// The endpoint rejected a stored tool-call argument with
// "invalid string: missing closing quote" — the arguments string had been cut
// mid-string by context truncation, leaving an unclosed JSON string literal.
// The poison then survived sanitize (no raw control bytes to escape) and every
// later request kept failing. These tests pin the three repair points.

// bigToolArgs builds a realistic oversized tool-call arguments payload.
func bigToolArgs(n int) string {
	cmd := strings.Repeat("s|^\\t\\terrMsg := ", n/20)
	return `{"command":"` + cmd + `","path":"/home/user/project/aig/ai-context.go"}`
}

// 1. truncateToTarget must never leave invalid JSON in tool-call arguments.
func TestTruncateKeepsToolCallArgumentsValidJSON(t *testing.T) {
	msgs := []Message{
		msg("system", "s", ""),
		{Role: "assistant", Content: "calling", ToolCalls: []ToolCall{{
			ID: "t1", Type: "function",
			Function: struct {
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
			}{Name: "find_replace_in_file", Arguments: bigToolArgs(2000)},
		}}},
		{Role: "tool", Content: "ok", ToolCallID: "t1"},
		msg("user", "current request", ""),
	}
	out := truncateToTarget(msgs, 300)
	for _, m := range out {
		for _, tc := range m.ToolCalls {
			var tmp interface{}
			if err := json.Unmarshal([]byte(tc.Function.Arguments), &tmp); err != nil {
				t.Fatalf("truncation produced invalid tool-call arguments %q: %v",
					tc.Function.Arguments, err)
			}
		}
	}
}

// 2. cutToFitJSON keeps the result valid JSON at any budget, including the
// degenerate ones.
func TestCutToFitJSONAlwaysValid(t *testing.T) {
	args := bigToolArgs(400)
	for _, budget := range []int{1, 2, 4, 8, 16, 32, 64, 128, 256} {
		got := cutToFitJSON(args, budget)
		var tmp interface{}
		if err := json.Unmarshal([]byte(got), &tmp); err != nil {
			t.Fatalf("budget %d produced invalid JSON %q: %v", budget, got, err)
		}
	}
	if got := cutToFitJSON(args, 0); got != "{}" {
		t.Fatalf("zero budget must give {}, got %q", got)
	}
	// Under-budget input is untouched.
	small := `{"a":1}`
	if got := cutToFitJSON(small, 1000); got != small {
		t.Fatalf("small arguments were modified: %q", got)
	}
}

// 3. The sanitize pass must repair an arguments string whose trailing string
// literal was never closed — the exact "missing closing quote" poison.
func TestSanitizeRepairsUnterminatedStringLiteral(t *testing.T) {
	poison := `{"command":"s|^\\t\\terrMsg := ` + truncMarker // cut mid-string
	st := newCharStats()
	got := sanitizeToolCallArguments(poison, st)
	var tmp interface{}
	if err := json.Unmarshal([]byte(got), &tmp); err != nil {
		t.Fatalf("poison not repaired: %q still invalid: %v", got, err)
	}
	if st.total() == 0 {
		t.Fatal("repair was not recorded in stats — askAI would give up on it")
	}
	// Clean arguments stay untouched.
	clean := `{"command":"ls","path":"/tmp"}`
	if got := sanitizeToolCallArguments(clean, newCharStats()); got != clean {
		t.Fatalf("clean arguments modified: %q", got)
	}
}

// 5. truncateToTarget's `over` accounting must use the REAL post-cut size:
// the old budget estimate let the loop believe the target was reached while
// the payload was still over, so the next compression pass re-cut the same
// message again and again — the "pollution continues" loop.
func TestTruncateConvergesUnderTarget(t *testing.T) {
	mk := func() []Message {
		return []Message{
			msg("system", "s", ""),
			{Role: "assistant", Content: "calling", ToolCalls: []ToolCall{{
				ID: "t1", Type: "function",
				Function: struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				}{Name: "find_replace_in_file", Arguments: bigToolArgs(4000)},
			}}},
			{Role: "tool", Content: big(6000), ToolCallID: "t1"},
			msg("user", "current request", ""),
		}
	}
	msgs := mk()
	target := 500
	// One truncation pass must actually land at or under the target when the
	// payloads are droppable/cuttable enough — and every pass must keep the
	// arguments valid JSON.
	for pass := 0; pass < 3; pass++ {
		out := truncateToTarget(msgs, target)
		got := contextSize(out)
		for _, m := range out {
			for _, tc := range m.ToolCalls {
				var tmp interface{}
				if err := json.Unmarshal([]byte(tc.Function.Arguments), &tmp); err != nil {
					t.Fatalf("pass %d: invalid tool-call arguments %q: %v", pass, tc.Function.Arguments, err)
				}
			}
		}
		if got > target {
			// Only tolerated when nothing droppable remains; then the second
			// pass must not change anything further (no churn).
			again := truncateToTarget(out, target)
			if contextSize(again) < got {
				t.Fatalf("pass %d did not converge: %d tokens over target %d, re-cut shrank to %d",
					pass, got, target, contextSize(again))
			}
			break
		}
		msgs = out
	}
}

// 6. sameMessages must see the changes both reactive repair passes make.
func TestSameMessagesDetectsRepairs(t *testing.T) {
	base := []Message{
		{Role: "assistant", Content: "x", ToolCalls: []ToolCall{{
			ID: "t1", Type: "function",
			Function: struct {
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
			}{Name: "f", Arguments: `{"a":"b`},
		}}},
	}
	if sameMessages(base, base) != true {
		t.Fatal("identical slices reported different")
	}
	fixed := repairToolCallsForEndpoint(base)
	if sameMessages(fixed, base) {
		t.Fatal("shape repair not detected by sameMessages")
	}
	st := newCharStats()
	san := sanitizeMessagesForEndpoint(base, st)
	if sameMessages(san, base) {
		t.Fatal("sanitize repair not detected by sameMessages")
	}
}

// 4. repairToolCallShape replaces unparseable stored arguments so the
// structural repair pass can actually clear the error class.
func TestRepairShapeReplacesInvalidArguments(t *testing.T) {
	poisoned := `{"command":"cut mid string`
	tc := ToolCall{
		ID: "t1", Type: "function",
		Function: struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		}{Name: "find_replace_in_file", Arguments: poisoned},
	}
	if !repairToolCallShape(&tc, func() string { return "aigcall-0001" }) {
		t.Fatal("invalid arguments were not marked as changed")
	}
	if tc.Function.Arguments != "{}" {
		t.Fatalf("invalid arguments not replaced: %q", tc.Function.Arguments)
	}
}