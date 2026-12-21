package main

import (
	"os"
	"testing"
	"time"

	u "github.com/sunshine69/golang-tools/utils"
)

// TestProbeStreamOnceShape fires one streamOnce with tools advertised against
// the real endpoint and dumps what the backend returns for a tool-calling
// prompt — to see whether finish_reason/tool deltas parse or the stream just
// dies silently (the "seems not sending to ai at all" symptom).
func TestProbeStreamOnceShape(t *testing.T) {
	repoHome := homeDir
	homeDir = ".."
	loadDotEnv()
	defer func() { homeDir = repoHome }()

	cfg := Config{
		BaseURL:      "http://192.168.20.52:11434/v1/chat/completions",
		Model:        "qwen4-h",
		APIKey:       os.Getenv("OPENAI_API_KEY"),
		MaxTokens:    40000,
		ContextLimit: 40000,
		Timeout:      300 * time.Second,
		StallTimeout: u.Must(time.ParseDuration("60s")),
	}
	msgs := []Message{
		{Role: "system", Content: "You are a helpful assistant."},
		{Role: "user", Content: "[CONTEXT OFFLOAD] Context is full. Call the save_context_summary tool exactly once now with a summary of the conversation. Hard cap: ~1000 tokens."},
		{Role: "user", Content: "Earlier we discussed nothing in particular. Now answer the offload instruction."},
	}
	content, thinking, calls, err := streamOnce(t.Context(), cfg, msgs, false, offloadToolDef())
	t.Logf("content=%q", content)
	t.Logf("thinkingLen=%d calls=%+v err=%v", len(thinking), calls, err)
}
