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

// TestLiveAISummary validates the AI summarisation sub-call against the real
// endpoint configured in .aigdotenv: a brand-new blank session (system +
// single user prompt only — no conversation history, no MCP tools) that
// returns the compressed summary.
func mustClone(cfg Config) Config {
	c, err := u.DeepClone(cfg)
	if err != nil {
		panic(err)
	}
	return c
}

func TestLiveAISummary(t *testing.T) {
	// Replicate the CLI's config load against the repo's .aigdotenv.
	homeDir = ".." // repo root, where .aigdotenv lives
	loadDotEnv()
	// Live tests target the test endpoint, never the user's
	// .aigdotenv endpoint.
	os.Setenv("OPENAI_URL", "http://192.168.20.52:11434/v1/chat/completions")
	os.Setenv("OPENAI_MODEL", "qwen4-h")

	cfg := Config{
		BaseURL:             u.Getenv("OPENAI_URL", "https://api.openai.com/v1/chat/completions"),
		Model:               u.Getenv("OPENAI_MODEL", "qwen3.6"),
		SummaryModel:        os.Getenv("SUMMARY_MODEL"),
		SummaryModelUrl:     os.Getenv("SUMMARY_MODEL_URL"),
		SummaryModelTimeout: u.Getenv("SUMMARY_MODEL_TIMEOUT", "60s"),
		APIKey:              os.Getenv("OPENAI_API_KEY"),
		MaxTokens:           8000,
		StallTimeout:        u.Must(time.ParseDuration("45s")),
	}
	t.Logf("config: baseURL=%q model=%q summaryModel=%q summaryURL=%q timeout=%q",
		cfg.BaseURL, cfg.Model, cfg.SummaryModel, cfg.SummaryModelUrl, cfg.SummaryModelTimeout)
	t.Logf("env SUMMARY_MODEL=%q SUMMARY_MODEL_URL=%q SUMMARY_MODEL_TIMEOUT=%q OPENAI_MODEL=%q",
		os.Getenv("SUMMARY_MODEL"), os.Getenv("SUMMARY_MODEL_URL"), os.Getenv("SUMMARY_MODEL_TIMEOUT"), os.Getenv("OPENAI_MODEL"))
	// The user's .aigdotenv sets SUMMARY_MODEL_TIMEOUT but NOT SUMMARY_MODEL,
	// so tryAISummary silently degrades to the structured fallback. Set it
	// here to exercise the real AI path (falls back to the main model).
	if cfg.SummaryModel == "" {
		cfg.SummaryModel = cfg.Model
	}
	if cfg.MaxTokens <= 0 {
		cfg.MaxTokens = 50000
	}

	middle := make([]Message, 0, 40)
	for i := 0; i < 10; i++ {
		var tc ToolCall
		tc.ID = fmt.Sprintf("call-%d", i)
		tc.Type = "function"
		tc.Function.Name = "read_file"
		tc.Function.Arguments = fmt.Sprintf(`{"path":"/etc/country%d.conf"}`, i)
		middle = append(middle,
			Message{Role: "user", Content: fmt.Sprintf("Question %d: what is the capital of country %d, population %d million?", i, i, 10+i)},
			Message{Role: "assistant", Content: fmt.Sprintf("The capital is City%d. Key fact: the GDP is $%d billion, decided on 2024-%02d-15.", i, 100+i*7, i+1)},
			Message{Role: "assistant", ToolCalls: []ToolCall{tc}},
			Message{Role: "tool", ToolCallID: fmt.Sprintf("call-%d", i), Content: strings.Repeat("config data line ", 40)},
		)
	}

	// Replicate tryAISummary's sub-call exactly, with the timeout applied,
	// so a failure reports the real error.
	timeout, perr := time.ParseDuration(cfg.SummaryModelTimeout)
	if perr != nil {
		t.Logf("timeout parse err: %v", perr)
		timeout = 60 * time.Second
	}
	subCtx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	summaryCfg := mustClone(cfg)
	if cfg.SummaryModel != "" {
		summaryCfg.Model = cfg.SummaryModel
	}
	if cfg.SummaryModelUrl != "" {
		summaryCfg.BaseURL = cfg.SummaryModelUrl
	}
	summaryCfg.ContextLimit = 0
	summaryMsgs := []Message{
		{Role: "system", Content: `[SYSTEM]
You are a context compression utility.`},
		{Role: "user", Content: buildSummaryPrompt(middle)},
	}
	content, _, _, err := streamOnce(subCtx, summaryCfg, summaryMsgs, true)
	t.Logf("direct streamOnce: err=%v contentLen=%d subCtxErr=%v", err, len(content), subCtx.Err())

	got := tryAISummary(context.Background(), cfg, middle)
	t.Logf("summary len=%d", len(got))

	switch {
	case strings.HasPrefix(got, "[Conversation summary — AI compressed]"):
		body := strings.TrimPrefix(got, "[Conversation summary — AI compressed]\n")
		if len(strings.TrimSpace(body)) < 20 {
			t.Fatalf("AI summary body too short: %q", body)
		}
		t.Logf("AI summary body:\n%s", body)
	case strings.HasPrefix(got, "[Conversation summary — auto compressed]"):
		t.Fatalf("fell back to structured summary (AI call failed) — head:\n%s", got[:min(len(got), 600)])
	default:
		t.Fatalf("unexpected summary prefix: %.80q", got)
	}
}
