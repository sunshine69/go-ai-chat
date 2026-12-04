package main

import (
	"strings"
	"testing"
)

func toolCallMsg(id string, names ...string) Message {
	var tcs []ToolCall
	for _, n := range names {
		tcs = append(tcs, ToolCall{ID: id, Type: "function", Function: struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		}{Name: n, Arguments: "{}"}})
	}
	return Message{Role: "assistant", Content: "calling tools", ToolCalls: tcs}
}

func toolMsg(id, name string) Message {
	return Message{Role: "tool", ToolCallID: id, Name: name, Content: "ok"}
}

func TestDropUnpairedToolTail(t *testing.T) {
	tests := []struct {
		name  string
		in    []Message
		want  int // expected length
		last  string
		lastC string
	}{
		{
			name: "no tools — untouched",
			in:   []Message{{Role: "user", Content: "q"}, {Role: "assistant", Content: "a"}},
			want: 2, last: "assistant", lastC: "a",
		},
		{
			name: "assistant tool-call turn with no results is dropped",
			in:   []Message{{Role: "user", Content: "q"}, toolCallMsg("t1", "read_file")},
			want: 1, last: "user", lastC: "q",
		},
		{
			name: "complete tool-call turn is kept",
			in: []Message{
				{Role: "user", Content: "q"},
				toolCallMsg("t1", "read_file"),
				toolMsg("t1", "read_file"),
			},
			want: 3, last: "tool", lastC: "ok",
		},
		{
			name: "partial results drop both the call turn and the results",
			in: []Message{
				{Role: "user", Content: "q"},
				toolCallMsg("t1", "read_file", "write_file"),
				toolMsg("t1", "read_file"), // second result never arrived (Ctrl-C)
			},
			want: 1, last: "user", lastC: "q",
		},
		{
			name: "orphan tool results without a call turn are dropped",
			in:   []Message{{Role: "user", Content: "q"}, toolMsg("t9", "ghost")},
			want: 1, last: "user", lastC: "q",
		},
		{
			name: "earlier complete tool pairs survive",
			in: []Message{
				{Role: "user", Content: "q"},
				toolCallMsg("t1", "read_file"), toolMsg("t1", "read_file"),
				{Role: "assistant", Content: "first answer"},
				toolCallMsg("t2", "grep"), // interrupted before its result
			},
			want: 4, last: "assistant", lastC: "first answer",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := dropUnpairedToolTail(tc.in)
			if len(got) != tc.want {
				t.Fatalf("len = %d, want %d: %+v", len(got), tc.want, got)
			}
			if len(got) > 0 {
				last := got[len(got)-1]
				if last.Role != tc.last {
					t.Errorf("last role = %q, want %q", last.Role, tc.last)
				}
				if s, ok := last.Content.(string); ok && s != tc.lastC {
					t.Errorf("last content = %q, want %q", s, tc.lastC)
				}
			}
			// No orphan tool message may remain at the tail.
			if len(got) > 0 && got[len(got)-1].Role == "tool" {
				// ok only if preceded by a tool-call turn with >= results
				n := 0
				for i := len(got) - 1; i >= 0 && got[i].Role == "tool"; i-- {
					n++
				}
				if got[len(got)-1-n].Role != "assistant" || len(got[len(got)-1-n].ToolCalls) < n {
					t.Errorf("orphan tool tail left behind: %+v", got)
				}
			}
		})
	}
}

func TestCommitInterruptedTurnKeepsQuestionAndReasoning(t *testing.T) {
	hist := []Message{
		{Role: "system", Content: "sys"},
		{Role: "user", Content: "my question"},
	}
	// What askAI hands back when cancelled mid-stream.
	l_history := append([]Message{}, hist...)

	commitInterruptedTurn(&hist, l_history, "partial answer", "lots of reasoning", false)

	if len(hist) != 3 {
		t.Fatalf("history len = %d, want 3: %+v", len(hist), hist)
	}
	if hist[1].Role != "user" || hist[1].Content != "my question" {
		t.Errorf("user question lost: %+v", hist[1])
	}
	last := hist[2]
	if last.Role != "assistant" {
		t.Errorf("last role = %q, want assistant", last.Role)
	}
	s, _ := last.Content.(string)
	if !strings.HasPrefix(s, "partial answer") {
		t.Errorf("partial answer lost: %q", s)
	}
	if !strings.Contains(s, interruptMarker) {
		t.Errorf("interrupt marker missing: %q", s)
	}
	if last.Thinking != "lots of reasoning" {
		t.Errorf("thinking = %q, want %q", last.Thinking, "lots of reasoning")
	}
}

func TestCommitInterruptedTurnNoAnswerYet(t *testing.T) {
	hist := []Message{{Role: "user", Content: "q"}}
	commitInterruptedTurn(&hist, append([]Message{}, hist...), "", "", false)

	if len(hist) != 2 {
		t.Fatalf("history len = %d, want 2", len(hist))
	}
	s, _ := hist[1].Content.(string)
	if !strings.Contains(s, "before it produced any answer") {
		t.Errorf("empty-answer placeholder missing: %q", s)
	}
	// Content must never be an empty string — some backends reject that.
	if strings.TrimSpace(s) == "" {
		t.Errorf("content is empty: %q", s)
	}
}

func TestInterruptedAnswerNeverEmpty(t *testing.T) {
	for _, in := range []string{"", "   ", "\n\r", "some text\n\n"} {
		got := interruptedAnswer(in)
		if strings.TrimSpace(got) == "" {
			t.Errorf("interruptedAnswer(%q) = %q, want non-empty", in, got)
		}
	}
	if got := interruptedAnswer("hello"); !strings.HasPrefix(got, "hello") {
		t.Errorf("interruptedAnswer dropped the partial text: %q", got)
	}
}

func TestRollbackFailedTurn(t *testing.T) {
	base := []Message{{Role: "system", Content: "sys"}, {Role: "user", Content: "earlier q"}}
	withQuestion := append(append([]Message{}, base...), Message{Role: "user", Content: "new q"})

	var hist []Message
	rollbackFailedTurn(&hist, withQuestion, 2)
	if len(hist) != 2 {
		t.Fatalf("len = %d, want 2: %+v", len(hist), hist)
	}
	if hist[1].Content != "earlier q" {
		t.Errorf("wrong rollback point: %+v", hist[1])
	}
	if hist[1].Role != "user" {
		t.Errorf("rollback dropped the earlier turn: %+v", hist)
	}

	// An empty base (first question of a session) rolls back to nothing.
	rollbackFailedTurn(&hist, []Message{{Role: "user", Content: "q1"}}, 0)
	if len(hist) != 0 {
		t.Fatalf("len = %d, want 0", len(hist))
	}

	// baseLen beyond the slice is clamped instead of panicking.
	rollbackFailedTurn(&hist, []Message{{Role: "user", Content: "q"}}, 99)
	if len(hist) != 1 {
		t.Fatalf("len = %d, want 1", len(hist))
	}
}

func TestTurnProducedSomething(t *testing.T) {
	if !turnProducedSomething("", "", true) {
		t.Error("interrupted turns must always be kept")
	}
	if !turnProducedSomething("text", "", false) {
		t.Error("content counts as something")
	}
	if !turnProducedSomething("", "thinking", false) {
		t.Error("reasoning counts as something")
	}
	if turnProducedSomething("", "", false) {
		t.Error("nothing produced should not count as something")
	}
	if turnProducedSomething("  ", "\n", false) {
		t.Error("whitespace should not count as something")
	}
}

func TestCommitInterruptedTurnDropsHalfToolLoop(t *testing.T) {
	hist := []Message{{Role: "user", Content: "q"}}
	l_history := append([]Message{}, hist...)
	l_history = append(l_history, toolCallMsg("t1", "read_file", "list_dir"))
	l_history = append(l_history, toolMsg("t1", "read_file"))

	commitInterruptedTurn(&hist, l_history, "so far", "think", false)

	for _, m := range hist {
		if m.Role == "tool" {
			t.Fatalf("tool result survived an interrupted tool loop: %+v", hist)
		}
	}
	if len(hist) != 2 {
		t.Fatalf("history len = %d, want 2: %+v", len(hist), hist)
	}
	if hist[1].Role != "assistant" || len(hist[1].ToolCalls) != 0 {
		t.Errorf("dangling tool-call turn survived: %+v", hist[1])
	}
}
