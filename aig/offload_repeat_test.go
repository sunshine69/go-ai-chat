package main

import (
	"context"
	"strings"
	"testing"
)

// fatTail builds an over-budget tail mimicking the live session that exposed
// the repeated-instruction loop: a giant tool result, an interrupted answer,
// and TWO stacked [CONTEXT OFFLOAD] instructions.
func fatTail(instCount int) []Message {
	msgs := []Message{
		{Role: "system", Content: "sys"},
		{Role: "user", Content: "[Conversation summary — context offloaded]\n" + strings.Repeat("old summary facts. ", 60)},
		{Role: "user", Content: "read the big file"},
		{Role: "assistant", Content: "", ToolCalls: []ToolCall{{ID: "t1", Type: "function", Function: struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		}{Name: "text_cat", Arguments: `{"path":"big.json"}`}}}},
		{Role: "tool", ToolCallID: "t1", Name: "text_cat", Content: strings.Repeat("fat payload line. ", 16000)},
		{Role: "assistant", Content: "Good — the big file went in. [This answer was interrupted before it was complete. Do not treat it as final; continue from here if asked.]"},
	}
	for i := 0; i < instCount; i++ {
		msgs = append(msgs, Message{Role: "user", Content: offloadInstruction(400)})
	}
	return msgs
}

// The exact failure from the live session: the model answered the offload
// instruction with TEXT (echoing its previous answer), the turn got
// interrupted, and the next iteration found TWO instructions in the history.
// hasPendingOffloadInstruction must report pending, and the proactive check
// must rebuild instead of appending a third instruction.
func TestPendingInstructionDetectedAndNotDuplicated(t *testing.T) {
	msgs := fatTail(2)
	if !hasPendingOffloadInstruction(msgs) {
		t.Fatal("stacked unanswered instructions must be detected as pending")
	}
	// Once an assistant text reply follows the instruction, it is answered.
	answered := append(msgs[:len(msgs):len(msgs)], Message{Role: "assistant", Content: "ok"})
	if hasPendingOffloadInstruction(answered) {
		t.Fatal("instruction followed by an assistant reply must NOT be pending")
	}
	// lastOffloadAnswerText must extract the interrupted text answer between
	// the last instruction and the end.
	withReply := append(msgs[:len(msgs):len(msgs)], Message{Role: "assistant", Content: "Here is my summary of everything so far: " + strings.Repeat("facts. ", 30)})
	if s := lastOffloadAnswerText(withReply); len(s) < 40 {
		t.Fatalf("lastOffloadAnswerText should find the text answer, got %q", s)
	}
	if s := lastOffloadAnswerText(msgs); s != "" {
		t.Fatalf("no answer after the instruction — expected empty, got %q", s)
	}
}

// The echo/no-op guard path used to return the window verbatim even when it
// was still over budget — the size never changed, so the next iteration
// appended ANOTHER instruction: the repeated-nudge infinite loop. The guard
// must now cut the window down to the target.
func TestEchoGuardShrinksOverBudgetWindow(t *testing.T) {
	cfg := Config{ContextLimit: 40000, MaxContextTokens: 80000, MaxTokens: 4000}
	msgs := fatTail(2)
	before := contextSize(msgs)
	if before <= offloadTargetTokens(cfg) {
		t.Fatalf("test setup: history %d tok must exceed target %d", before, offloadTargetTokens(cfg))
	}
	// Echo: the model "summarizes" by echoing the existing summary marker.
	summary := "[Conversation summary — context offloaded]\n" + strings.Repeat("old summary facts. ", 60)
	out := rebuildOffloadWindow(context.Background(), cfg, msgs, summary)
	after := contextSize(out)
	if after > offloadTargetTokens(cfg) {
		t.Fatalf("echo guard left window at %d tok (> target %d) — the loop would re-trigger", after, offloadTargetTokens(cfg))
	}
	if after >= before {
		t.Fatalf("window did not shrink: %d -> %d tok", before, after)
	}
	// The giant tool payload must be gone.
	for _, m := range out {
		if strings.Contains(extractText(m), "fat payload line") {
			t.Fatal("giant tool payload survived the echo-guard shrink")
		}
	}
}

// The fold path also returns without size checks — verify a fold that keeps a
// bloated tail gets shrunk too.
func TestFoldPathShrinksOverBudgetWindow(t *testing.T) {
	cfg := Config{ContextLimit: 40000, MaxContextTokens: 80000, MaxTokens: 4000}
	msgs := fatTail(0)
	newSum := strings.Repeat("NEW facts about the refactor. ", 60)
	before := contextSize(msgs)
	out := rebuildOffloadWindow(context.Background(), cfg, msgs, newSum)
	after := contextSize(out)
	if after > offloadTargetTokens(cfg) {
		t.Fatalf("fold path left window at %d tok (> target %d)", after, offloadTargetTokens(cfg))
	}
	if after >= before {
		t.Fatalf("window did not shrink: %d -> %d tok", before, after)
	}
}
