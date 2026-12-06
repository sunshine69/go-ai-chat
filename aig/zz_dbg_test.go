package main

import (
	"fmt"
	"strings"
	"testing"
)

func TestDbgHead(t *testing.T) {
	var msgs []Message
	msgs = append(msgs, ctxMsg("system", "you are helpful", false))
	for i := 0; i < 20; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		m := ctxMsg(role, fmt.Sprintf("message %d %s", i, strings.Repeat("x", 200)), false)
		switch i {
		case 14, 16, 18:
			m.Pinned = true
		}
		msgs = append(msgs, m)
	}
	sys, rest := splitSystemHead(msgs)
	t.Logf("sys=%d rest=%d", len(sys), len(rest))
	for i, m := range rest {
		s, _ := m.Content.(string)
		if len(s) > 12 {
			s = s[:12]
		}
		t.Logf("  rest[%2d]: %-9s pin=%v %q", i, m.Role, m.Pinned, s)
	}
	t.Logf("tailStart=%d", computeTailStart(rest))
}
