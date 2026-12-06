package main

import "testing"

func TestDbgSkip(t *testing.T) {
	msgs := []Message{
		ctxMsg("user", "pinned-1", true),
		ctxMsg("user", "free-1", false),
		ctxMsg("assistant", "free-2", false),
		ctxMsg("user", "pinned-2", true),
	}
	for i := range msgs {
		t.Logf("in[%d] role=%s content=%v pinned=%v end=%d", i, msgs[i].Role, msgs[i].Content, msgs[i].Pinned, pinnedUnitEnd(msgs, i))
	}
	out := dropOldestUnit(msgs, 0)
	for i, m := range out {
		t.Logf("out[%d] role=%s content=%v pinned=%v", i, m.Role, m.Content, m.Pinned)
	}
}