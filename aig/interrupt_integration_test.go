package main

// Integration test for the reported bug: Ctrl-C during streaming must keep the
// user's question and the partial answer/reasoning in the history, and it must
// reach disk so a quit + resume still sees it.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// slowSSEServer streams reasoning + content chunks and then hangs, so the
// caller has to interrupt it mid-generation.
func slowSSEServer(t *testing.T) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher, _ := w.(http.Flusher)
		w.Header().Set("Content-Type", "text/event-stream")
		send := func(field, text string) {
			delta := map[string]any{field: text}
			b, _ := json.Marshal(map[string]any{
				"id":      "chatcmpl-mock",
				"object":  "chat.completion.chunk",
				"created": time.Now().Unix(),
				"choices": []map[string]any{{"index": 0, "delta": delta}},
			})
			fmt.Fprintf(w, "data: %s\n\n", b)
			flusher.Flush()
		}
		send("reasoning_content", "Let me think about the deadlock question. ")
		time.Sleep(120 * time.Millisecond)
		send("reasoning_content", "I would use dlv and goroutine dumps. ")
		time.Sleep(120 * time.Millisecond)
		send("content", "Here is a partial answer that keeps going. ")
		time.Sleep(120 * time.Millisecond)
		send("content", "and more text still arriving. ")
		select {
		case <-r.Context().Done():
		case <-time.After(30 * time.Second):
		}
	}))
}

func TestAskAIInterruptKeepsPartialTurn(t *testing.T) {
	srv := slowSSEServer(t)
	defer srv.Close()

	cfg := Config{
		BaseURL:           srv.URL,
		Model:             "mock",
		Timeout:           30 * time.Second,
		StallTimeout:      20 * time.Second,
		MaxTokens:         1000,
		MaxRepeatPattern:  10,
		AutoNudgeDisabled: true,
	}

	hist := []Message{
		{Role: "system", Content: "sys prompt"},
		{Role: "user", Content: "What is the best way to debug a Go deadlock?"},
	}

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(350 * time.Millisecond)
		cancel()
	}()

	content, thinking, l_history, err := askAI(ctx, cfg, hist, false)
	if err == nil {
		t.Fatal("expected the interrupted stream to return an error")
	}
	if ctx.Err() == nil {
		t.Error("expected the interrupt to come from our own cancellation")
	}

	// The partial output must survive the cancellation, not be discarded.
	if content == "" {
		t.Errorf("partial content lost on interrupt (got %q)", content)
	}
	if thinking == "" {
		t.Errorf("partial reasoning lost on interrupt (got %q)", thinking)
	}

	// askAI returns the working history still ending with the user message.
	if len(l_history) != len(hist) {
		t.Fatalf("askAI working history len = %d, want %d (still ends with the user msg)", len(l_history), len(hist))
	}
	// What doTurn used to do on error: slice the last message off, which is the
	// user's question. That is the reported bug — the question vanishes and with
	// it everything the model had already thought and said.
	dropped := l_history[:len(l_history)-1]
	if len(dropped) != len(hist)-1 {
		t.Fatalf("pre-fix rollback length = %d, want %d", len(dropped), len(hist)-1)
	}
	for _, m := range dropped {
		if txt, _ := m.Content.(string); strings.Contains(txt, "deadlock") {
			t.Fatal("the user question survived the pre-fix rollback — bug not reproduced")
		}
	}

	// What doTurn does now.
	tmp := t.TempDir()
	prevHome, prevPath := homeDir, currentContextPath
	homeDir, currentContextPath = tmp, filepath.Join(tmp, ".aig", "ctx.json")
	globalPrev := history
	defer func() { homeDir, currentContextPath, history = prevHome, prevPath, globalPrev }()

	committed := append([]Message{}, hist...)
	commitInterruptedTurn(&committed, l_history, content, thinking, true)

	if len(committed) != len(hist)+1 {
		t.Fatalf("committed history len = %d, want %d", len(committed), len(hist)+1)
	}
	if committed[1].Role != "user" || committed[1].Content != "What is the best way to debug a Go deadlock?" {
		t.Errorf("question lost: %+v", committed[1])
	}
	last := committed[len(committed)-1]
	s, _ := last.Content.(string)
	if !strings.Contains(s, "partial answer") {
		t.Errorf("partial answer lost: %q", s)
	}
	if last.Thinking == "" {
		t.Error("reasoning lost from the saved message")
	}

	// Must be on disk — that is what makes quit + resume work.
	data, err := os.ReadFile(currentContextPath)
	if err != nil {
		t.Fatalf("interrupted turn was not saved: %v", err)
	}
	var saved History
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatalf("saved context is not valid json: %v", err)
	}
	foundUser, foundPartial := false, false
	for _, m := range saved.History {
		txt, _ := m.Content.(string)
		if m.Role == "user" && strings.Contains(txt, "deadlock") {
			foundUser = true
		}
		if m.Role == "assistant" && strings.Contains(txt, "partial answer") {
			foundPartial = true
		}
	}
	if !foundUser {
		t.Error("saved context does not contain the user question")
	}
	if !foundPartial {
		t.Error("saved context does not contain the partial answer")
	}

	// Resume path: reload and the interrupted turn is still there.
	config = &Config{Model: "mock"}
	var resumed []Message
	if err := loadHistory(currentContextPath, &resumed); err != nil {
		t.Fatalf("resume failed: %v", err)
	}
	// loadHistory drops saved system messages and re-injects the current model's
	// system prompt, so the count stays the same: system + question + partial.
	if len(resumed) != len(committed) {
		t.Fatalf("resumed len = %d, want %d", len(resumed), len(committed))
	}
	if resumed[0].Role != "system" {
		t.Errorf("resumed context does not start with a system message: %+v", resumed[0])
	}
	q, _ := resumed[1].Content.(string)
	if resumed[1].Role != "user" || !strings.Contains(q, "deadlock") {
		t.Errorf("resumed context lost the question: %+v", resumed[1])
	}
	end := resumed[len(resumed)-1]
	etext, _ := end.Content.(string)
	if end.Role != "assistant" || !strings.Contains(etext, "partial answer") {
		t.Errorf("resumed context lost the interrupted turn: %+v", end)
	}
	if end.Thinking == "" {
		t.Error("resumed context lost the reasoning text")
	}
}
