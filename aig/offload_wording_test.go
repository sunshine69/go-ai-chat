package main

import (
	"context"
	"strings"
	"testing"
)

// The rebuilt window's wording must read as STATUS, not as a request. Both
// failure modes here are the "model summarizes again and the tool rejects it"
// report: the summary envelope used to close with the imperative "Continue
// where you left off", and the tool description offered save_context_summary
// with no stop rule — so a rebuilt window that still advertises the tool reads
// as "a summary is wanted", and the model calls it a second time.
func TestRebuiltWindowWordingDoesNotInviteAnotherSummary(t *testing.T) {
	cfg := Config{ContextLimit: 4000, MaxContextTokens: 8000}
	msgs := []Message{
		{Role: "system", Content: "sys"},
		{Role: "user", Content: "q1 " + strings.Repeat("word ", 200)},
		{Role: "assistant", Content: "a1"},
		{Role: "user", Content: "q2 the live question"},
		{Role: "assistant", Content: "a2"},
	}
	ResetOffloadSession()
	got := rebuildOffloadWindow(context.Background(), cfg, msgs, "the summary body: decided X, edited aig/offload.go, open question Y.")

	var env string
	for _, m := range got {
		if strings.Contains(extractText(m), offloadSummaryMarker) {
			env = extractText(m)
		}
	}
	if env == "" {
		t.Fatal("no summary envelope in the rebuilt window")
	}
	if !strings.Contains(env, "the summary body: decided X, edited aig/offload.go, open question Y.") {
		t.Fatalf("summary body missing from envelope: %q", env)
	}
	// Imperative / trigger wording that invites a fresh summarize call.
	for _, bad := range []string{"Continue where you left off", "summarize the conversation", "Call save_context_summary", "Context full"} {
		if strings.Contains(env, bad) {
			t.Fatalf("envelope still contains %q — reads as a summarize request:\n%s", bad, env)
		}
	}
	if !strings.Contains(env, "COMPLETE") {
		t.Fatalf("envelope must state the offload is complete:\n%s", env)
	}

	// The envelope must still survive the re-feed strip (no header stacking).
	if bare := stripSummaryEnvelope(env); bare != "the summary body: decided X, edited aig/offload.go, open question Y." {
		t.Fatalf("stripSummaryEnvelope got %q, want the bare summary body", bare)
	}

	// The tool is advertised on every model call, so its description has to
	// carry the one-shot rule itself.
	desc, _ := offloadToolDef()["function"].(map[string]interface{})["description"].(string)
	if !strings.Contains(desc, "do NOT call this tool again") {
		t.Fatalf("tool description lacks the stop rule: %q", desc)
	}
	if !strings.Contains(desc, offloadSummaryMarker) {
		t.Fatalf("tool description must name the summary marker so a rebuilt window is recognisable: %q", desc)
	}
}
