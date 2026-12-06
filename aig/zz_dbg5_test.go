package main

import "testing"

func TestDbgInlineLoop(t *testing.T) {
	msgs := []Message{
		ctxMsg("user", "pinned-1", true),
		ctxMsg("user", "free-1", false),
	}
	offset := 0
	for offset < len(msgs) && msgs[offset].Pinned {
		offset = pinnedUnitEnd(msgs, offset)
	}
	t.Logf("after loop offset=%d", offset)
	if offset < len(msgs) {
		end := offset + 1
		out := make([]Message, 0, len(msgs)-(end-offset))
		out = append(out, msgs[:offset]...)
		out = append(out, msgs[end:]...)
		t.Logf("inline out=%v", contents(out))
	}
}