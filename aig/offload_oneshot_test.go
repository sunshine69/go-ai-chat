package main

import (
	"context"
	"strings"
	"testing"
)

// The user-reported loop: the model calls save_context_summary on its own
// (offload disarmed), the window is rebuilt in place, and the model — seeing
// the rebuilt summary in-context — calls the tool AGAIN. Before the one-shot
// rule this ping-ponged forever ("Offload capture (disarmed) … / window
// already offloaded — folding … / ✂️ Kept tail alone is ~N tokens …").
//
// These tests pin the two invariants the fix guarantees, at the unit level
// (the askAI loop itself is exercised by the live repro tests):
//
//  1. A spontaneous rebuild shrinks the window to the target and strips the
//     unanswered save_context_summary turn — exactly like the CLI trigger.
//  2. A repeated call on an already-offloaded window does NOT grow the
//     window (the fold guard keeps the existing summary + tail and shrinks
//     to the target), so even if the askAI guard ever regressed the unit
//     level still cannot accumulate summaries.
func TestSpontaneousOffloadMatchesTriggerAndRepeatedCallCannotGrowWindow(t *testing.T) {
	cfg := Config{ContextLimit: 40000, MaxContextTokens: 80000, MaxTokens: 4000}
	target := offloadTargetTokens(cfg)

	// A fat, NOT-yet-offloaded history with a live, unanswered
	// save_context_summary turn at the end (the spontaneous-call shape).
	newSummary := strings.Repeat("fresh summary facts and figures. ", 80)
	fat := fatTail(0) // system + fat tool payload + assistant text
	fat = append(fat, Message{Role: "user", Content: "live question — keep me"})
	fat = append(fat, Message{Role: "assistant", Content: "", ToolCalls: []ToolCall{{ID: "offload_1", Type: "function", Function: struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	}{Name: offloadToolName, Arguments: `{"summary":"x"}`}}}})

	if contextSize(fat) <= target {
		t.Fatalf("setup: fat history %d tok must exceed target %d", contextSize(fat), target)
	}

	// 1. First (spontaneous) call: rebuild exactly like the disarmed capture.
	one := rebuildOffloadWindow(context.Background(), cfg, fat, newSummary)
	if sz := contextSize(one); sz > target {
		t.Fatalf("spontaneous rebuild left window at %d tok (> target %d)", sz, target)
	}
	for _, m := range one {
		for _, tc := range m.ToolCalls {
			if tc.Function.Name == offloadToolName {
				t.Fatal("unanswered save_context_summary turn survived the rebuild")
			}
		}
	}
	foundLive := false
	for _, m := range one {
		if strings.Contains(extractText(m), "live question — keep me") {
			foundLive = true
		}
	}
	if !foundLive {
		t.Fatal("the live user question was lost by the spontaneous rebuild")
	}

	// 2. The model mimics: calls the tool again on the rebuilt window with
	// the summary it just saw. Must not grow the window, must not stack
	// summaries, must keep the tail.
	two := rebuildOffloadWindow(context.Background(), cfg, one, newSummary)
	if contextSize(two) > target {
		t.Fatalf("repeated offload call grew the window to %d tok (> target %d)", contextSize(two), target)
	}
	if contextSize(two) > contextSize(one)+50 {
		t.Fatalf("repeated offload call grew the window: %d -> %d tok", contextSize(one), contextSize(two))
	}
	sums := 0
	for _, m := range two {
		if m.Role == "user" && strings.Contains(extractText(m), offloadSummaryMarker) {
			sums++
		}
	}
	if sums != 1 {
		t.Fatalf("repeated offload call stacked %d summary messages (want 1)", sums)
	}
	foundLive2 := false
	for _, m := range two {
		if strings.Contains(extractText(m), "live question — keep me") {
			foundLive2 = true
		}
	}
	if !foundLive2 {
		t.Fatal("repeated offload call lost the live tail")
	}
}

// stripSummaryEnvelope must remove the rebuilt-window header so shrink
// paths never stack two headers when re-feeding an existing summary.
// Uses the EXACT envelope shapes rebuildOffloadWindow and shrinkOffloadWindow
// produce.
func TestStripSummaryEnvelope(t *testing.T) {
	// rebuildOffloadWindow's summaryMsg (with disk note, ends ").").
	rebuildEnv := "[Conversation summary — context offloaded]\n" +
		"(The full conversation before this point was compressed to stay within the 20000-token budget. A copy is saved on disk at /root/.aig/context-x.md. Continue where you left off; the most recent turns below are verbatim.)\n\n" +
		"the actual summary text"
	if got := stripSummaryEnvelope(rebuildEnv); got != "the actual summary text" {
		t.Fatalf("rebuild envelope not stripped cleanly: %q", got)
	}
	// shrinkOffloadWindow's summaryMsg (no disk note, ends ").").
	shrinkEnv := "[Conversation summary — context offloaded]\n" +
		"(The full conversation before this point was compressed to stay within the 20000-token budget. Continue where you left off; the most recent turns below are verbatim.)\n\n" +
		"the actual summary text"
	if got := stripSummaryEnvelope(shrinkEnv); got != "the actual summary text" {
		t.Fatalf("shrink envelope not stripped cleanly: %q", got)
	}
	// Idempotent on bare text.
	if s := stripSummaryEnvelope("bare summary"); s != "bare summary" {
		t.Fatalf("bare summary must pass through: %q", s)
	}
}

// The answered-instruction detection: an instruction followed by ANY
// assistant message (text or tool call) is resolved — the pending detector
// must not fire again, which is what made the loop append a fresh
// instruction on every iteration.
func TestPendingInstructionResolvedByAnyAssistantReply(t *testing.T) {
	base := []Message{
		{Role: "system", Content: "sys"},
		{Role: "user", Content: offloadInstruction(400)},
	}
	// Unanswered: pending.
	if !hasPendingOffloadInstruction(base) {
		t.Fatal("instruction with no assistant reply must be pending")
	}
	// Answered with text: resolved.
	withText := append(append([]Message{}, base...), Message{Role: "assistant", Content: "ok"})
	if hasPendingOffloadInstruction(withText) {
		t.Fatal("instruction answered by assistant text must be resolved")
	}
	// Answered with a tool call: resolved.
	withTool := append(append([]Message{}, base...), Message{Role: "assistant", Content: "", ToolCalls: []ToolCall{{ID: "x", Type: "function", Function: struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	}{Name: offloadToolName, Arguments: `{}`}}}})
	if hasPendingOffloadInstruction(withTool) {
		t.Fatal("instruction answered by a tool call must be resolved")
	}
	// Resolved marker: never pending.
	resolved := append(append([]Message{}, base...), Message{Role: "user", Content: rewriteResolvedText(extractText(base[1]))})
	if hasPendingOffloadInstruction(resolved) {
		t.Fatal("resolved instruction must not be pending")
	}
	_ = context.Background()
}
