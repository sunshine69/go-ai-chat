package main

import (
	"context"
	"strings"
	"testing"
)

func TestFoldKeepsTailAndStripsLiveToolTurn(t *testing.T) {
	cfg := Config{ContextLimit: 4000, MaxContextTokens: 4000, MaxTokens: 4000}
	oldSum := strings.Repeat("old summary facts. ", 60) // ~400+ tokens worth
	msgs := []Message{
		{Role: "system", Content: "sys"},
		{Role: "user", Content: "[Conversation summary — context offloaded]\n" + oldSum},
		{Role: "user", Content: "live question one"},
		{Role: "assistant", Content: "answer one"},
		{Role: "user", Content: "live question two"},
		// The live, unanswered offload tool call: must NOT ride the rebuild.
		{Role: "assistant", Content: "", ToolCalls: []ToolCall{{ID: "call_offload_1", Type: "function", Function: struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		}{Name: "save_context_summary", Arguments: `{"summary":"new summary content here","path":"c.md"}`}}}},
	}
	newSum := strings.Repeat("NEW facts about the refactor. ", 40)
	out := rebuildOffloadWindow(context.Background(), cfg, msgs, newSum)

	// No unanswered save_context_summary tool call anywhere.
	for _, m := range out {
		for _, tc := range m.ToolCalls {
			if tc.Function.Name == "save_context_summary" {
				t.Errorf("live offload tool call survived the rebuild")
			}
		}
	}
	var hasNew, hasQ1, hasQ2 bool
	for _, m := range out {
		txt := extractText(m)
		if strings.Contains(txt, "NEW facts about the refactor") {
			hasNew = true
		}
		if strings.Contains(txt, "live question one") {
			hasQ1 = true
		}
		if strings.Contains(txt, "live question two") {
			hasQ2 = true
		}
	}
	if !hasNew {
		t.Errorf("new summary missing from folded window")
	}
	if !hasQ1 || !hasQ2 {
		t.Errorf("live tail lost: q1=%v q2=%v", hasQ1, hasQ2)
	}
}

func TestFoldEchoKeepsExistingSummaryAndTail(t *testing.T) {
	cfg := Config{ContextLimit: 4000, MaxContextTokens: 4000, MaxTokens: 4000}
	oldSum := strings.Repeat("old summary facts. ", 60)
	msgs := []Message{
		{Role: "system", Content: "sys"},
		{Role: "user", Content: "[Conversation summary — context offloaded]\n" + oldSum},
		{Role: "user", Content: "live question"},
		{Role: "assistant", Content: "answer"},
	}
	// The model mimics: calls the tool with the OLD summary verbatim.
	out := rebuildOffloadWindow(context.Background(), cfg, msgs, oldSum)
	var hasOld, hasLive bool
	for _, m := range out {
		txt := extractText(m)
		if strings.Contains(txt, "old summary facts") {
			hasOld = true
		}
		if strings.Contains(txt, "live question") {
			hasLive = true
		}
	}
	if !hasOld {
		t.Errorf("echo fold dropped the existing summary")
	}
	if !hasLive {
		t.Errorf("echo fold dropped the live tail")
	}
}
