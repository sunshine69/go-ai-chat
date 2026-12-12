package main

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

// tailUserCount counts user messages in the slice after the system head.
func tailUserCount(out []Message) int {
	c := 0
	for _, m := range out {
		if m.Role == "user" {
			c++
		}
	}
	return c
}

func userMsgs(msgs []Message) []Message {
	var out []Message
	for _, m := range msgs {
		if m.Role == "user" {
			out = append(out, m)
		}
	}
	return out
}

// buildHistory builds: [system] + n question blocks.
// Each block: user question, assistant answer, assistant tool_call, tool result.
func buildHistory(n int) []Message {
	msgs := []Message{msg("system", "instructions", "")}
	for i := 0; i < n; i++ {
		msgs = append(msgs,
			msg("user", big(200)+" question "+string(rune('A'+i)), ""),
			msg("assistant", big(200)+" answer", ""),
			Message{Role: "assistant", Content: "calling", ToolCalls: []ToolCall{testToolCall("id", "read")}},
			Message{Role: "tool", Content: big(300), ToolCallID: "id"},
		)
	}
	return msgs
}

// The base tail (newest keepTail messages) must contain the user's questions:
// with 5-message blocks the fixed 12-message tail started mid tool-burst and
// dropped the newest question from the preserved tail. The tail must now be
// anchored on user messages.
func TestTrimTailKeepsLatestUserQuestions(t *testing.T) {
	msgs := buildHistory(10)
	// The last 5 user/assistant pairs are the safe zone; a limit below that
	// zone still must not touch it, it only shrinks the middle.
	out := trimContext(context.Background(), Config{ContextLimit: 3000}, msgs)

	// The last user question of the conversation is the live request — it must
	// survive verbatim.
	last := userMsgs(msgs)[9]
	found := false
	for _, m := range userMsgs(out) {
		if m.Content == last.Content {
			found = true
		}
	}
	if !found {
		t.Fatal("newest user question lost during compression")
	}

	// The preserved tail (messages after the summary marker) must start with
	// or contain a user question, not only tool chatter.
	var inTail []Message
	pastSummary := false
	for _, m := range out {
		if strings.HasPrefix(textOf(m), summaryPrefix) {
			pastSummary = true
			continue
		}
		if pastSummary {
			inTail = append(inTail, m)
		}
	}
	if len(inTail) == 0 {
		t.Fatal("no tail after summary — everything was compressed")
	}
	hasUser := false
	for _, m := range inTail {
		if m.Role == "user" {
			hasUser = true
		}
	}
	if !hasUser {
		t.Fatalf("preserved tail has no user question: first role %q", inTail[0].Role)
	}
}

// When the newest messages are pure tool chatter (no user question), the
// boundary moves toward the start until keepTailMinUsers user questions are
// preserved.
func TestComputeTailStartExpandsOverToolChatter(t *testing.T) {
	rest := []Message{
		msg("user", "q0", ""),
		msg("assistant", "a0", ""),
		msg("user", "q1", ""),
		msg("assistant", "a1", ""),
		msg("user", "q2", ""),
		msg("assistant", "a2", ""),
		msg("user", "q3", ""),
		// 9 trailing tool-chatter messages — no user question among them, so
		// the newest 5 (the base tail) contain zero user questions and the
		// boundary must move toward the start.
		Message{Role: "assistant", Content: "tc", ToolCalls: []ToolCall{testToolCall("i1", "r")}},
		Message{Role: "tool", Content: big(100), ToolCallID: "i1"},
		Message{Role: "assistant", Content: "tc", ToolCalls: []ToolCall{testToolCall("i2", "r")}},
		Message{Role: "tool", Content: big(100), ToolCallID: "i2"},
		Message{Role: "assistant", Content: "tc", ToolCalls: []ToolCall{testToolCall("i3", "r")}},
		Message{Role: "tool", Content: big(100), ToolCallID: "i3"},
		Message{Role: "assistant", Content: "tc", ToolCalls: []ToolCall{testToolCall("i4", "r")}},
		Message{Role: "tool", Content: big(100), ToolCallID: "i4"},
		Message{Role: "assistant", Content: "final answer", ToolCalls: []ToolCall{testToolCall("i5", "r")}},
	}
	start := computeTailStart(rest)
	tail := rest[start:]

	users := 0
	for _, m := range tail {
		if m.Role == "user" {
			users++
		}
	}
	if users < keepTailMinUsers {
		t.Fatalf("tail holds %d user questions, want >= %d", users, keepTailMinUsers)
	}
	if tail[0].Role != "user" {
		t.Fatalf("tail does not begin on a user message, got %q", tail[0].Role)
	}
}

// With a normal tail that already has a user question, the boundary stays at
// the fixed base size (no over-preservation).
func TestComputeTailStartStaysAtBaseWhenTailHasUser(t *testing.T) {
	rest := []Message{
		msg("user", "q0", ""),
		msg("assistant", "a0", ""),
		msg("user", "q1", ""),
		msg("assistant", "a1", ""),
		msg("user", "q2", ""),
		msg("assistant", "a2", ""),
		msg("user", "q3", ""),
	}
	start := computeTailStart(rest)
	if start != len(rest)-keepTail {
		t.Fatalf("boundary moved unexpectedly: got %d, want %d", start, len(rest)-keepTail)
	}
}

// The newest safePairs user/assistant pairs are never compressed, dropped or
// truncated — even with a tiny limit. Older content gives way; the live
// exchange survives verbatim.
func TestTrimNeverTouchesLastFivePairs(t *testing.T) {
	// Each question is unique so a match in the output is unambiguous.
	msgs := []Message{msg("system", "instructions", "")}
	for i := 0; i < 12; i++ {
		msgs = append(msgs,
			msg("user", fmt.Sprintf("question-number-unique-%d", i), ""),
			msg("assistant", big(200), ""),
			Message{Role: "assistant", Content: "calling", ToolCalls: []ToolCall{testToolCall("id", "read")}},
			Message{Role: "tool", Content: big(300), ToolCallID: "id"},
		)
	}
	// A tiny limit: compression must still leave the protected tail alone,
	// it just cannot reach the target — that is the safe zone winning.
	cfg := Config{ContextLimit: 500}
	out := trimContext(context.Background(), cfg, msgs)

	// Locate the start of the safe zone in the output by content (the head
	// message and summary marker shift positions) and compare verbatim.
	want := msgs[len(msgs)-4*safePairs:]
	start := -1
	for i := len(out) - 1; i >= 0; i-- {
		if out[i].Role == "user" && textOf(out[i]) == textOf(want[0]) {
			start = i
			break
		}
	}
	if start < 0 {
		t.Fatal("safe zone not found in output")
	}
	got := out[start:]
	if len(got) != len(want) {
		t.Fatalf("safe zone length = %d, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i].Role != want[i].Role || textOf(got[i]) != textOf(want[i]) {
			t.Fatalf("safe-zone message %d altered: want %q/%q got %q/%q",
				i, want[i].Role, textOf(want[i]), got[i].Role, textOf(got[i]))
		}
	}
}

// safePairStart always lands on a user message when one exists, so tool units
// are never split, and returns 0 when there are no user questions at all.
func TestSafePairStartLandsOnUserBoundary(t *testing.T) {
	rest := []Message{
		msg("user", "q0", ""),
		msg("assistant", "a0", ""),
		msg("user", "q1", ""),
		msg("assistant", "a1", ""),
		msg("user", "q2", ""),
		msg("assistant", "a2", ""),
		Message{Role: "assistant", Content: "tc", ToolCalls: []ToolCall{testToolCall("s1", "r")}},
		Message{Role: "tool", Content: big(100), ToolCallID: "s1"},
	}
	if got := safePairStart(rest); rest[got].Role != "user" {
		t.Fatalf("safe boundary is not a user message: idx %d role %q", got, rest[got].Role)
	}
	// 3 user questions — at most safePairs — so everything is protected.
	if got := safePairStart(rest); got != 0 {
		t.Fatalf("short history: safePairStart = %d, want 0", got)
	}
	// No user questions anywhere: the whole slice is the safe zone.
	toolOnly := []Message{
		Message{Role: "assistant", Content: "tc", ToolCalls: []ToolCall{testToolCall("s2", "r")}},
		Message{Role: "tool", Content: big(100), ToolCallID: "s2"},
	}
	if got := safePairStart(toolOnly); got != 0 {
		t.Fatalf("tool-only history: safePairStart = %d, want 0", got)
	}
	// More pairs than safePairs: boundary is the start of the newest 5 pairs.
	many := []Message{}
	for i := 0; i < 8; i++ {
		many = append(many, msg("user", "q", ""), msg("assistant", "a", ""))
	}
	if got, want := safePairStart(many), 6; got != want {
		t.Fatalf("safePairStart = %d, want %d", got, want)
	}
	// Exactly safePairs questions: everything is protected.
	small := []Message{}
	for i := 0; i < safePairs; i++ {
		small = append(small, msg("user", "q", ""), msg("assistant", "a", ""))
	}
	if got := safePairStart(small); got != 0 {
		t.Fatalf("short history: safePairStart = %d, want 0", got)
	}
}

// Question-anchored tail must still never orphan tool results.
func TestTrimTailQuestionAnchorNoOrphans(t *testing.T) {
	msgs := buildHistory(12)
	// Extend with a final tool burst that has no user question after it.
	msgs = append(msgs,
		Message{Role: "assistant", Content: "tc", ToolCalls: []ToolCall{testToolCall("z1", "r")}},
		Message{Role: "tool", Content: big(500), ToolCallID: "z1"},
	)
	out := trimContext(context.Background(), Config{ContextLimit: 2000}, msgs)

	ids := map[string]bool{}
	for _, m := range out {
		for _, tc := range m.ToolCalls {
			ids[tc.ID] = true
		}
	}
	for _, m := range out {
		if m.Role == "tool" && !ids[m.ToolCallID] {
			t.Fatalf("orphan tool result kept: %s", m.ToolCallID)
		}
	}
	if len(out) > 0 && out[0].Role == "tool" {
		t.Fatal("orphan tool message at head")
	}
}
