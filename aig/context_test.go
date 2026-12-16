package main

import (
	"context"
	"strings"
	"testing"
)

func msg(role, content, thinking string) Message {
	return Message{Role: role, Content: content, Thinking: thinking}
}

func big(n int) string { return strings.Repeat("x", n) }

func testToolCall(id, name string) ToolCall {
	tc := ToolCall{ID: id, Type: "function"}
	tc.Function.Name = name
	tc.Function.Arguments = big(400)
	return tc
}

func TestContextSizeCountsThinking(t *testing.T) {
	// Regression: estimateTokens ignored Thinking, so a history dominated by
	// reasoning (Strata always returns it) measured under the limit and the
	// proactive trim never fired.
	msgs := []Message{
		msg("system", "sys", ""),
		msg("user", "hello", ""),
		msg("assistant", "", big(4000)),
		// Enough older material that the drop-oldest path has something to
		// work with — the newest user/assistant pairs are protected by the
		// safe zone and stay verbatim.
		msg("user", "old question", ""),
		msg("assistant", big(5000), ""),
	}
	if got := contextSize(msgs); got < 1000 {
		t.Fatalf("thinking not counted: got %d, want >1000", got)
	}
	trimmed := trimContext(context.Background(), Config{ContextLimit: 1000}, msgs)
	if got := contextSize(trimmed); got > 1000 {
		t.Fatalf("still over limit after trim: %d", got)
	}
	for _, m := range trimmed {
		if m.Thinking != "" {
			t.Fatal("dropped reasoning survived the trim")
		}
	}
}

func TestShouldTrim(t *testing.T) {
	// Two rules: size >= budget (ContextLimit) compresses; mid tool-call the
	// burst allowance is 2× the budget. ContextLimit == 0 disables trimming.
	cfg := Config{ContextLimit: 8000}
	cases := []struct {
		name  string
		est   int
		tools bool
		want  bool
	}{
		{"tiny", 1000, false, false},
		{"under budget", 4500, false, false},
		{"at budget", 8000, false, true},
		{"over budget", 9000, false, true},
		{"tool burst under 2x ceiling", 8500, true, false},
		{"tool burst at 2x ceiling", 16000, true, true},
	}
	for _, c := range cases {
		if got := shouldTrim(cfg, c.est, c.tools); got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}

	// No context limit configured: proactive trimming is disabled entirely.
	if shouldTrim(Config{}, 100000, false) {
		t.Error("no context limit: shouldTrim returned true")
	}
	if shouldTrim(Config{}, 100000, true) {
		t.Error("no context limit, mid tool-call: shouldTrim returned true")
	}
}

func TestTrimKeepsSystemHeadAndTail(t *testing.T) {
	msgs := []Message{msg("system", "instructions", "")}
	for i := 0; i < 40; i++ {
		msgs = append(msgs,
			msg("assistant", "", big(1200)),
			Message{Role: "tool", Content: big(600), ToolCallID: "id"},
			msg("user", "next request", ""),
		)
	}
	cfg := Config{ContextLimit: 3000}
	out := trimContext(context.Background(), cfg, msgs)
	if out[0].Role != "system" {
		t.Fatal("system prompt dropped")
	}
	if contextSize(out) > contextSize(msgs) {
		t.Fatal("trim grew the context")
	}
	// No orphan tool-result at the head: it references a call that is gone.
	if out[1].Role == "tool" {
		t.Fatal("orphan tool message at head")
	}
	last := out[len(out)-1]
	if last.Role == "tool" {
		t.Fatal("newest user request dropped")
	}
}

func TestTrimDoesNotOrphanToolCalls(t *testing.T) {
	msgs := []Message{msg("system", "s", "")}
	for i := 0; i < 20; i++ {
		msgs = append(msgs,
			Message{Role: "assistant", Content: "calling", Thinking: big(900), ToolCalls: []ToolCall{testToolCall("id", "read")}},
			Message{Role: "tool", Content: big(900), ToolCallID: "id"},
		)
	}
	out := trimContext(context.Background(), Config{ContextLimit: 1200}, msgs)
	for _, m := range out {
		if m.Role == "tool" {
			for _, other := range out {
				if other.Role == "assistant" {
					for _, tc := range other.ToolCalls {
						if tc.ID == m.ToolCallID {
							return
						}
					}
				}
			}
			t.Fatalf("orphan tool result kept: %s", m.ToolCallID)
		}
	}
}
