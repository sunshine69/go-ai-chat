package main

import (
	"context"
	"fmt"
	u "github.com/sunshine69/golang-tools/utils"
	"os"
	"strings"
	"testing"
	"time"
)

// TestReproUserOverflowBudget reproduces the user's exact scenario:
// ContextLimit 40000 (budget), ~44k token history, SUMMARY_MODEL and
// SUMMARY_MODEL_URL UNSET (fallback to main model/endpoint), MaxTokens =
// ContextLimit exactly like loadConfig derives it. The backend reports a
// 40k window, so the summarize turn must fit prompt+completion inside it.
func TestReproUserOverflowBudget(t *testing.T) {
	repoHome := homeDir
	homeDir = ".."
	loadDotEnv()
	os.Setenv("OPENAI_URL", "http://192.168.20.52:11434/v1/chat/completions")
	os.Setenv("OPENAI_MODEL", "qwen4-h")
	defer func() { homeDir = repoHome }()

	// ~44k tokens of fat history + one live user question.
	msgs := []Message{{Role: "system", Content: "You are a helpful assistant."}}
	for i := 0; i < 105; i++ {
		msgs = append(msgs,
			Message{Role: "user", Content: fmt.Sprintf("Turn %d: explain the module in detail. ", i) + strings.Repeat("lorem ipsum dolor sit amet consectetur adipiscing sed do eiusmod tempor incididunt. ", 85)},
			Message{Role: "assistant", Content: strings.Repeat("Here is the detailed explanation with facts figures and code paths. ", 78)},
		)
	}
	msgs = append(msgs, Message{Role: "user", Content: "Now apply the offload and then answer: what is my current task status?"})

	tok := contextSize(msgs)
	fmt.Fprintf(os.Stderr, "history size: %d tokens\n", tok)

	cfg := Config{
		BaseURL:          "http://192.168.20.52:11434/v1/chat/completions",
		APIKey:           os.Getenv("OPENAI_API_KEY"),
		Model:            "qwen4-h",
		MaxTokens:        40000, // = ContextLimit, like loadConfig
		ContextLimit:     40000,
		MaxContextTokens: 40000, // backend's real window
		Timeout:          10 * time.Minute,
		StallTimeout:     u.Must(time.ParseDuration("60s")),
		OffloadContext:   true,
	}
	fmt.Fprintf(os.Stderr, "maxctx=%d target=%d summaryBudget=%d\n",
		offloadMaxContextTokens(cfg), offloadTargetTokens(cfg), offloadSummaryBudget(cfg, msgs))

	content, thinking, out, err := askAI(context.Background(), cfg, msgs, false)
	fmt.Fprintf(os.Stderr, "post: err=%v outSize=%d contentLen=%d thinkingLen=%d\n", err, contextSize(out), len(content), len(thinking))
	if err != nil {
		t.Fatalf("askAI failed: %v", err)
	}
	if contextSize(out) >= tok/2 {
		t.Errorf("offload did not shrink enough: %d -> %d", tok, contextSize(out))
	}
	// The live question must survive the rebuild verbatim.
	found := false
	for _, m := range out {
		if m.Role == "user" && strings.Contains(contentStr(m.Content), "task status") {
			found = true
		}
	}
	if !found {
		t.Error("the live user question was lost by the rebuild")
	}
}
