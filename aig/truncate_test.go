package main

import (
	"strings"
	"testing"
)

// truncateToTarget is the floor used when dropping whole messages cannot get
// under the target. It must cut the biggest payloads first, keep the newest
// messages intact, never re-shred a summary, and never reach the target by
// leaving tool calls orphaned.
func TestTruncateToTargetCutsLargestFirst(t *testing.T) {
	msgs := []Message{
		msg("system", "instructions", ""),
		{Role: "user", Content: "[Conversation summary — auto compressed]\n" + big(1200)},
		msg("user", "the original ask", ""),
		{Role: "assistant", Content: "calling", ToolCalls: []ToolCall{testToolCall("t1", "read")}},
		{Role: "tool", Content: big(20000), ToolCallID: "t1"},
		msg("user", "current request", ""),
	}
	target := 800
	out := truncateToTarget(msgs, target, len(msgs))

	if got := contextSize(out); got > target {
		t.Fatalf("target not reached: %d > %d", got, target)
	}
	if out[len(out)-1].Content != "current request" {
		t.Fatalf("newest request was cut: %v", out[len(out)-1].Content)
	}
	summary := textOf(out[1])
	if !strings.HasPrefix(summary, "[Conversation summary") || len(summary) < 1200 {
		t.Fatalf("summary re-shredded: %d chars", len(summary))
	}
	// The huge tool result is the payload that had to shrink.
	tool := textOf(out[4])
	if len(tool) >= 20000 {
		t.Fatal("oversized tool result untouched")
	}
	if !strings.Contains(tool, truncMarker) {
		t.Fatal("tool result truncated without a marker")
	}
	if len(out[3].ToolCalls) != 1 || out[3].ToolCalls[0].ID != "t1" || out[4].ToolCallID != "t1" {
		t.Fatal("assistant/tool pair lost its link")
	}
	for _, m := range out {
		if m.Thinking != "" {
			t.Fatal("reasoning survived truncation")
		}
	}
}

func TestTruncateToTargetKeepsToolCallIDs(t *testing.T) {
	msgs := []Message{
		msg("system", "s", ""),
		{Role: "assistant", Content: big(16000), ToolCalls: []ToolCall{testToolCall("keep-me", "grep")}},
		{Role: "tool", Content: big(4000), ToolCallID: "keep-me"},
		msg("user", "ask", ""),
	}
	out := truncateToTarget(msgs, 600, len(msgs))
	found := false
	for _, m := range out {
		for _, tc := range m.ToolCalls {
			if tc.ID == "keep-me" {
				found = true
			}
		}
	}
	if !found {
		t.Fatal("tool call ID dropped — its tool result is now orphaned")
	}
	if got := contextSize(out); got > 600 {
		t.Fatalf("target not reached: %d", got)
	}
}

func TestTruncateToTargetNoOpUnderTarget(t *testing.T) {
	msgs := []Message{msg("system", "s", ""), msg("user", "hi", "")}
	out := truncateToTarget(msgs, 5000, len(msgs))
	if len(out) != len(msgs) || out[1].Content != "hi" {
		t.Fatal("under-target context was modified")
	}
	if truncateToTarget(msgs, 0, len(msgs)) == nil {
		t.Fatal("target 0 must be a no-op, not a wipe")
	}
}
