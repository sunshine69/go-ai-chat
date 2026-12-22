package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The three regressions pinned here were found by auditing the offload feature
// against aidocs/context-offload.md.

// 1. The target is N/2, where N = ContextLimit (/ctx set N) is the single
// context knob and also the trigger. MAX_CONTEXT_TOKENS is only the endpoint's
// physical window: it can clamp the target DOWN, never raise it. With
// MAX_CONTEXT_TOKENS=32000 and CONTEXT_LIMIT=8000 the target used to be 16000
// — above the 8000 trigger — so a window could sit at budget ≤ size ≤ target,
// nothing ever got cut, and the already-offloaded arm of askAI looped forever.
func TestOffloadTargetStaysUnderTrimBudget(t *testing.T) {
	for _, tc := range []struct {
		cfg  Config
		want int
	}{
		{Config{ContextLimit: 8000, MaxContextTokens: 32000}, 4000},   // N/2
		{Config{ContextLimit: 40000, MaxContextTokens: 80000}, 20000}, // N/2
		{Config{ContextLimit: 80000}, 40000},                          // N/2 (no maxctx)
		{Config{ContextLimit: 0, MaxContextTokens: 32000}, 16000},     // no N: maxctx/2
		{Config{ContextLimit: 32000, MaxContextTokens: 8000}, 4000},   // clamped to maxctx/2
		{Config{ContextLimit: 600, MaxContextTokens: 8000}, 512},      // floor
	} {
		cfg := tc.cfg
		if got := offloadTargetTokens(cfg); got != tc.want {
			t.Fatalf("target for %+v = %d, want %d", cfg, got, tc.want)
		}
		target := offloadTargetTokens(cfg)
		if target < 512 {
			t.Fatalf("target %d below the 512 floor", target)
		}
		if budget := trimBudget(cfg); budget > 0 && target >= budget {
			t.Fatalf("target %d must stay under the trigger budget %d (livelock)", target, budget)
		}
		if want := offloadMaxContextTokens(cfg) / 2; target > want {
			t.Fatalf("target %d must never exceed maxctx/2 = %d", target, want)
		}
	}
}

// 2. The livelock itself: a window that is over the trigger budget but at or
// under the offload target must not leave the caller spinning. Either the
// window lands under the budget, or the in-place compress attempts get counted
// so the caller can reach its deterministic fallback.
func TestCompressInPlaceAlwaysTerminates(t *testing.T) {
	cfg := Config{ContextLimit: 8000, MaxContextTokens: 32000, MaxTokens: 8000, OffloadContext: true}
	msgs := []Message{{Role: "system", Content: "sys"}}
	msgs = append(msgs, Message{Role: "user", Content: offloadSummaryMarker + "\n" + strings.Repeat("summary facts. ", 700)})
	for i := 0; i < 8; i++ {
		msgs = append(msgs, Message{Role: "user", Content: fmt.Sprintf("q%d %s", i, strings.Repeat("words ", 500))})
		msgs = append(msgs, Message{Role: "assistant", Content: fmt.Sprintf("a%d %s", i, strings.Repeat("reply ", 200))})
	}
	ResetOffloadSession()
	noteOffloadRebuild(true) // the window came from an offload rebuild

	before := contextSize(msgs)
	if before < trimBudget(cfg) {
		t.Fatalf("test setup: window %d tok must be over budget %d", before, trimBudget(cfg))
	}

	// Mirror askAI's already-offloaded arm.
	for i := 0; i < 6; i++ {
		if contextSize(msgs) < trimBudget(cfg) {
			return // the loop terminates: window is back under the budget
		}
		if offloadCompressBudgetExhausted() {
			if offloadSess.compressTries == 0 {
				t.Fatal("compress budget exhausted without a single counted attempt")
			}
			return // fallback reachable
		}
		msgs = compressOffloadWindowInPlace(context.Background(), cfg, msgs, "test")
	}
	t.Fatalf("no progress after 6 iterations: window still %d tok (budget %d, tries %d)",
		contextSize(msgs), trimBudget(cfg), offloadSess.compressTries)
}

// 3. The doc's contract: the rebuilt window keeps the LAST offloadKeepTurns
// user/assistant pairs verbatim. Passing target/2 as the summary reserve made
// the size-aware keep count always negative, so exactly ONE pair survived even
// when five fitted with thousands of tokens to spare.
func TestRebuildKeepsFivePairsWhenTheyFit(t *testing.T) {
	repoHome := homeDir
	homeDir = t.TempDir()
	defer func() { homeDir = repoHome }()

	cfg := Config{ContextLimit: 8000, MaxContextTokens: 8000, MaxTokens: 2000, OffloadContext: true}
	msgs := []Message{{Role: "system", Content: "sys"}}
	for i := 0; i < 12; i++ {
		msgs = append(msgs, Message{Role: "user", Content: fmt.Sprintf("question %d %s", i, strings.Repeat("prompt ", 40))})
		msgs = append(msgs, Message{Role: "assistant", Content: fmt.Sprintf("answer %d %s", i, strings.Repeat("reply ", 40))})
	}
	summary := "Dense summary of the conversation so far: " + strings.Repeat("decision; ", 10)
	out := rebuildOffloadWindow(context.Background(), cfg, msgs, summary)

	if sz := contextSize(out); sz > offloadTargetTokens(cfg) {
		t.Fatalf("rebuilt window %d tok exceeds target %d", sz, offloadTargetTokens(cfg))
	}
	users := countUserMsgs(out)
	if users < offloadKeepTurns+1 { // offloadKeepTurns pairs + the summary message
		t.Fatalf("kept %d user messages; expected at least %d (summary + %d pairs) — target %d, window %d tok",
			users, offloadKeepTurns+1, offloadKeepTurns, offloadTargetTokens(cfg), contextSize(out))
	}
	// extractText trims, so compare against the trimmed summary text.
	if !strings.Contains(extractText(out[1]), strings.TrimSpace(summary)) {
		t.Fatalf("the model summary must sit in the rebuilt window, got %q", extractText(out[1]))
	}
}

// 4. The echo/no-op guard keeps the EXISTING summary. That message already
// carries the marker + budget-note envelope; shrinkOffloadWindow re-adds the
// envelope, so passing the enveloped text stacked it twice.
func TestEchoGuardDoesNotStackSummaryEnvelope(t *testing.T) {
	repoHome := homeDir
	homeDir = t.TempDir()
	defer func() { homeDir = repoHome }()

	cfg := Config{ContextLimit: 4000, MaxContextTokens: 4000, MaxTokens: 1000, OffloadContext: true}
	enveloped := offloadSummaryMarker + "\n" +
		"(The full conversation before this point was compressed to stay within the 2000-token budget. " +
		"A copy is saved on disk at /root/.aig/context-x.md. Continue where you left off; the most recent turns below are verbatim.)\n\n" +
		strings.Repeat("old summary facts. ", 2000) // ~9.5k tok: forces the shrink path
	msgs := []Message{
		{Role: "system", Content: "sys"},
		{Role: "user", Content: enveloped},
		{Role: "user", Content: "keep going"},
		{Role: "assistant", Content: "working on it"},
	}
	if contextSize(msgs) <= offloadTargetTokens(cfg) {
		t.Fatalf("test setup: window %d tok must exceed target %d", contextSize(msgs), offloadTargetTokens(cfg))
	}
	// Echo: the model re-emits the existing summary verbatim.
	out := rebuildOffloadWindow(context.Background(), cfg, msgs, enveloped)
	for i, m := range out {
		if n := strings.Count(extractText(m), offloadSummaryMarker); n > 1 {
			t.Fatalf("message %d carries the summary marker %d times (envelope stacked)", i, n)
		}
	}
	if sz := contextSize(out); sz > offloadTargetTokens(cfg) {
		t.Fatalf("echo guard left the window at %d tok (> target %d)", sz, offloadTargetTokens(cfg))
	}
	// The user's live question must survive.
	if !strings.Contains(extractText(out[len(out)-1]), "working on it") {
		t.Fatal("the live tail must survive the echo guard")
	}
}

// 5. The model-proposed "path" argument must reach the durable artifact (the
// doc's Filename section) instead of always getting the timestamped fallback.
func TestModelProposedSummaryFilenameIsHonored(t *testing.T) {
	repoHome := homeDir
	homeDir = t.TempDir()
	defer func() { homeDir = repoHome }()

	ResetOffloadSession()
	capturedOffloadSummary = ""
	capturedOffloadPath = ""
	defer func() { capturedOffloadSummary = ""; capturedOffloadPath = "" }()

	mk := func(args string) ToolCall {
		return ToolCall{ID: "c1", Type: "function", Function: struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		}{Name: offloadToolName, Arguments: args}}
	}
	// The getter returns the model's raw proposal; writeSummaryArtifact
	// sanitizes it (base name only) so it can never escape the config dir.
	if p := offloadProposedFilename([]ToolCall{mk(`{"path":"../../evil/audit-2026.md","summary":"s"}`)}); p != "../../evil/audit-2026.md" {
		t.Fatalf("proposed name must be read verbatim from the tool args, got %q", p)
	}
	if got := sanitizeSummaryFilename(offloadProposedFilename([]ToolCall{mk(`{"path":"../../evil/audit-2026.md"}`)})); got != "audit-2026.md" {
		t.Fatalf("proposed name must be reduced to a safe base name, got %q", got)
	}
	if p := offloadProposedFilename([]ToolCall{mk(`{"summary":"no path here"}`)}); p != "" {
		t.Fatalf("absent path must yield \"\", got %q", p)
	}

	// End-to-end: the rebuild must write the model's name, not the fallback.
	cfg := Config{ContextLimit: 40000, MaxContextTokens: 80000, MaxTokens: 1000, OffloadContext: true}
	msgs := []Message{{Role: "system", Content: "sys"}, {Role: "user", Content: "q"}, {Role: "assistant", Content: "a"}}
	capturedOffloadPath = "audit-2026.md"
	if out := rebuildOffloadWindow(context.Background(), cfg, msgs, "dense summary text that is definitely long enough"); len(out) <= 1 {
		t.Fatalf("unexpected rebuild result: %+v", out)
	}
	entries, err := os.ReadDir(filepath.Join(homeDir, ".aig"))
	if err != nil {
		t.Fatalf("config dir unreadable: %v", err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if !strings.Contains(strings.Join(names, " "), "audit-2026.md") {
		t.Fatalf("model-proposed artifact name not written, got %v", names)
	}
}
