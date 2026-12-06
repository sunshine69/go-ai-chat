package main

import "testing"

func TestDbgStepByStep(t *testing.T) {
	msgs := []Message{
		ctxMsg("user", "pinned-1", true),
		ctxMsg("user", "free-1", false),
		ctxMsg("assistant", "free-2", false),
		ctxMsg("user", "pinned-2", true),
	}
	offset := 0
	if offset < len(msgs) && msgs[offset].Pinned {
		t.Logf("entering skip loop; pinnedUnitEnd=%d", pinnedUnitEnd(msgs, offset))
		offset = pinnedUnitEnd(msgs, offset)
		t.Logf("offset now %d, msgs[offset]=%v", offset, msgs[offset].Content)
	}
	t.Logf("final offset=%d, pinned=%v len=%d", offset, msgs[offset].Pinned, len(msgs))
	end := offset + 1
	if msgs[offset].Role == "assistant" && len(msgs[offset].ToolCalls) > 0 {
		t.Logf("toolcall branch taken")
	}
	out := make([]Message, 0, len(msgs)-(end-offset))
	out = append(out, msgs[:offset]...)
	out = append(out, msgs[end:]...)
	t.Logf("out=%v", contents(out))

	// now the real function
	real := dropOldestUnit(msgs, 0)
	t.Logf("real=%v", contents(real))
}