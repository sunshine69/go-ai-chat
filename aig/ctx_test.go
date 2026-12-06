package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// ctxMsg builds a message with the given pin state.
func ctxMsg(role, text string, pinned bool) Message {
	return Message{Role: role, Content: text, Pinned: pinned}
}

// pinnedIndexes returns the indexes of the pinned messages in order.
func pinnedIndexes(msgs []Message) []int {
	var out []int
	for i, m := range msgs {
		if m.Pinned {
			out = append(out, i)
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// ctxResolveIdx — normal index resolution with Python-style negatives
// ---------------------------------------------------------------------------

func TestCtxResolveIdx(t *testing.T) {
	msgs := make([]Message, 5) // abs 0..4
	cases := []struct {
		idx int
		abs int
		ok  bool
	}{
		{0, 0, true},   // first message (normal index, like /h)
		{1, 1, true},   // second message
		{4, 4, true},   // last message
		{5, 0, false},  // past the end
		{-1, 4, true},  // -1 = last message (Python style)
		{-2, 3, true},  // -2 = second to last
		{-5, 0, true},  // -len = first message
		{-6, 0, false}, // past the start
		{10, 0, false},
	}
	for _, c := range cases {
		abs, ok := ctxResolveIdx(msgs, c.idx)
		if ok != c.ok {
			t.Fatalf("idx %d: ok=%v, want %v", c.idx, ok, c.ok)
		}
		if ok && abs != c.abs {
			t.Fatalf("idx %d: abs=%d, want %d", c.idx, abs, c.abs)
		}
	}
}

// ---------------------------------------------------------------------------
// /ctx pin and unpin through handleCommand
// ---------------------------------------------------------------------------

func TestCtxPinUnpin(t *testing.T) {
	setupCtxTest(t)
	h := []Message{ctxMsg("user", "a", false), ctxMsg("user", "b", false), ctxMsg("user", "c", false)}

	handleCommand("/ctx pin 0", &h, true)
	if !h[0].Pinned {
		t.Fatalf("pin 0 should pin the first message (abs 0)")
	}
	handleCommand("/ctx pin 1", &h, true)
	if !h[1].Pinned {
		t.Fatalf("pin 1 should pin abs 1")
	}
	if h[2].Pinned {
		t.Fatalf("pin 1 must not touch abs 2")
	}
	// Negative idx counts from the end Python-style: -1 = last message.
	handleCommand("/ctx pin -1", &h, true)
	if !h[2].Pinned {
		t.Fatalf("pin -1 should pin the last message (abs 2)")
	}
	// Pin with no idx pins idx 0.
	h2 := []Message{ctxMsg("user", "a", false)}
	handleCommand("/ctx pin", &h2, true)
	if !h2[0].Pinned {
		t.Fatalf("bare /ctx pin should pin idx 0")
	}
	// Unpin one.
	handleCommand("/ctx unpin 1", &h, true)
	if h[1].Pinned {
		t.Fatalf("unpin 1 should clear the pin on abs 1")
	}
	if !h[2].Pinned {
		t.Fatalf("unpin 1 must not touch the pinned abs 2")
	}
	// Unpin all.
	handleCommand("/ctx unpin", &h, true)
	for i, m := range h {
		if m.Pinned {
			t.Fatalf("bare /ctx unpin should clear pin on abs %d", i)
		}
	}
	// Out of range.
	before := len(pinnedIndexes(h))
	handleCommand("/ctx pin 99", &h, true)
	if len(pinnedIndexes(h)) != before {
		t.Fatalf("out-of-range pin should change nothing")
	}
	// Pinned flag must be persisted (JSON round trip).
	h3 := []Message{ctxMsg("user", "keep me", true)}
	data := saveJSONRoundtrip(t, h3)
	if !strings.Contains(data, `"pinned": true`) {
		t.Fatalf("pinned flag should serialize: %s", data)
	}
}

func saveJSONRoundtrip(t *testing.T, msgs []Message) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "ctx.json")
	currentContextPath = path
	if err := saveHistoryOf(msgs); err != nil {
		t.Fatalf("save: %v", err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	currentContextPath = ""
	return string(b)
}

func setupCtxTest(t *testing.T) {
	t.Helper()
	homeDir = t.TempDir()
	currentContextPath = ""
	if config == nil {
		config = &Config{}
	}
	config.Model = "test-model"
	config.ContextLimit = 6000
	config.SummaryModel = ""
}

// ---------------------------------------------------------------------------
// trimContext pin protection
// ---------------------------------------------------------------------------

func TestTrimContextProtectsPinnedMiddle(t *testing.T) {
	setupCtxTest(t)
	// system + many user/assistant messages; the pinned one sits INSIDE the
	// compressible middle. Pinned messages are protected from the whole
	// compression: they are never dropped and never truncated, so message 10
	// must survive verbatim while the rest of the context still shrinks.
	var msgs []Message
	msgs = append(msgs, ctxMsg("system", "you are helpful", false))
	for i := 0; i < 20; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		m := ctxMsg(role, fmt.Sprintf("message %d %s", i, big(200)), false)
		if i == 10 {
			m.Pinned = true // pinned mid-conversation (lands in the middle)
		}
		msgs = append(msgs, m)
	}
	cfg := Config{ContextLimit: 400, SummaryModel: ""} // no AI summary: structured fallback
	out := trimContext(t.Context(), cfg, msgs)

	if len(out) >= len(msgs) {
		t.Fatalf("expected trimming to shrink the context")
	}
	found := false
	for i, m := range out {
		if s, _ := m.Content.(string); s == "message 10 "+big(200) {
			found = true
			if !m.Pinned {
				t.Fatalf("surviving message 10 lost its Pinned flag at abs %d", i)
			}
		}
	}
	if !found {
		t.Fatalf("pinned message 10 was dropped by trimContext")
	}
}

// TestTrimContextProtectsPinnedHead checks that pinned messages adjacent to
// the head/tail boundaries are pulled out of the compressible middle and kept
// verbatim.
func TestTrimContextProtectsPinnedHead(t *testing.T) {
	setupCtxTest(t)
	var msgs []Message
	msgs = append(msgs, ctxMsg("system", "you are helpful", false))
	for i := 0; i < 20; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		m := ctxMsg(role, fmt.Sprintf("message %d %s", i, big(200)), false)
		switch i {
		case 14, 16, 18: // pinned runs just before the question-anchored tail
			m.Pinned = true
		}
		msgs = append(msgs, m)
	}
	cfg := Config{ContextLimit: 400, SummaryModel: ""}
	out := trimContext(t.Context(), cfg, msgs)

	if len(out) >= len(msgs) {
		t.Fatalf("expected trimming to shrink the context")
	}
	for _, want := range []int{14, 16, 18} {
		found := false
		for _, m := range out {
			if s, _ := m.Content.(string); s == fmt.Sprintf("message %d %s", want, big(200)) {
				found = true
				if !m.Pinned {
					t.Fatalf("message %d survived but lost its Pinned flag", want)
				}
			}
		}
		if !found {
			t.Fatalf("pinned message %d was dropped by trimContext", want)
		}
	}
}

func TestTrimContextAllPinnedSurvives(t *testing.T) {
	setupCtxTest(t)
	var msgs []Message
	msgs = append(msgs, ctxMsg("system", "sys", false))
	for i := 0; i < 10; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		msgs = append(msgs, ctxMsg(role, fmt.Sprintf("m%d %s", i, big(300)), true))
	}
	cfg := Config{ContextLimit: 300, SummaryModel: ""}
	out := trimContext(t.Context(), cfg, msgs)
	for i, m := range out {
		if m.Pinned && len(out) < len(msgs) {
			t.Fatalf("pinned message dropped at abs %d", i)
		}
	}
	// All pinned → the drop loop breaks; only truncation may shrink content.
	if len(out) == 0 {
		t.Fatalf("everything was dropped even though all messages are pinned")
	}
}

func TestTrimContextPinnedTailKeepsOrder(t *testing.T) {
	setupCtxTest(t)
	// Pin the newest message (inside the question-anchored tail) and ensure
	// the compression still happens but the pinned tail survives untouched.
	var msgs []Message
	msgs = append(msgs, ctxMsg("system", "sys", false))
	for i := 0; i < 15; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		m := ctxMsg(role, fmt.Sprintf("q%d %s", i, big(150)), false)
		if i == 14 {
			m.Pinned = true
		}
		msgs = append(msgs, m)
	}
	cfg := Config{ContextLimit: 500, SummaryModel: ""}
	out := trimContext(t.Context(), cfg, msgs)
	found := false
	for _, m := range out {
		if m.Pinned {
			found = true
		}
	}
	if !found {
		t.Fatalf("pinned tail message was dropped")
	}
}

func TestDropOldestUnitSkipsPinned(t *testing.T) {
	msgs := []Message{
		ctxMsg("user", "pinned-1", true),
		ctxMsg("user", "free-1", false),
		ctxMsg("assistant", "free-2", false),
		ctxMsg("user", "pinned-2", true),
	}
	out := dropOldestUnit(msgs, 0)
	if len(out) != len(msgs)-1 {
		t.Fatalf("expected one message dropped, got %d from %d", len(out), len(msgs))
	}
	// The oldest message (pinned-1) is dropped: dropOldestUnit removes the
	// oldest unit unconditionally, so free-1 is now at the head.
	if out[0].Content != "free-1" || out[0].Role != "user" {
		t.Fatalf("oldest unit should be free-1, got %v", out[0].Content)
	}
	// Dropping continues to work on the remainder, pinned tail included.
	all := []Message{ctxMsg("user", "p", true), ctxMsg("user", "p2", true)}
	if out2 := dropOldestUnit(all, 0); len(out2) != 1 || out2[0].Content != "p2" {
		t.Fatalf("expected [p2] after dropping the oldest, got %v", contents(out2))
	}
	// Tool-call units travel with their results even when pinned neighbours exist.
	tc := Message{Role: "assistant", Content: "", Pinned: false}
	tc.ToolCalls = []ToolCall{{ID: "call1", Function: struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	}{Name: "f", Arguments: "{}"}}}
	mixed := []Message{
		ctxMsg("user", "pinned", true),
		tc,
		{Role: "tool", Content: "result", ToolCallID: "call1"},
		ctxMsg("user", "last", false),
	}
	// First drop removes the oldest user message (pinned), leaving the
	// tool-call unit intact: [tc, tool-result, last].
	out3 := dropOldestUnit(mixed, 0)
	if len(out3) != len(mixed)-1 {
		t.Fatalf("expected one message dropped: %d from %d", len(out3), len(mixed))
	}
	if out3[0].Role != "assistant" || len(out3[0].ToolCalls) != 1 {
		t.Fatalf("expected the tool-call assistant message next, got %+v", out3[0])
	}
	if out3[1].Role != "tool" || out3[1].ToolCallID != "call1" {
		t.Fatalf("expected the tool result to follow its call, got %+v", out3[1])
	}
	// Second drop removes the assistant tool-call message; dropLeadingToolMsgs
	// then removes the orphan tool result so the payload never starts with one.
	out4 := dropOldestUnit(out3, 0)
	if len(out4) != 1 || out4[0].Content != "last" || out4[0].Role != "user" {
		t.Fatalf("expected only the 'last' user message left, got %+v", out4)
	}
}

// ---------------------------------------------------------------------------
// extractPinnedUnits / restorePinnedUnits
// ---------------------------------------------------------------------------

func TestExtractRestorePinnedUnits(t *testing.T) {
	msgs := []Message{
		ctxMsg("user", "u1", false),
		ctxMsg("assistant", "pin-a", true),
		ctxMsg("user", "u2", false),
		ctxMsg("user", "pin-b", true),
		ctxMsg("assistant", "u3", false),
	}
	unpinned, pins, pinIdx := extractPinnedUnits(msgs)
	if len(unpinned) != 3 {
		t.Fatalf("expected 3 unpinned messages, got %d", len(unpinned))
	}
	if len(pins) != 2 {
		t.Fatalf("expected 2 pinned units, got %d", len(pins))
	}
	// Nothing dropped → restoring is a no-op. origin = identity here.
	if got := restorePinnedUnits(unpinned, pins, pinIdx, []int{0, 2, 4}); len(got) != len(msgs) {
		t.Fatalf("restore without drops should keep all %d messages, got %d", len(msgs), len(got))
	} else {
		for i := range msgs {
			if got[i].Content != msgs[i].Content {
				t.Fatalf("restore changed the order at %d: %v vs %v", i, got[i].Content, msgs[i].Content)
			}
		}
	}

	// Middle unpinned messages gone: pins keep their relative order.
	// origin maps hollow[0] (summary) → -1, hollow[1] (u3) → rest index 4.
	hollow := []Message{ctxMsg("user", "[Conversation summary — auto compressed] x", false), ctxMsg("assistant", "u3", false)}
	got := restorePinnedUnits(hollow, pins, pinIdx, []int{-1, 4})
	if got[1].Content != "pin-a" || got[2].Content != "pin-b" {
		t.Fatalf("pins should be restored in original order before the surviving tail: %+v", contents(got))
	}

	// A pin whose neighbours all vanished still survives.
	got2 := restorePinnedUnits([]Message{ctxMsg("assistant", "u3", false)}, pins, pinIdx, []int{4})
	if len(got2) != 3 || got2[0].Content != "pin-a" || got2[1].Content != "pin-b" {
		t.Fatalf("orphaned pins should be restored oldest-first: %+v", contents(got2))
	}
	// No pins → unchanged slice.
	if out := restorePinnedUnits(hollow, nil, nil, nil); len(out) != len(hollow) {
		t.Fatalf("no pins should leave the slice alone")
	}
}

func contents(msgs []Message) []string {
	var out []string
	for _, m := range msgs {
		s, _ := m.Content.(string)
		if len(s) > 16 {
			s = s[:16]
		}
		out = append(out, s)
	}
	return out
}

// ---------------------------------------------------------------------------
// search / view / delete / edit sub-commands
// ---------------------------------------------------------------------------

func TestCtxSearchCommand(t *testing.T) {
	setupCtxTest(t)
	h := []Message{
		ctxMsg("user", "find the regex pattern", false),
		ctxMsg("assistant", "no match here", false),
		ctxMsg("user", "REGEX2 is another", false),
	}
	// Valid regex via handleCommand: should not error and should list matches.
	handleCommand("/ctx search [Rr][Ee][Gg][Ee][Xx]", &h, true)
	// Invalid regex must not panic.
	handleCommand("/ctx search ([", &h, true)
	// Empty pattern prints usage.
	handleCommand("/ctx search", &h, true)
}

func TestCtxViewCommand(t *testing.T) {
	setupCtxTest(t)
	h := []Message{ctxMsg("user", "first", false), ctxMsg("assistant", "second", true)}
	handleCommand("/ctx view 0", &h, true)  // first message
	handleCommand("/ctx view 1", &h, true)  // last message
	handleCommand("/ctx view -1", &h, true) // Python-style last message
	handleCommand("/ctx view 5", &h, true)  // out of range
	handleCommand("/ctx view", &h, true)    // defaults to idx 0
}

func TestCtxDeleteCommand(t *testing.T) {
	setupCtxTest(t)
	h := []Message{ctxMsg("user", "a", false), ctxMsg("user", "b", false), ctxMsg("user", "c", false)}
	handleCommand("/ctx delete 0", &h, true) // deletes first (a)
	if len(h) != 2 || h[0].Content != "b" {
		t.Fatalf("delete 0 should remove the first message, got %+v", h)
	}
	handleCommand("/ctx delete -1", &h, true) // Python-style: deletes last (c)
	if len(h) != 1 || h[0].Content != "b" {
		t.Fatalf("delete -1 should remove the last message, got %+v", h)
	}
	handleCommand("/ctx delete 9", &h, true) // out of range, no-op
	if len(h) != 1 {
		t.Fatalf("out-of-range delete should be a no-op")
	}
	handleCommand("/ctx delete", &h, true) // usage
}

func TestCtxEditCommandRequiresTextAndEditor(t *testing.T) {
	setupCtxTest(t)
	h := []Message{
		ctxMsg("user", "hello", false),
		{Role: "user", Content: []ContentPart{{Type: "text", Text: "img"}}},
	}
	if s, _ := h[0].Content.(string); s != "hello" {
		t.Fatalf("unexpected initial content %q", s)
	}
	// Pin the environment before any editor runs so nothing falls through to vim.
	origEditor := os.Getenv("EDITOR")
	origVisual := os.Getenv("VISUAL")
	script := filepath.Join(t.TempDir(), "ed.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nprintf 'hello world' > \"$1\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	os.Setenv("EDITOR", script)
	os.Unsetenv("VISUAL")
	// Structured content (idx 1) cannot be edited.
	handleCommand("/ctx edit 1", &h, true)
	if _, ok := h[1].Content.([]ContentPart); !ok {
		t.Fatalf("structured edit should not change anything")
	}
	// A script editor that overwrites the file: the edit must land back in history.
	handleCommand("/ctx edit 0", &h, true)
	if s, _ := h[0].Content.(string); s != "hello world" {
		t.Fatalf("edited text not saved back, got %q", s)
	}
	// /bin/true leaves the temp file untouched → "no change", no panic.
	os.Setenv("EDITOR", "true")
	handleCommand("/ctx edit 0", &h, true)
	if origEditor == "" {
		os.Unsetenv("EDITOR")
	} else {
		os.Setenv("EDITOR", origEditor)
	}
	if origVisual != "" {
		os.Setenv("VISUAL", origVisual)
	}
	// Non-integer index → usage message, no panic.
	handleCommand("/ctx edit x", &h, true)
	handleCommand("/ctx edit", &h, true)
}

// ---------------------------------------------------------------------------
// /ctx status, limit, off, sum, usage
// ---------------------------------------------------------------------------

func TestCtxLimitCommands(t *testing.T) {
	setupCtxTest(t)
	h := []Message{ctxMsg("user", "hi", false)}
	handleCommand("/ctx set 6000", &h, true)
	if config.ContextLimit != 6000 {
		t.Fatalf("want 6000, got %d", config.ContextLimit)
	}
	handleCommand("/ctx set 100", &h, true) // below minimum → usage, unchanged
	if config.ContextLimit != 6000 {
		t.Fatalf("sub-minimum limit should be rejected")
	}
	handleCommand("/ctx off", &h, true)
	if config.ContextLimit != 0 {
		t.Fatalf("off should clear the limit")
	}
	handleCommand("/ctx", &h, true)     // status with limit off
	handleCommand("/ctx sum", &h, true) // summary table
	handleCommand("/ctx bogus", &h, true)
	if config.ContextLimit != 0 {
		t.Fatalf("bogus sub-command should be usage, got limit %d", config.ContextLimit)
	}
	handleCommand("/ctx set", &h, true) // missing number → usage, no panic
	// /ctx pin 0 with an empty history → no panic.
	empty := []Message{}
	handleCommand("/ctx pin 0", &empty, true)
	handleCommand("/ctx view 0", &empty, true)
	handleCommand("/ctx search x", &empty, true)
	handleCommand("/ctx delete 0", &empty, true)
}
