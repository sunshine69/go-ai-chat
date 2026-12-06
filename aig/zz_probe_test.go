package main

import "testing"

func TestProbeSkip2(t *testing.T) {
	msgs := []Message{
		ctxMsg("user", "pinned-1", true),
		ctxMsg("user", "free-1", false),
		ctxMsg("assistant", "free-2", false),
		ctxMsg("user", "pinned-2", true),
	}
	t.Logf("msgs[0].Pinned=%v", msgs[0].Pinned)
	t.Logf("skipPinnedAtHead(msgs,0)=%d", skipPinnedAtHead(msgs, 0))
	out := dropOldestUnit(msgs, 0)
	t.Logf("len=%d contents=%v", len(out), contents(out))
}