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
	}
	if got := contextSize(msgs); got < 1000 {
		t.Fatalf("thinking not counted: got %d, want >1000", got)
	}
	// Reasoning must be dropped with its message.
	trimmed := trimContext(context.Background(), Config{ContextLimit: 100}, msgs)
	if got := contextSize(trimmed); got > 100 {
		t.Fatalf("still over limit after trim: %d", got)
	}
	for _, m := range trimmed {
		if m.Thinking != "" {
			t.Fatal("dropped reasoning survived the trim")
		}
	}
}

func TestShouldTrim(t *testing.T) {
	cfg := Config{ContextLimit: 4000, CtxOverSizeAllowed: 8000}
	cases := []struct {
		name  string
		est   int
		tools bool
		trunc bool
		want  bool
	}{
		{"quiet turn over limit", 4500, false, false, true},
		{"tool burst under ceiling", 5000, true, false, false},
		{"tool burst over ceiling", 8500, true, false, true},
		{"truncated at 4900", 4900, true, true, true},
		{"under limit", 1000, true, true, false},
		{"truncated but estimate under limit", 1200, true, true, false},
	}
	for _, c := range cases {
		if got := shouldTrim(cfg, c.est, c.tools, c.trunc); got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
	// ContextLimit == 0 means compression is off; only the reactive overflow
	// path in askAI may trim in that configuration.
	if shouldTrim(Config{}, 90000, true, true) {
		t.Error("limit disabled: shouldTrim returned true")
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
