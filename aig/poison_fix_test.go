package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

func mkTC2(name, args string) ToolCall {
	tc := ToolCall{ID: "id_" + name, Type: "function"}
	tc.Function.Name = name
	tc.Function.Arguments = args
	return tc
}

// 1. truncateToTarget must not write through into the caller's slice.
func TestFixTruncateDoesNotMutateCaller(t *testing.T) {
	orig := `{"content": "` + strings.Repeat("x", 4000) + `"}`
	msgs := []Message{
		{Role: "user", Content: "q"},
		{Role: "assistant", ToolCalls: []ToolCall{mkTC2("w", orig)}},
		{Role: "tool", Content: strings.Repeat("r", 4000)},
		{Role: "user", Content: "q2"},
		{Role: "assistant", Content: "a2"},
		{Role: "user", Content: "q3"},
	}
	_ = truncateToTarget(msgs, 100)
	if msgs[1].ToolCalls[0].Function.Arguments != orig {
		t.Fatalf("caller's tool-call arguments were mutated in place")
	}
}

// 2. Cutting oversized tool-call arguments must leave valid JSON. This is the
// self-poisoning bug: the old byte-cut emitted a raw LF inside a string
// literal, which is exactly what llama-server rejects.
func TestFixTruncatedArgsStayValidJSON(t *testing.T) {
	cases := []string{
		`{"command": "echo one\ntwo\nthree"}`,
		`{"path": "a.txt", "content": "` + strings.Repeat("line\n", 500) + `"}`,
		`{"nested": {"deep": "` + strings.Repeat("y", 3000) + `"}}`,
		`{"list": ["` + strings.Repeat("z", 2000) + `", "b"]}`,
	}
	for i, args := range cases {
		msgs := []Message{
			{Role: "user", Content: "q"},
			{Role: "assistant", ToolCalls: []ToolCall{mkTC2("w", args)}},
			{Role: "tool", Content: strings.Repeat("r", 3000)},
			{Role: "user", Content: "q2"},
			{Role: "assistant", Content: "a2"},
			{Role: "user", Content: "q3"},
		}
		out := truncateToTarget(msgs, 200)
		got := out[1].ToolCalls[0].Function.Arguments
		if got == args {
			continue // left intact by design — that is allowed
		}
		if !json.Valid([]byte(got)) {
			t.Errorf("case %d: cut arguments are NOT valid JSON: %q", i, snippet(got))
		}
		for j := 0; j < len(got); j++ {
			if got[j] < 0x20 && got[j] != '\t' {
				t.Errorf("case %d: raw control byte at %d in %q", i, j, snippet(got))
				break
			}
		}
	}
}

// 3. The legacy len-3 floor may only widen the exempt zone, never shrink it.
// Regression: it used to do `if len(out)-3 > protectFrom`, which MOVED the
// boundary right and pulled the caller's protected tail messages into the
// "cut first" bucket — shredding the newest turns. Discriminator: the
// oversized payload in the protected window (idx 6, 4800B) is bigger than the
// one in the older region (idx 2, 4000B). Old code: idx 6 counted as "older"
// and was the biggest there, so it was cut first. Fixed code: idx 2 goes first
// and the newest messages stay intact.
func TestFixLegacyFloorHonoursCallerProtection(t *testing.T) {
	mk := func(s string) Message { return Message{Role: "user", Content: s} }
	msgs := []Message{
		mk("q1"), mk("a1"), mk(strings.Repeat("OLD ", 1000)), // idx 2: 4000B
		mk("a2"), mk("q3"), mk("a3"),
		mk(strings.Repeat("LATEST QUESTION ", 300)), // idx 6: 4800B, protected
		mk("q4"), mk("a4"), mk("q5"),
	}
	out := truncateToTarget(msgs, 1900, len(msgs)-6)
	older, window := len(textOf(out[2])), len(textOf(out[6]))
	t.Logf("idx2 (older region) 4000 -> %d ; idx6 (protected) 4800 -> %d", older, window)
	if older == 4000 && window < 4800 {
		t.Errorf("protected-window message was cut while the older one survived: "+
			"boundary moved right (caller said %d, legacy floor used %d)", len(msgs)-6, len(msgs)-3)
	}
	for _, i := range []int{8, 9} {
		if len(textOf(out[i])) != len(textOf(msgs[i])) {
			t.Errorf("newest message %d was damaged", i)
		}
	}
}

// 4. cutToFit must never split a rune.
func TestFixCutToFitIsRuneSafe(t *testing.T) {
	text := strings.Repeat("a", 99) + "😀😀" + strings.Repeat("b", 99)
	bad := 0
	for budget := 1; budget <= 60; budget++ {
		if got := cutToFit(text, budget); !utf8.ValidString(got) {
			bad++
		}
	}
	if bad != 0 {
		t.Errorf("cutToFit produced invalid UTF-8 for %d of 60 budgets", bad)
	}
}

// 5. sanitizeToolCallArguments must be idempotent and must repair
// structurally truncated JSON, not just escape it.
func TestFixSanitizeToolArgsIdempotentAndRepairing(t *testing.T) {
	// already-valid input is returned byte-for-byte
	valid := `{"path": "a", "cmd": "echo b"}`
	if got := sanitizeToolCallArguments(valid, newCharStats()); got != valid {
		t.Errorf("valid args were re-encoded: %q", snippet(got))
	}
	// repeated application cannot drift
	poisoned := "{\"path\": \"a.txt\nhello}"
	st := newCharStats()
	once := sanitizeToolCallArguments(poisoned, st)
	if !json.Valid([]byte(once)) {
		t.Errorf("first pass did not produce parseable JSON: %q", snippet(once))
	}
	twice := sanitizeToolCallArguments(once, newCharStats())
	if twice != once {
		t.Errorf("not idempotent: %q -> %q", snippet(once), snippet(twice))
	}
	// a truncated document (dangling escape + open literal) must be closed
	cut := `{"command": "echo one\ntwo\nthree\`
	fixed := sanitizeToolCallArguments(cut, newCharStats())
	if !json.Valid([]byte(fixed)) {
		t.Errorf("truncated doc not repaired: %q", snippet(fixed))
	}
}

// 6. Every recovery class streamOnce can emit must reach its switch case.
func TestFixClassifyStreamErrorCoversAllClasses(t *testing.T) {
	wanted := map[error]string{
		errMalformedToolCall: "MALFORMED TOOL CALL",
		errStreamCutoff:      "STREAM CUTOFF DETECTED",
		errMentalLoop:        "AI HAS BECOME MENTAL",
		errStreamStalled:     "AI STREAM STALLED",
		errStuckLoop:         "AI HAS STUCK LOOP",
		errEndpointParse:     "ENDPOINT PARSE ERROR",
	}
	for sentinel, class := range wanted {
		// exactly how streamOnce now reports it
		err := fmt.Errorf("%w", sentinel)
		if got := classifyStreamError(err); got != class {
			t.Errorf("%v classified as %q, want %q", err, got, class)
		}
		if !errors.Is(err, sentinel) {
			t.Errorf("%v does not unwrap to its sentinel", err)
		}
	}
	if got := classifyStreamError(errors.New("something else")); got != "" {
		t.Errorf("unclassified error got %q", got)
	}
}

func snippet(s string) string {
	if len(s) > 80 {
		return s[:80] + "…"
	}
	return s
}
