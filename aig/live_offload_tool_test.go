package main

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	u "github.com/sunshine69/golang-tools/utils"
)

// TestLiveOffloadToolCapture exercises the full offload flow against the real
// endpoint in .aigdotenv: an over-budget conversation, /offload on. The
// offload sub-call must answer with the save_context_summary TOOL (forced
// tool channel), the summary must be captured from the tool call, and the
// rebuilt window must carry system + summary + the last turns.
func TestLiveOffloadToolCapture(t *testing.T) {
	repoHome := homeDir
	homeDir = ".."
	loadDotEnv()
	// Live tests target the test endpoint, never the user's
	// .aigdotenv endpoint.
	os.Setenv("OPENAI_URL", "http://192.168.20.52:11434/v1/chat/completions")
	os.Setenv("OPENAI_MODEL", "qwen4-h")
	defer func() { homeDir = repoHome }()

	baseURL := u.Getenv("OPENAI_URL", "")
	model := u.Getenv("OPENAI_MODEL", "qwen4-h")
	if baseURL == "" {
		t.Skip("no OPENAI_URL configured")
	}

	msgs := []Message{{Role: "system", Content: "You are a helpful agent working in the repo."}}
	for i := 0; i < 60; i++ {
		msgs = append(msgs,
			Message{Role: "user", Content: fmt.Sprintf("Task %d: refactor the parser module and run the tests. ", i) + strings.Repeat("The parser handles token streams, quote repair and tool-call accumulation. Detailed notes follow. ", 60)},
			Message{Role: "assistant", Content: fmt.Sprintf("Task %d done: refactored parser/token.go, fixed the quote state machine, tests pass (42/42). Benchmarks unchanged at ~1.2M tok/s prefill. ", i) + strings.Repeat("Follow-up work identified in pkg/agent for the retry loop. ", 40)},
		)
	}
	msgs = append(msgs, Message{Role: "user", Content: "Now continue with the retry-loop refactor in pkg/agent."})

	cfg := Config{
		BaseURL:             baseURL,
		APIKey:              os.Getenv("OPENAI_API_KEY"),
		Model:               model,
		MaxTokens:           40000,
		ContextLimit:        8000, // force the offload trigger with this history
		MaxContextTokens:    40000,
		Timeout:             10 * time.Minute,
		StallTimeout:        u.Must(time.ParseDuration("90s")),
		OffloadContext:      true,
		SummaryModelTimeout: "900s",
	}

	before := contextSize(msgs)
	out := offloadContext(context.Background(), cfg, msgs)
	after := contextSize(out)
	t.Logf("offload: %d msgs (~%d tok) -> %d msgs (~%d tok)", len(msgs), before, len(out), after)
	if after >= before/2 {
		t.Errorf("offload did not shrink enough: %d -> %d", before, after)
	}

	// The rebuilt window must carry the summary and the live question.
	var hasSummary, hasQuestion bool
	for _, m := range out {
		txt := extractText(m)
		if strings.Contains(txt, offloadSummaryMarker) {
			hasSummary = true
		}
		if strings.Contains(txt, "retry-loop refactor in pkg/agent") {
			hasQuestion = true
		}
	}
	if !hasSummary {
		t.Errorf("rebuilt window has no summary message")
	}
	if !hasQuestion {
		t.Errorf("rebuilt window lost the live user question")
	}
	if capturedOffloadSummary != "" {
		t.Errorf("stale capture left behind: %q", capturedOffloadSummary[:min(60, len(capturedOffloadSummary))])
	}
}
