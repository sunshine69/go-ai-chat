package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// sseLines is a tiny SSE responder: one chunk per data line, [DONE] after.
func sseServer(chunks []string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, c := range chunks {
			io.WriteString(w, "data: "+c+"\n\n")
		}
		io.WriteString(w, "data: [DONE]\n\n")
	}))
}

const chunkContent = `{"id":"1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"half an answer"},"finish_reason":""}]}`
const chunkReason = `{"id":"1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"reasoning_content":"hmm"},"finish_reason":""}]}`

func streamCfg(srvURL string) Config {
	return Config{BaseURL: srvURL, Model: "m", Timeout: 10 * time.Second,
		MaxTokens: 100, MaxRepeatPattern: 10, StallTimeout: 5 * time.Second}
}

// A backend that cuts the generation short sends finish_reason "length".
// streamOnce must report it as the errOutputTruncated class (not a silent
// success and not the generic STREAM CUTOFF error) so askAI trims the
// context and retries instead of accepting a half-finished answer.
func TestStreamOnceFinishLengthFlagsOutputTruncated(t *testing.T) {
	// The "length" chunk arrives with content already buffered — the turn
	// processed non-empty output, so the empty-stream cutoff must not win.
	srv := sseServer([]string{chunkContent, chunkReason,
		`{"id":"1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"length"}]}`})
	defer srv.Close()

	content, thinking, toolCalls, err := streamOnce(context.Background(), streamCfg(srv.URL), []Message{{Role: "user", Content: "hi"}}, true)
	if !errors.Is(err, errOutputTruncated) {
		t.Fatalf("finish_reason=length: got err=%v, want errOutputTruncated", err)
	}
	if content == "" || thinking == "" {
		t.Fatalf("partial output lost: content=%q thinking=%q", content, thinking)
	}
	if len(toolCalls) != 0 {
		t.Fatalf("unexpected tool calls: %v", toolCalls)
	}
}

// A clean stop with content is not flagged, even after earlier thinking.
func TestStreamOnceFinishStopNotTruncated(t *testing.T) {
	srv := sseServer([]string{chunkReason, chunkContent,
		`{"id":"1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`})
	defer srv.Close()

	if _, _, _, err := streamOnce(context.Background(), streamCfg(srv.URL), []Message{{Role: "user", Content: "hi"}}, true); err != nil {
		t.Fatalf("clean stop flagged: %v", err)
	}
}

// A tool_calls finish signal with gathered tool calls is a clean turn —
// the truncation flag must not fire and swallow the tool calls.
func TestStreamOnceToolCallsWithLengthNotFlagged(t *testing.T) {
	tc := `{"index":0,"id":"tc1","type":"function","function":{"name":"read","arguments":"{\"p\":\"a\"}"}}`
	tcDone := `{"index":0,"id":"tc1","type":"function","function":{"name":"","arguments":""}}`
	srv := sseServer([]string{
		`{"id":"1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"tool_calls":[` + tc + `]},"finish_reason":""}]}`,
		`{"id":"1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"tool_calls":[` + tcDone + `]},"finish_reason":"tool_calls"}]}`,
	})
	defer srv.Close()

	_, _, toolCalls, err := streamOnce(context.Background(), streamCfg(srv.URL), []Message{{Role: "user", Content: "hi"}}, true)
	if err != nil {
		t.Fatalf("tool_calls turn errored: %v", err)
	}
	if len(toolCalls) != 1 || toolCalls[0].Function.Name != "read" {
		t.Fatalf("tool call lost: %+v", toolCalls)
	}
}

// Regression (the truncation-protected-tail bug): with a question-anchored
// tail, protectedFrom was computed in rest-coordinates and landed past the
// end of `trimmed`, so truncateToTarget clamped the boundary away and the
// protected tail was cut anyway — the "context nearly full, trim context"
// path destroyed the newest exchange it was supposed to protect.
func TestTruncateToTargetProtectsQuestionAnchoredTail(t *testing.T) {
	msgs := []Message{msg("system", "instructions", "")}
	for i := 0; i < 12; i++ {
		msgs = append(msgs,
			msg("user", "question-number-unique-x", ""),
			msg("assistant", big(200), ""),
			Message{Role: "assistant", Content: "calling", ToolCalls: []ToolCall{testToolCall("id", "read")}},
			Message{Role: "tool", Content: big(300), ToolCallID: "id"},
		)
	}
	out := make([]Message, len(msgs))
	copy(out, msgs)
	// Unreachable target: the protected tail must win over the target.
	res := truncateToTarget(out, 250, 29)

	// Everything from the protected boundary on is verbatim.
	for i := 29; i < len(msgs); i++ {
		if textOf(res[i]) != textOf(msgs[i]) {
			t.Fatalf("protected message %d cut: %q", i, textOf(res[i]))
		}
	}
	// The oldest unprotected content is what gives way.
	if contextSize(res) >= contextSize(msgs) {
		t.Fatal("nothing was cut")
	}
}

// The safe zone must survive even when the question-anchored tail is bigger
// than the safe zone (trailing tool chatter pushes tailStart back), and the
// safe zone must survive the progressive tail-shrink loop too: the loop's
// floor is the safe-zone boundary in tail-local coordinates, never the
// tailStart clamped earlier.
func TestTrimSafeZoneSurvivesToolChatterTail(t *testing.T) {
	msgs := []Message{msg("system", "instructions", "")}
	for i := 0; i < 8; i++ {
		msgs = append(msgs,
			msg("user", big(300)+" question "+string(rune('A'+i)), ""),
			msg("assistant", big(300)+" answer", ""),
		)
	}
	// A long trailing tool burst with no user question after it: computeTailStart
	// walks back well past the safe zone, and the tail-shrink loop must stop at
	// the safe-zone boundary rather than eating it.
	for j := 0; j < 8; j++ {
		msgs = append(msgs,
			Message{Role: "assistant", Content: "tc", ToolCalls: []ToolCall{testToolCall("b"+string(rune('a'+j)), "read")}},
			Message{Role: "tool", Content: big(500), ToolCallID: "b" + string(rune('a'+j))},
		)
	}
	out := trimContext(context.Background(), Config{ContextLimit: 800}, msgs)

	// The newest safePairs=5 questions are still there verbatim.
	users := userMsgs(out)
	if len(users) < safePairs {
		t.Fatalf("only %d user questions left after trim, want >= %d", len(users), safePairs)
	}
	for i := len(users) - safePairs; i < len(users); i++ {
		if !strings.Contains(textOf(users[i]), "question ") {
			t.Fatalf("safe-zone question %d altered/lost: %q", i, textOf(users[i]))
		}
	}
	// No orphan tool results anywhere.
	ids := map[string]bool{}
	for _, m := range out {
		for _, tc := range m.ToolCalls {
			ids[tc.ID] = true
		}
	}
	for _, m := range out {
		if m.Role == "tool" && !ids[m.ToolCallID] {
			t.Fatalf("orphan tool result kept: %s", m.ToolCallID)
		}
	}
}

// ---------------------------------------------------------------------------
// shouldTrim budget rules
// ---------------------------------------------------------------------------

// Rule 2: size >= MaxTokens compresses (ContextLimit only tightens the
// budget). Rule 3: mid tool-call the burst allowance (CtxOverSizeAllowed,
// 2× the budget by default) lifts the trigger. Rule 4: below the floor
// (MaxTokens/2, or 20000 by default) nothing is ever trimmed — not even
// with a truncation signal.
func TestShouldTrimBudgets(t *testing.T) {
	tests := []struct {
		name      string
		cfg       Config
		est       int
		burst     bool
		truncated bool
		want      bool
	}{
		{"maxtokens: under floor", Config{MaxTokens: 4000}, 1999, false, false, false},
		{"maxtokens: at budget", Config{MaxTokens: 4000}, 4000, false, false, true},
		{"maxtokens: stricter ctx limit tightens", Config{MaxTokens: 4000, ContextLimit: 1000}, 1000, false, false, true},
		{"maxtokens: burst under ceiling", Config{MaxTokens: 4000, CtxOverSizeAllowed: 8000}, 7000, true, false, false},
		{"maxtokens: burst past ceiling", Config{MaxTokens: 4000, CtxOverSizeAllowed: 8000}, 8500, true, false, true},
		{"maxtokens: truncation overrides burst, over budget", Config{MaxTokens: 4000, CtxOverSizeAllowed: 8000}, 4500, true, true, true},
		{"maxtokens: truncation under budget stays put", Config{MaxTokens: 4000, CtxOverSizeAllowed: 8000}, 2500, true, true, false},
		// The floor (20000 tokens) only applies with no MaxTokens setting,
		// so the ContextLimit/ceiling rows below stay above it.
		{"no maxtokens: under floor", Config{ContextLimit: 500}, 5000, false, false, false},
		{"no maxtokens: above floor under limit", Config{ContextLimit: 50000}, 25000, false, false, false},
		{"no maxtokens: above floor over limit", Config{ContextLimit: 50000}, 50000, false, false, true},
		{"burst relaxes to ceiling", Config{ContextLimit: 30000, CtxOverSizeAllowed: 90000}, 40000, true, false, false},
		{"burst past ceiling", Config{ContextLimit: 30000, CtxOverSizeAllowed: 90000}, 95000, true, false, true},
		{"truncation overrides burst allowance", Config{ContextLimit: 30000, CtxOverSizeAllowed: 90000}, 50000, true, true, true},
		{"truncation under limit: small cutoff not trimmed", Config{ContextLimit: 50000}, 25000, false, true, false},
		{"nothing configured above floor", Config{}, 25000, false, false, true},
	}
	for _, tt := range tests {
		if got := shouldTrim(tt.cfg, tt.est, tt.burst, tt.truncated); got != tt.want {
			t.Errorf("%s: shouldTrim=%t want %t", tt.name, got, tt.want)
		}
	}
}
