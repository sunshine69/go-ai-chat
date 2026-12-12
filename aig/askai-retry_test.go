package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// readAllBody copies the request body into buf.
func readAllBody(r *http.Request, buf *strings.Builder) error {
	b, err := io.ReadAll(r.Body)
	if err != nil {
		return err
	}
	buf.Write(b)
	return nil
}

// A backend that dies mid-generation (partial chunk, then abrupt close) on
// EVERY request: streamOnce surfaces a non-trim error class (unexpected EOF),
// askAI must nudge and retry within the bounded retry budget instead of
// surfacing the raw error on the first failure — and give up cleanly once
// the budget is spent.
func TestAskAIBoundedProgressOnPersistentStreamError(t *testing.T) {
	calls := 0
	var lastBodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		buf := new(strings.Builder)
		_ = readAllBody(r, buf)
		lastBodies = append(lastBodies, buf.String())

		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintln(w, `data: {"id":"1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"stalled mid-stream"},"finish_reason":""}]}`)
		fmt.Fprintln(w)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		hj, _ := w.(http.Hijacker)
		if hj != nil {
			if conn, _, err := hj.Hijack(); err == nil {
				conn.Close() // abrupt close -> streamOnce error, no DONE sentinel
				return
			}
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	old := lastRequestWasTruncated
	lastRequestWasTruncated = false
	defer func() { lastRequestWasTruncated = old }()

	cfg := Config{BaseURL: srv.URL, Model: "m", MaxTokens: 100, MaxRepeatPattern: 10,
		StallTimeout: 5 * time.Second, Timeout: 60 * time.Second}
	msgs := []Message{msg("user", "do the thing", "")}
	start := time.Now()
	content, _, _, err := askAI(t.Context(), cfg, msgs, false)
	elapsed := time.Since(start)
	// Either outcome is acceptable only insofar as it was BOUNDED: the
	// budget runs out and askAI returns instead of spinning until the stall
	// watchdog kills the stream.
	if err == nil {
		t.Logf("askAI accepted the turn without error (content %q)", content)
	}
	if calls < 2 {
		t.Fatalf("expected several bounded retries before giving up, got %d call(s)", calls)
	}
	if calls > 20 {
		t.Fatalf("retry budget not respected: %d calls", calls)
	}
	if elapsed > 30*time.Second {
		t.Fatalf("turn took %v — spinning until the stall watchdog", elapsed)
	}
	// The stall recovery must actually nudge: a later request's history is
	// strictly bigger than the first (the nudge message lands), so the turn
	// makes forward progress instead of replaying the identical payload.
	if len(lastBodies) > 1 {
		grew := false
		for i := 1; i < len(lastBodies); i++ {
			if len(lastBodies[i]) > len(lastBodies[0]) {
				grew = true
			}
		}
		if !grew {
			t.Fatalf("retries replayed the identical payload %d time(s) — nudge never landed", len(lastBodies))
		}
	}
}

// The reactive trim must compress hard enough to get under the backend
// ceiling: the backend cut the first request short (finish_reason=length),
// askAI trims and retries, and the retry must fit under ContextLimit.
func TestAskAIReactiveTrimReachesHalfLimit(t *testing.T) {
	// ~45 question blocks of ~600 bytes each ≈ 6800 tokens — comfortably
	// over the budgets below. MaxTokens is set (the /maxtoken contract: the
	// compression target lands at most AT MaxTokens) and ContextLimit is
	// stricter, so it tightens the budget to 4000.
	msgs := []Message{msg("system", "instructions", "")}
	for i := 0; i < 45; i++ {
		msgs = append(msgs,
			msg("user", big(300)+" question number "+fmt.Sprint(i), ""),
			msg("assistant", big(300)+" answer for question", ""),
		)
	}
	if est := contextSize(msgs); est < 6000 {
		t.Fatalf("history too small for the test: %d", est)
	}

	var sizes []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		buf := new(strings.Builder)
		_ = readAllBody(r, buf)
		// Approximate the wire token estimate from the request body.
		sizes = append(sizes, len(buf.String())/4)
		w.Header().Set("Content-Type", "text/event-stream")
		if len(sizes) == 1 {
			// First request overflows: backend cuts the generation short.
			fmt.Fprint(w, `data: {"id":"1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"partial"},"finish_reason":"length"}]}`+"\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		// Retried request: clean final answer.
		fmt.Fprint(w, `data: {"id":"1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"done after trim"},"finish_reason":"stop"}]}`+"\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	old := lastRequestWasTruncated
	lastRequestWasTruncated = false
	defer func() { lastRequestWasTruncated = old }()

	cfg := Config{BaseURL: srv.URL, Model: "m", ContextLimit: 4000, MaxTokens: 8000, CtxOverSizeAllowed: 9000,
		MaxRepeatPattern: 10, StallTimeout: 5}
	content, _, _, err := askAI(t.Context(), cfg, msgs, false)
	if err != nil {
		t.Fatalf("askAI errored: %v", err)
	}
	if !strings.Contains(content, "done after trim") {
		t.Fatalf("answer lost: %q", content)
	}
	if len(sizes) < 2 {
		t.Fatalf("no retry after overflow")
	}
	// The trim targets the compression budget (ContextLimit when stricter),
	// so the retry must land well under the limit the backend rejected.
	if sizes[1] >= sizes[0] {
		t.Fatalf("retry not smaller than the overflowed request: %d >= %d", sizes[1], sizes[0])
	}
	if sizes[1] > 4000 {
		t.Fatalf("retry still over the context limit: wire %d tokens", sizes[1])
	}
}
