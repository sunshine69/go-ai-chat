package main

import (
	"context"
	"strings"
	"testing"
)

// TestTrimNeverEmptiesHistory: the API rejects an empty messages list with
// "messages must be a non-empty list". trimContext must never reduce the
// history to zero messages — not via the drop-oldest loop (protectFrom can
// be 0 when there is no system head and no user boundary), not via the
// head/tail split (empty rest), and streamOnce must never send an empty list.
func TestTrimNeverEmptiesHistory(t *testing.T) {
	// Degenerate history: a single oversized tool result, no system message,
	// no user message — safePairStart returns 0 so the old drop loop could
	// empty the payload entirely.
	msgs := []Message{
		msg("assistant", "calling", big(20000)),
		msg("tool", big(20000), ""),
	}
	// tool content must have a matching tool call id shape for realism;
	// reuse the tool result with an id instead:
	msgs = []Message{
		{Role: "assistant", Content: "calling", ToolCalls: []ToolCall{testToolCall("id1", "http_request")}},
		msg("tool", big(20000), ""),
	}
	out := trimContext(context.Background(), Config{ContextLimit: 500}, msgs)
	if len(out) == 0 {
		t.Fatal("trimContext emptied the history — API would reject with 'messages must be a non-empty list'")
	}

	// No system head at all + tiny target.
	out = trimContext(context.Background(), Config{ContextLimit: 500},
		[]Message{msg("user", "hi", "")})
	if len(out) == 0 {
		t.Fatal("trimContext emptied a one-message history")
	}

	// streamOnce guard: an empty history must surface as errContextExceeded
	// (so askAI trims and retries) rather than a raw 400 from the backend.
	_, _, _, err := streamOnce(context.Background(), Config{BaseURL: "http://127.0.0.1:1"}, nil, true)
	if err == nil || !strings.Contains(err.Error(), "empty") {
		t.Fatalf("streamOnce with empty history: got err %v, want an empty-history error", err)
	}
}
