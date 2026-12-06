package main

import (
	"fmt"
	"testing"
)

// copy of the function body with prints
func dropOldestUnitDebug(msgs []Message, offset int) []Message {
	for offset < len(msgs) && msgs[offset].Pinned {
		offset = pinnedUnitEnd(msgs, offset)
	}
	if offset >= len(msgs) {
		return msgs
	}
	end := offset + 1
	if msgs[offset].Role == "assistant" && len(msgs[offset].ToolCalls) > 0 {
		ids := make(map[string]bool, len(msgs[offset].ToolCalls))
		for _, tc := range msgs[offset].ToolCalls {
			ids[tc.ID] = true
		}
		for end < len(msgs) && msgs[end].Role == "tool" && ids[msgs[end].ToolCallID] {
			end++
		}
	}
	out := make([]Message, 0, len(msgs)-(end-offset))
	out = append(out, msgs[:offset]...)
	out = append(out, msgs[end:]...)
	return out
}

func TestDbgCompare(t *testing.T) {
	msgs := []Message{
		ctxMsg("user", "pinned-1", true),
		ctxMsg("user", "free-1", false),
		ctxMsg("assistant", "free-2", false),
		ctxMsg("user", "pinned-2", true),
	}
	a := dropOldestUnitDebug(msgs, 0)
	b := dropOldestUnit(msgs, 0)
	fmt.Println("debug:", contents(a))
	fmt.Println("real :", contents(b))
	fmt.Println("same len:", len(a), len(b))
}