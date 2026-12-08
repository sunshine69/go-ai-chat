package main

import (
	"context"
	"strings"
	"testing"
)

// Regression: trimContext used to panic (index out of range [0] with length 0)
// when the tail was a run of parallel tool-call turns — dropOldestFromTail
// could return an empty slice and the caller indexed [0] on it.
func TestCtxTrimContextParallelToolTailNoPanic(t *testing.T) {
	big := strings.Repeat("result payload ", 400)
	mk := func(role, content string) Message {
		return Message{Role: role, Content: content}
	}
	hist := []Message{mk("system", "sys prompt")}
	hist = append(hist, mk("user", "do the thing"))
	for turn := 0; turn < 2; turn++ {
		hist = append(hist, Message{
			Role:    "assistant",
			Content: "thinking out loud " + strings.Repeat("x", 200),
			ToolCalls: []ToolCall{
				mkTC("a"+string(rune('0'+turn)), "{\"command\": \"echo hi\"}"),
				mkTC("b"+string(rune('0'+turn)), "{\"command\": \"echo yo\"}"),
			},
		})
		for k := 0; k < 2; k++ {
			hist = append(hist, Message{Role: "tool", Content: big, ToolCallID: "id"})
		}
	}
	cfg := Config{ContextLimit: 1200}
	got := trimContext(context.Background(), cfg, hist)
	if len(got) == 0 {
		t.Fatal("trimContext returned nothing")
	}
	t.Logf("survived: %d messages, ~%d tokens", len(got), contextSize(got))
}

func mkTC(name, args string) ToolCall {
	tc := ToolCall{ID: "id_" + name, Type: "function"}
	tc.Function.Name = name
	tc.Function.Arguments = args
	return tc
}
