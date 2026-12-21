package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// sseResponse builds a minimal SSE body emitting one content delta and DONE.
func sseResponse(content string) string {
	delta := map[string]interface{}{
		"id":     "resp-1",
		"object": "chat.completion.chunk",
		"choices": []map[string]interface{}{
			{"delta": map[string]string{"content": content}, "finish_reason": ""},
		},
	}
	b, _ := json.Marshal(delta)
	return "data: " + string(b) + "\n\ndata: [DONE]\n\n"
}

// TestStreamOnceForcesToolChoiceOnSummarySubCall verifies that a quiet call
// whose only advertised tools are the internal offload tools gets
// tool_choice "required" — the backend then injects the tool grammar and the
// model answers with a save_context_summary call instead of free text.
func TestStreamOnceForcesToolChoiceOnSummarySubCall(t *testing.T) {
	var gotBody map[string]interface{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, sseResponse("ok"))
	}))
	defer srv.Close()

	cfg := Config{BaseURL: srv.URL, Model: "test", MaxTokens: 100, Timeout: 10 * time.Second}
	_, _, _, err := streamOnce(context.Background(), cfg,
		[]Message{{Role: "user", Content: "summarize"}}, true, offloadToolDef())
	if err != nil {
		t.Fatalf("streamOnce: %v", err)
	}
	if gotBody["tool_choice"] != "required" {
		t.Errorf("summary sub-call should force tool_choice=required, got %v", gotBody["tool_choice"])
	}
	tools, _ := gotBody["tools"].([]interface{})
	if len(tools) != 1 {
		t.Errorf("expected exactly the internal tool advertised, got %v", tools)
	}
}

// TestStreamOnceSalvagesTextIntoToolCall verifies the last-resort path: a
// summary sub-call where the backend ignored the tool channel and replied
// with plain text gets its answer wrapped into a synthetic
// save_context_summary tool call, so downstream capture sees one uniform
// primary path.
func TestStreamOnceSalvagesTextIntoToolCall(t *testing.T) {
	answer := "Here is the summary: we refactored pkg/parser and fixed the off-by-one."
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, sseResponse(answer))
	}))
	defer srv.Close()

	cfg := Config{BaseURL: srv.URL, Model: "test", MaxTokens: 100, Timeout: 10 * time.Second}
	content, _, toolCalls, err := streamOnce(context.Background(), cfg,
		[]Message{{Role: "user", Content: "summarize"}}, true, offloadToolDef())
	if err != nil {
		t.Fatalf("streamOnce: %v", err)
	}
	if len(toolCalls) != 1 || toolCalls[0].Function.Name != offloadToolName {
		t.Fatalf("expected one synthetic %s call, got %+v", offloadToolName, toolCalls)
	}
	var args struct{ Summary string }
	if err := json.Unmarshal([]byte(toolCalls[0].Function.Arguments), &args); err != nil {
		t.Fatalf("synthetic args not valid JSON: %v (%q)", err, toolCalls[0].Function.Arguments)
	}
	if !strings.Contains(args.Summary, "off-by-one") {
		t.Errorf("salvaged summary lost the content: %q", args.Summary)
	}
	if content != answer {
		t.Errorf("content should still carry the raw text, got %q", content)
	}
}

// TestTryAISummaryPrefersToolCall drives tryAISummary against a stub backend
// that answers the compression sub-call with the save_context_summary tool —
// the primary capture path.
func TestTryAISummaryPrefersToolCall(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]interface{}
		json.NewDecoder(r.Body).Decode(&body)
		// The prompt must route the model to the tool.
		msgs, _ := body["messages"].([]interface{})
		found := false
		for _, m := range msgs {
			mm, _ := m.(map[string]interface{})
			c, _ := mm["content"].(string)
			if strings.Contains(c, offloadToolName) {
				found = true
			}
		}
		if !found {
			t.Errorf("summary prompt/system message does not mention %s", offloadToolName)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		// finish_reason tool_calls with a JSON tool delta.
		chunk := map[string]interface{}{
			"id": "r1",
			"choices": []map[string]interface{}{
				{
					"delta": map[string]interface{}{
						"tool_calls": []map[string]interface{}{
							{"index": 0, "id": "call-1", "type": "function",
								"function": map[string]string{
									"name":      offloadToolName,
									"arguments": `{"summary":"dense machine-readable summary here","path":"ctx.md"}`,
								}},
						},
					},
					"finish_reason": "tool_calls",
				},
			},
		}
		b, _ := json.Marshal(chunk)
		fmt.Fprint(w, "data: "+string(b)+"\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()

	cfg := Config{BaseURL: srv.URL, Model: "test", MaxTokens: 100,
		SummaryModelTimeout: "10s", Timeout: 10 * time.Second, ContextLimit: 1000}
	got := tryAISummary(context.Background(), cfg, []Message{
		{Role: "user", Content: "did the thing"},
		{Role: "assistant", Content: "done"},
	})
	if !strings.HasPrefix(got, "[Conversation summary — AI compressed]") {
		t.Fatalf("expected AI-compressed prefix, got %q", got)
	}
	if !strings.Contains(got, "dense machine-readable summary here") {
		t.Errorf("tool-call summary not captured: %q", got)
	}
}
