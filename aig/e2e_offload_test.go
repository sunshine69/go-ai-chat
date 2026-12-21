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

// TestE2EOffloadProactiveTurn mimics the live proactive offload turn:
// over-budget history + appended [CONTEXT OFFLOAD] instruction, run through
// askAI with a real endpoint.
func TestE2EOffloadProactiveTurn(t *testing.T) {
	repoHome := homeDir
	homeDir = ".."
	loadDotEnv()
	// Live tests target the test endpoint, never the user's
	// .aigdotenv endpoint.
	os.Setenv("OPENAI_URL", "http://192.168.20.52:11434/v1/chat/completions")
	os.Setenv("OPENAI_MODEL", "qwen4-h")
	defer func() { homeDir = repoHome }()

	msgs := []Message{{Role: "system", Content: "You are a helpful assistant."}}
	for i := 0; i < 20; i++ {
		msgs = append(msgs,
			Message{Role: "user", Content: "Question " + fmt.Sprint(i) + ": " + strings.Repeat("context fat detail. ", 80)},
			Message{Role: "assistant", Content: strings.Repeat("answer with facts. ", 80)},
		)
	}
	// The live user question that must survive the rebuild.
	msgs = append(msgs, Message{Role: "user", Content: "Summarize the deployment config in one line."})

	cfg := Config{
		BaseURL:        u.Getenv("OPENAI_URL", ""),
		APIKey:         os.Getenv("OPENAI_API_KEY"),
		Model:          u.Getenv("OPENAI_MODEL", "qwen3.6"),
		MaxTokens:      4000,
		ContextLimit:   3000, // small budget: offload fires immediately
		Timeout:        180 * time.Second,
		StallTimeout:   u.Must(time.ParseDuration("45s")),
		OffloadContext: true,
	}
	if cfg.BaseURL == "" {
		t.Skip("no endpoint configured")
	}
	fmt.Fprintf(os.Stderr, "pre-askAI size: %d tokens\n", contextSize(msgs))
	content, thinking, out, err := askAI(context.Background(), cfg, msgs, false)
	fmt.Fprintf(os.Stderr, "post: err=%v outSize=%d content=%q thinkingLen=%d\n", err, contextSize(out), content, len(thinking))
	if err != nil {
		t.Fatalf("askAI failed: %v", err)
	}
	sz := contextSize(out)
	if sz >= contextSize(msgs)/2 {
		t.Errorf("offload did not shrink: %d -> %d", contextSize(msgs), sz)
	}
	found := false
	for _, m := range out {
		if m.Role == "user" && strings.Contains(contentStr(m.Content), "context offloaded") {
			found = true
		}
	}
	if !found {
		t.Error("rebuilt window missing the summary message")
	}
}
