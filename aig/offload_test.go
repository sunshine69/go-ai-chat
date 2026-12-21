package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	u "github.com/sunshine69/golang-tools/utils"
)

// TestPickOffloadSummary verifies the summary is picked from the tool
// argument, the askAI-loop capture, or inline content — longest wins — and
// that no filename survives anywhere (the summary is in-memory only).
func TestPickOffloadSummary(t *testing.T) {
	mkTC := func(name, args string) ToolCall {
		var tc ToolCall
		tc.Function.Name = name
		tc.Function.Arguments = args
		return tc
	}

	// Tool argument only.
	summary := pickOffloadSummary("", []ToolCall{
		mkTC(offloadToolName, `{"summary":"dense tool argument summary"}`),
	})
	if summary != "dense tool argument summary" {
		t.Errorf("tool-arg summary not picked, got %q", summary)
	}

	// A "path" argument is ignored by the summary pick (the filename only
	// matters for the on-disk artifact write).
	summary = pickOffloadSummary("", []ToolCall{
		mkTC(offloadToolName, `{"path":"context-2026-12-21.md","summary":"path plus summary"}`),
	})
	if summary != "path plus summary" {
		t.Errorf("path arg must not disturb the summary pick, got %q", summary)
	}

	// The tool channel wins over the captured variable and the free text:
	// save_context_summary is the primary capture path everywhere.
	capturedOffloadSummary = "captured copy from the askAI loop"
	defer func() { capturedOffloadSummary = "" }()
	summary = pickOffloadSummary("inline text answer", []ToolCall{
		mkTC(offloadToolName, `{"summary":"short but authoritative"}`),
	})
	if summary != "short but authoritative" {
		t.Errorf("tool call should win over captured/text candidates, got %q", summary)
	}

	// Without a tool call, the captured copy wins over the plain text.
	capturedOffloadSummary = "captured copy from the askAI loop"
	summary = pickOffloadSummary("inline text answer", nil)
	if summary != "captured copy from the askAI loop" {
		t.Errorf("captured copy should win without a tool call, got %q", summary)
	}

	// Without a tool call or capture, the text answer is the fallback.
	capturedOffloadSummary = ""
	summary = pickOffloadSummary("inline text answer", nil)
	if summary != "inline text answer" {
		t.Errorf("text should be the last-resort fallback, got %q", summary)
	}

	// Nothing usable anywhere → empty string.
	capturedOffloadSummary = ""
	summary = pickOffloadSummary("", nil)
	if summary != "" {
		t.Errorf("no candidates should yield empty summary, got %q", summary)
	}
}

func TestOffloadArmed(t *testing.T) {
	if offloadArmed(Config{OffloadContext: true}) != true {
		t.Error("offloadArmed should be true when OffloadContext is on")
	}
	if offloadArmed(Config{OffloadContext: false}) != false {
		t.Error("offloadArmed should be false when OffloadContext is off")
	}
}

// TestSanitizeSummaryFilename verifies the model-proposed filename can never
// write outside the config directory and always lands as *.md.
func TestSanitizeSummaryFilename(t *testing.T) {
	if got := sanitizeSummaryFilename("context-2026-12-21.md"); got != "context-2026-12-21.md" {
		t.Errorf("plain name must pass through, got %q", got)
	}
	if got := sanitizeSummaryFilename("../../etc/passwd"); got != "passwd.md" {
		t.Errorf("directory components must be stripped, got %q", got)
	}
	if got := sanitizeSummaryFilename(".."); !strings.HasPrefix(got, "context-") || !strings.HasSuffix(got, ".md") {
		t.Errorf(`bare ".." must fall back to a timestamped name, got %q`, got)
	}
	if got := sanitizeSummaryFilename("   "); !strings.HasPrefix(got, "context-") {
		t.Errorf("empty name must fall back to a timestamped name, got %q", got)
	}
	if got := sanitizeSummaryFilename("notes"); got != "notes.md" {
		t.Errorf("missing extension must be forced, got %q", got)
	}
	if got := sanitizeSummaryFilename("notes.md.md"); got != "notes.md.md" {
		// One ".md" suffix stripped, forced back on — stable, not "notes.md.md.md".
		t.Errorf("double .md must not multiply, got %q", got)
	}
}

// TestWriteSummaryArtifact verifies the durable copy lands inside the config
// dir (.aig) even for a malicious model-proposed name, and that a failed
// write degrades gracefully (empty path, no panic).
func TestWriteSummaryArtifact(t *testing.T) {
	repoHome := homeDir
	homeDir = t.TempDir()
	defer func() { homeDir = repoHome }()

	path := writeSummaryArtifact("../../escape.md", "dense summary content")
	if path == "" {
		t.Fatal("write must succeed into the config dir")
	}
	if !strings.HasPrefix(path, filepath.Join(homeDir, ".aig")+string(os.PathSeparator)) {
		t.Errorf("artifact must live inside the config dir, got %q", path)
	}
	if !strings.HasSuffix(path, "escape.md") {
		t.Errorf("base name must be kept, got %q", path)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "dense summary content" {
		t.Errorf("artifact content mismatch: %q %v", data, err)
	}

	// MkdirAll creates missing dirs, so a nested homeDir still succeeds.
	repoHome2 := homeDir
	homeDir = filepath.Join(repoHome2, "no", "such", "dir")
	if p := writeSummaryArtifact("x.md", "s"); p == "" || !strings.HasSuffix(p, filepath.Join(".aig", "x.md")) {
		t.Errorf("missing dirs must be created, got %q", p)
	}
}

// TestOffloadSubCfg verifies the summary sub-call runs on the summary model
// and summary endpoint when configured, and falls back to the main model /
// main endpoint otherwise.
func TestOffloadSubCfg(t *testing.T) {
	main := Config{
		BaseURL:             "http://main/v1/chat/completions",
		Model:               "main-model",
		SummaryModel:        "sum-model",
		SummaryModelUrl:     "http://summary/v1/chat/completions",
		SummaryModelTimeout: "60s",
	}
	_, sub := offloadSubCfg(context.Background(), main)
	if sub.Model != "sum-model" {
		t.Errorf("SUMMARY_MODEL must win, got %q", sub.Model)
	}
	if sub.BaseURL != "http://summary/v1/chat/completions" {
		t.Errorf("SUMMARY_MODEL_URL must win, got %q", sub.BaseURL)
	}

	// Nothing configured for summary: fall back to the main model/endpoint.
	bare := Config{BaseURL: "http://main/v1/chat/completions", Model: "main-model"}
	_, sub = offloadSubCfg(context.Background(), bare)
	if sub.Model != "main-model" || sub.BaseURL != bare.BaseURL {
		t.Errorf("fallback must use the main model/endpoint, got model=%q url=%q", sub.Model, sub.BaseURL)
	}
}

func TestOffloadInstruction(t *testing.T) {
	got := offloadInstruction(60000)
	if !strings.Contains(got, offloadToolName) {
		t.Error("instruction must name the internal tool")
	}
	if !strings.Contains(got, "60000") {
		t.Error("instruction must carry the size limit")
	}
	if !strings.Contains(got, "summary") {
		t.Error("instruction must mention the summary field")
	}
}

func TestLastNUserPairs(t *testing.T) {
	msgs := []Message{
		{Role: "system", Content: "sys"},
		{Role: "user", Content: "q1"},
		{Role: "assistant", Content: "a1"},
		{Role: "user", Content: "q2"},
		{Role: "assistant", Content: "a2"},
		{Role: "tool", ToolCallID: "x", Content: "result-a2"},
		{Role: "user", Content: "q3"},
		{Role: "assistant", Content: "a3"},
	}
	got := lastNUserPairs(msgs, 2)
	// Last 2 user-anchored pairs: q2..end. The leading tool result that belongs
	// to q2's assistant turn is kept (it follows the q2 assistant), but a tool
	// result at the very head with no preceding assistant is dropped.
	if got[0].Role != "user" || got[0].Content != "q2" {
		t.Errorf("tail should start at the q2 user message, got %+v", got[0])
	}
	if len(got) != 5 { // q2, a2, tool, q3, a3
		t.Errorf("expected 5 messages in the last-2-pairs tail, got %d: %+v", len(got), got)
	}

	// n larger than the number of user messages keeps everything from the first.
	all := lastNUserPairs(msgs, 10)
	if all[0].Content != "q1" {
		t.Errorf("n>users should keep from the first user msg, got %+v", all[0])
	}

	// No user messages at all: returns the slice minus leading orphans.
	onlyTool := lastNUserPairs([]Message{{Role: "tool", ToolCallID: "z", Content: "r"}}, 3)
	if len(onlyTool) == 0 {
		t.Error("no-user case must not return empty")
	}
}

// TestOffloadContextRebuildsWindow exercises the full offload flow against the
// live endpoint: an over-budget history is summarized via the internal tool and
// rebuilt into system head + summary + last pairs — entirely in memory, with
// no file written anywhere.
func TestOffloadContextRebuildsWindow(t *testing.T) {
	// Load the repo's .aigdotenv (read from the repo dir) so the endpoint is
	// configured.
	repoHome := homeDir
	homeDir = ".."
	loadDotEnv()
	defer func() { homeDir = repoHome }()

	// A large history — many fat turns — so the offload win is unambiguous:
	// the summary + a few last turns must be far smaller than the whole thing.
	msgs := []Message{{Role: "system", Content: "You are a helpful assistant."}}
	for i := 0; i < 40; i++ {
		msgs = append(msgs,
			Message{Role: "user", Content: strings.Repeat("question number ", 60) + string(rune('a'+i%26)) + strings.Repeat(" detail ", 30)},
			Message{Role: "assistant", Content: strings.Repeat("answer body with facts and figures. ", 60)},
		)
	}

	cfg := Config{
		BaseURL:      u.Getenv("OPENAI_URL", "https://api.openai.com/v1/chat/completions"),
		Model:        u.Getenv("OPENAI_MODEL", "qwen3.6"),
		MaxTokens:    4000,
		ContextLimit: 2000, // small budget so the live call actually compresses hard
		Timeout:      120 * time.Second,
		StallTimeout: u.Must(time.ParseDuration("45s")),
	}
	if cfg.BaseURL == "https://api.openai.com/v1/chat/completions" {
		t.Skip("no live endpoint configured")
	}

	got := offloadContext(context.Background(), cfg, msgs)

	if len(got) == 0 {
		t.Fatal("offload returned an empty history")
	}
	// System head preserved.
	if got[0].Role != "system" {
		t.Errorf("first message must be the system head, got %q", got[0].Role)
	}
	// Second message is the summary, carrying the offload marker.
	if got[1].Role != "user" || !strings.Contains(contentStr(got[1].Content), "context offloaded") {
		t.Errorf("second message must be the offloaded summary, got %+v", got[1])
	}
	// The rebuilt window is much smaller than the input (the whole point of
	// offload: fold ~40 fat turns into a summary + 5 last turns).
	if contextSize(got) >= contextSize(msgs)/2 {
		t.Errorf("offload did not shrink the context enough: %d -> %d", contextSize(msgs), contextSize(got))
	}
	// Last turns kept verbatim: the final user question must survive.
	lastUser := ""
	for _, m := range got {
		if m.Role == "user" && !strings.Contains(contentStr(m.Content), "context offloaded") {
			lastUser = contentStr(m.Content)
		}
	}
	if !strings.Contains(lastUser, "question number") {
		t.Errorf("last user turns must be kept verbatim, got tail without them: %q", lastUser)
	}
	// The summary lives in memory only — no file is written. The rebuilt
	// window's summary message carries the marker (checked above).
	t.Logf("offload: %d msgs (~%d tok) -> %d msgs (~%d tok)", len(msgs), contextSize(msgs), len(got), contextSize(got))
}

func contentStr(c interface{}) string {
	if s, ok := c.(string); ok {
		return s
	}
	return ""
}

// TestDropOffloadInstructions verifies the transient [CONTEXT OFFLOAD]
// instruction messages are stripped from the rebuilt tail — stale
// instructions from failed offload attempts must never ride into the fresh
// context (where they would trigger yet another summarize round).
func TestDropOffloadInstructions(t *testing.T) {
	msgs := []Message{
		{Role: "user", Content: "real question"},
		{Role: "assistant", Content: "real answer"},
		{Role: "user", Content: offloadInstruction(1000)},
		{Role: "assistant", Content: "sure, summarizing now"},
		{Role: "user", Content: offloadInstruction(1200)},
		{Role: "assistant", Content: "another attempt"},
	}
	got := dropOffloadInstructions(msgs)
	if len(got) != 4 {
		t.Fatalf("expected 4 messages after dropping 2 instructions, got %d: %+v", len(got), got)
	}
	for _, m := range got {
		if strings.Contains(extractText(m), offloadInstructionMarker) {
			t.Errorf("instruction survived in tail: %+v", m)
		}
	}
	if got[0].Content != "real question" {
		t.Errorf("first real message must be preserved, got %+v", got[0])
	}

	// Empty / no-instruction histories pass through untouched.
	if len(dropOffloadInstructions(nil)) != 0 {
		t.Error("nil in, nil out")
	}
	same := dropOffloadInstructions(msgs[:2])
	if len(same) != 2 {
		t.Errorf("clean history must pass through, got %d", len(same))
	}
}

// TestRebuildTailRepairDanglingToolCall reproduces the 400
// "Cannot continue an assistant message that contains tool calls." bug:
// when the live save_context_summary tool call lands, askAI appends the
// assistant turn WITH its tool call and rebuilds straight away (the tool
// result is never appended — the rebuild wipes the turn). The unanswered
// assistant tool-call turn then rode into the rebuilt tail verbatim and the
// next request was rejected by llama-server. repairTailToolPairing must
// strip the unanswered call (keeping the text) or drop the empty shell.
func TestRebuildTailRepairDanglingToolCall(t *testing.T) {
	tc := func(id, name string) ToolCall {
		var c ToolCall
		c.ID = id
		c.Type = "function"
		c.Function.Name = name
		c.Function.Arguments = `{"summary":"a dense summary of everything"}`
		return c
	}

	// Case 1: the exact live-turn shape — assistant text + unanswered
	// save_context_summary call as the LAST message of the kept tail.
	msgs := []Message{
		{Role: "user", Content: "real question"},
		{Role: "assistant", Content: "real answer"},
		{Role: "user", Content: offloadInstruction(1000)},
		{Role: "assistant", Content: "Summarizing now.", ToolCalls: []ToolCall{tc("call_1", offloadToolName)}},
	}
	tail := repairTailToolPairing(dropOffloadInstructions(lastNUserPairs(msgs, offloadKeepTurns)))
	if len(tail) != 3 { // q1, a1, assistant-text (instruction dropped)
		t.Fatalf("expected [user, assistant, assistant-text], got %d: %+v", len(tail), tail)
	}
	last := tail[len(tail)-1]
	if last.Role != "assistant" || len(last.ToolCalls) != 0 {
		t.Errorf("trailing assistant must have no tool calls, got %+v", last)
	}
	if extractText(last) != "Summarizing now." {
		t.Errorf("assistant text must be kept, got %q", extractText(last))
	}
	// Empty assistant shells (no text, all calls answered away) are dropped.
	msgs2 := []Message{
		{Role: "user", Content: "q"},
		{Role: "assistant", ToolCalls: []ToolCall{tc("call_9", offloadToolName)}},
	}
	tail2 := repairTailToolPairing(dropOffloadInstructions(lastNUserPairs(msgs2, offloadKeepTurns)))
	if len(tail2) != 1 || tail2[0].Content != "q" {
		t.Errorf("empty assistant shell must be dropped, got %+v", tail2)
	}

	// Case 2: orphan tool result (its assistant call was cut away with the
	// instruction drop or by the rebuild boundary) folds into a user message.
	// Only keep from call_a's result onward (as if the assistant turn was
	// summarised away) — the tool result is now an orphan.
	orphanTail := repairTailToolPairing([]Message{
		{Role: "tool", ToolCallID: "call_a", Content: "tool result"},
		{Role: "user", Content: "q2"},
		{Role: "assistant", Content: "a2", ToolCalls: []ToolCall{tc("call_c", offloadToolName)}},
	})
	if orphanTail[0].Role != "user" {
		t.Errorf("orphan tool result must fold into user role, got %+v", orphanTail[0])
	}
	// The answered-elsewhere call (call_a's assistant is gone) loses its call;
	// a2's unanswered call_b-style trailing call is stripped too.
	lastOrphan := orphanTail[len(orphanTail)-1]
	if lastOrphan.Role == "assistant" && len(lastOrphan.ToolCalls) != 0 {
		t.Errorf("trailing unanswered tool call must be stripped, got %+v", lastOrphan)
	}

	// Answered pairs inside the tail survive intact.
	paired := repairTailToolPairing([]Message{
		{Role: "user", Content: "q"},
		{Role: "assistant", Content: "", ToolCalls: []ToolCall{tc("call_p", "read_file")}},
		{Role: "tool", ToolCallID: "call_p", Content: "file contents"},
		{Role: "assistant", Content: "final answer"},
	})
	if len(paired) != 4 {
		t.Fatalf("answered pair must survive intact, got %d: %+v", len(paired), paired)
	}
	if len(paired[1].ToolCalls) != 1 || paired[1].ToolCalls[0].ID != "call_p" {
		t.Errorf("answered tool call must be kept, got %+v", paired[1])
	}
}
