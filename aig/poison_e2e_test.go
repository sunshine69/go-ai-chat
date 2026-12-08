package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// End-to-end proof of the poisoning loop and its repair.
//
// The fake endpoint reproduces llama-server's behaviour: `arguments` arrives
// as a JSON string inside the request body, so the OUTER layer decodes fine,
// but the endpoint then re-parses the INNER document and rejects it if it
// contains a raw control byte. Before the fixes the poison was written into
// the history at capture time, so every later request carried it and the
// conversation was stuck.
func TestE2EPoisonRepairedAtCapture(t *testing.T) {
	rejections := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var payload struct {
			Messages []Message `json:"messages"`
		}
		if err := json.Unmarshal(body, &payload); err != nil {
			t.Errorf("outer layer must always decode: %v", err)
		}
		// The strict inner parse the server does after the chat template.
		for _, m := range payload.Messages {
			for _, tc := range m.ToolCalls {
				if strings.ContainsAny(tc.Function.Arguments, "\n\r\t") {
					rejections++
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusInternalServerError)
					io.WriteString(w, `{"error":{"code":500,"message":"Failed to parse tool call arguments as JSON: invalid string: control character U+000A (LF) must be escaped","type":"server_error"}}`)
					return
				}
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, `data: {"id":"1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"Task completed"},"finish_reason":""}]}`+"\n\n")
		io.WriteString(w, `data: {"id":"1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`+"\n\n")
		io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	cfg := Config{
		BaseURL:          srv.URL,
		Model:            "gyro-s",
		Timeout:          10 * time.Second,
		MaxTokens:        100,
		MaxRepeatPattern: 10,
		StallTimeout:     5 * time.Second,
	}

	// A history that already holds a poisoned tool call (what an old session
	// file looks like), fed through the same reactive path askAI uses.
	poisoned := mkTC2("run_terminal_command", `{"command":"echo one`+"\n"+`two"}`)
	poisoned.ID = "call_1"
	poisoned.Type = "function"
	msgs := []Message{
		{Role: "user", Content: "go"},
		{Role: "assistant", ToolCalls: []ToolCall{poisoned}},
		{Role: "tool", ToolCallID: "call_1", Content: "ok"},
	}

	if _, _, _, err := streamOnce(context.Background(), cfg, msgs, true); err == nil {
		t.Fatal("expected the endpoint to reject the poisoned history")
	}
	if rejections == 0 {
		t.Fatal("endpoint never saw the poison — test is not exercising the bug")
	}

	st := newCharStats()
	clean := sanitizeMessagesForEndpoint(msgs, st)
	if st.total() == 0 {
		t.Fatal("sanitizer changed nothing")
	}
	for _, tc := range clean[1].ToolCalls {
		if !json.Valid([]byte(tc.Function.Arguments)) {
			t.Fatalf("still invalid JSON: %q", tc.Function.Arguments)
		}
	}
	if clean[1].ToolCalls[0].ID != "call_1" {
		t.Fatalf("ID lost during sanitize: %q", clean[1].ToolCalls[0].ID)
	}

	// Retry must now succeed.
	_, _, _, err := streamOnce(context.Background(), cfg, clean, true)
	if err != nil {
		t.Fatalf("retry after sanitize failed: %v", err)
	}
	fmt.Fprintf(io.Discard, "")
}

// The capture path must neutralise the poison before it is ever stored.
func TestE2ECaptureSanitizesBeforeStore(t *testing.T) {
	m := sanitizeCapturedMessage(Message{
		Role:      "assistant",
		Content:   "reading file",
		ToolCalls: []ToolCall{mkTC2("read_file", "{\"path\":\""+strings.Repeat("x", 0)+"a\tb\"}")},
	})
	for _, tc := range m.ToolCalls {
		if !json.Valid([]byte(tc.Function.Arguments)) {
			t.Fatalf("captured tool call is not valid JSON: %q", tc.Function.Arguments)
		}
		if strings.ContainsAny(tc.Function.Arguments, "\n\r\t") {
			t.Fatalf("raw control byte survived capture: %q", tc.Function.Arguments)
		}
	}

	toolMsg := sanitizeCapturedMessage(Message{
		Role:       "tool",
		ToolCallID: "call_1",
		Content:    "line one\r\nline two\x00\x1b[31mred\x1b[0m",
	})
	s, _ := toolMsg.Content.(string)
	if strings.ContainsAny(s, "\r\x00") {
		t.Fatalf("CR/NUL survived capture: %q", s)
	}
	if toolMsg.ToolCallID != "call_1" {
		t.Fatal("ToolCallID must survive")
	}
}
