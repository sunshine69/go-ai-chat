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
	// The four rules: size >= MaxTokens compresses; mid tool-call the burst
	// allowance doubles it (CtxOverSizeAllowed, default 2×); below
	// MaxTokens/2 (the floor, 20000 by default) nothing happens at all.
	cfg := Config{ContextLimit: 8000}
	cases := []struct {
		name  string
		est   int
		tools bool
		trunc bool
		want  bool
	}{
		{"under floor", 1000, true, true, false},
		{"above floor, under budget", 4500, false, false, false},
		{"at budget", 8000, false, false, true},
		{"over budget", 9000, false, false, true},
		{"truncated mid-burst under ceiling", 8500, true, true, true},
		{"tool burst under ceiling", 8500, true, false, false},
		{"tool burst at ceiling", 16000, true, false, true},
	}
	for _, c := range cases {
		if got := shouldTrim(cfg, c.est, c.tools, c.trunc); got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}

	// ContextLimit set: the single budget rule — the
	// trigger is size >= ContextLimit, not half of it.
	cfg = Config{ContextLimit: 50000}
	if shouldTrim(cfg, 24999, false, false) {
		t.Error("under the floor: shouldTrim returned true")
	}
	if shouldTrim(cfg, 49999, false, false) {
		t.Error("under max tokens: shouldTrim returned true")
	}
	if !shouldTrim(cfg, 50000, false, false) {
		t.Error("at max tokens: shouldTrim returned false")
	}
	if !shouldTrim(cfg, 60000, false, false) {
		t.Error("over max tokens: shouldTrim returned false")
	}

	// Mid tool-call burst: the allowance doubles to CtxOverSizeAllowed (2× the
	// budget by default), so 90000 under a 100000 ceiling must NOT compress —
	// the model is allowed to carry full tool results through a burst.
	cfg = Config{ContextLimit: 50000, CtxOverSizeAllowed: 100000}
	if shouldTrim(cfg, 90000, true, false) {
		t.Error("tool burst under the ceiling: shouldTrim returned true")
	}
	if !shouldTrim(cfg, 110000, true, false) {
		t.Error("tool burst past the ceiling: shouldTrim returned false")
	}
	// A backend cut-off overrides the burst allowance: the plain rule 2
	// trigger is size >= ContextLimit, so 40000 must NOT compress but 60000 must.
	if shouldTrim(cfg, 40000, true, true) {
		t.Error("truncated mid-burst under the budget: shouldTrim returned true")
	}
	if !shouldTrim(cfg, 60000, true, true) {
		t.Error("truncated over the budget: shouldTrim returned false")
	}

	// No context limit: nothing is trimmed below the 20000 floor.
	if shouldTrim(Config{}, 19999, false, false) {
		t.Error("no context limit, under floor: shouldTrim returned true")
	}
	if !shouldTrim(Config{}, 20000, false, false) {
		t.Error("no context limit, at floor: shouldTrim returned false")
	}
	if shouldTrim(Config{}, 5000, true, true) {
		t.Error("no context limit, under floor despite truncation: shouldTrim returned true")
	}

	// No max tokens but an explicit context limit: the limit still applies,
	// once the floor is cleared.
	cfg = Config{ContextLimit: 30000, CtxOverSizeAllowed: 60000}
	if !shouldTrim(cfg, 31000, false, false) {
		t.Error("over context limit past the floor: shouldTrim returned false")
	}
	if shouldTrim(cfg, 20000, false, false) {
		t.Error("under context limit: shouldTrim returned true")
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
