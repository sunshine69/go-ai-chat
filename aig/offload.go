package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// ---------------------------------------------------------------------------
// Context offload: "summarize to a file, restart the window" mode.
//
// When OFFLOAD_CONTEXT is on (the /offload command), it REPLACES the in-band
// compression (trimContext's summarize-the-middle path) with the flow the
// design doc prescribes (aidocs/context-offload.md):
//
//	At the budget (ContextLimit, /ctx set):
//	  1. Append ONE short user message to the LIVE history asking the model
//	     to call the internal save_context_summary tool with a dense summary
//	     AND a simple filename like context-YYYY-MM-DD.md. The instruction is
//	     transient: it is dropped from the rebuilt window, never persisted.
//	  2. The model calls save_context_summary(path, summary). The tool call
//	     is intercepted in-process (no MCP server required).
//	  3. aig captures the summary in memory from the tool arguments, the
//	     askAI-loop capture, or the model's inline text — the most substantial
//	     candidate wins, so a truncated tool call cannot lose a good inline
//	     summary.
//	  4. The summary is written to <configdir>/<name>.md as a durable copy.
//	     Best-effort: if the write fails the summary is still kept in the
//	     live context. The model-proposed filename is sanitized so it can
//	     never write outside the config directory.
//	  5. The window is rebuilt: system head + one user message carrying the
//	     summary inline (marker + "a copy is saved on disk" note) + the last
//	     offloadKeepTurns user/assistant pairs verbatim. The rebuilt window
//	     is MEASURED and, when over the target (at most half the /ctx
//	     threshold N = CONTEXT_LIMIT), cut
//	     down (tail shrunk oldest-pair-first, oversized messages truncated,
//	     then an in-band trim of the summary itself). Worst case: just the
//	     summary and a "continue where you left off" message.
//	  6. The live turn continues from the rebuilt window; the normal history
//	     persist writes it to .aig/*.json as usual.
//
// The summarize sub-call runs on the SUMMARY model (SUMMARY_MODEL, falling
// back to the main model) against the SUMMARY endpoint (SUMMARY_MODEL_URL,
// falling back to the main endpoint). The sub-call re-sends the ENTIRE live
// history (system head + instruction + conversation) so the backend can
// prefix-cache-hit everything up to the instruction — no extra prefill for
// the conversation itself.
// ---------------------------------------------------------------------------

const offloadToolName = "save_context_summary"

// offloadMaxCtxFallback is the assumed endpoint context window when nothing
// explicit is configured (MaxContextTokens=0 and ContextLimit=0): the common
// llama-server default of 4096 tokens.
const offloadMaxCtxFallback = 4096

// capturedOffloadSummary holds the summary the model most recently submitted
// via the internal save_context_summary tool, set synchronously inside askAI's
// tool loop (single-threaded) and read immediately after, so no locking is
// needed.
var capturedOffloadSummary string

// capturedOffloadPath holds the filename the model proposed for the durable
// summary artifact via the save_context_summary "path" argument. It is consumed
// by rebuildOffloadWindow's writeSummaryArtifact call (which sanitizes it), so
// the doc's "the model proposes the .md filename" contract actually reaches
// disk instead of always falling back to the timestamped name.
var capturedOffloadPath string

// offloadProposedFilename returns the model-proposed artifact name from the
// save_context_summary tool calls of a sub-call response ("" when absent).
func offloadProposedFilename(toolCalls []ToolCall) string {
	for _, tc := range toolCalls {
		if tc.Function.Name != offloadToolName {
			continue
		}
		var args struct {
			Path string `json:"path"`
		}
		if jsonUnmarshalQuiet([]byte(tc.Function.Arguments), &args) {
			if p := strings.TrimSpace(args.Path); p != "" {
				return p
			}
		}
	}
	return ""
}

// offloadModel picks the model for the summary sub-call: SUMMARY_MODEL wins
// when set; otherwise the MAIN model.
func offloadModel(config Config) string {
	if config.SummaryModel != "" {
		return config.SummaryModel
	}
	return config.Model
}

// offloadSubCfg builds the config for the summary sub-call: the summary model
// (SUMMARY_MODEL → main model) against the summary endpoint (SUMMARY_MODEL_URL
// → main endpoint) with the summary timeout applied.
func offloadSubCfg(ctx context.Context, config Config) (context.Context, Config) {
	subCfg := config
	subCfg.Model = offloadModel(config)
	if config.SummaryModelUrl != "" {
		subCfg.BaseURL = config.SummaryModelUrl
	}
	// The summary is BY DEFINITION much smaller than the conversation it
	// replaces, and it is produced while the WHOLE conversation is still in the
	// prompt. max_tokens == ContextLimit (the single knob) therefore lets the
	// model spend the entire budget on hidden reasoning and return an EMPTY
	// summary with finish_reason=length — the "summary sub-call answered with
	// text" / empty-fallback branch of the live loop. Cap the sub-call at the
	// summary budget (plus room for a complete answer), floored so a tiny
	// ContextLimit still yields a usable summary.
	if budget := offloadSummaryBudget(config, nil); budget > 0 {
		subCfg.MaxTokens = min(max(budget, 512), max(config.MaxTokens, 512))
	}
	timeout, err := time.ParseDuration(config.SummaryModelTimeout)
	if err != nil {
		fmt.Fprintln(os.Stderr, "[WARN] malformed SUMMARY_MODEL_TIMEOUT, defaulting to 60s")
		timeout = 60 * time.Second
	}
	subCtx, cancel := context.WithTimeout(ctx, timeout)
	_ = cancel // sub-call completes synchronously; ctx cancellation still bounds it
	return subCtx, subCfg
}

// offloadMaxContextTokens returns the endpoint's real context window size.
// Explicit MaxContextTokens wins; otherwise the budget (ContextLimit) is the
// only knob we have, so use it; with nothing configured fall back to the
// common llama-server default.
func offloadMaxContextTokens(config Config) int {
	if config.MaxContextTokens > 0 {
		return config.MaxContextTokens
	}
	if config.ContextLimit > 0 {
		return config.ContextLimit
	}
	return offloadMaxCtxFallback
}

// offloadTargetTokens is the size the rebuilt window must land at or under.
//
// It is derived from the ONE context-management knob, N = ContextLimit
// (`/ctx set N`): N is the TRIGGER (compression starts at size >= N, with a
// 2× burst allowance mid tool-loop) and the compression TARGET is at most
// N/2 — the same rule the in-band trim uses (trimTarget). MAX_CONTEXT_TOKENS
// is only the endpoint's physical window: it never raises the target, it can
// only clamp it DOWN when N/2 would not fit inside the endpoint window.
//
// Keeping the target strictly under the trigger is what terminates the loop:
// if the target could sit at or above N (MAX_CONTEXT_TOKENS=32000 with
// CONTEXT_LIMIT=8000 used to give a 16000 target), a window could land
// between the two numbers, nothing would ever be cut, and the
// already-offloaded path would spin forever.
func offloadTargetTokens(config Config) int {
	t := config.ContextLimit / 2
	if t <= 0 {
		// No /ctx threshold configured: fall back to half the endpoint window.
		t = offloadMaxContextTokens(config) / 2
	}
	if max := offloadMaxContextTokens(config) / 2; t > max {
		t = max
	}
	if t < 512 && (config.ContextLimit == 0 || 512 < config.ContextLimit) {
		// Usability floor — but it must never lift the target to or past the
		// trigger N, which would re-open the livelock the clamp above exists to
		// prevent. With a very small N there simply is no room: honour N.
		t = 512
	}
	if t < 1 {
		t = 1
	}
	return t
}

// offloadSummaryBudget computes the token cap the summarize instruction gives
// the model for its summary, sized so the rebuilt window fits the target:
//
//	summary ≤ target − (system head + last kept pairs + header + tail slack)
// It measures the ACTUAL tail that will be kept (system head + the last
// offloadKeepTurns user pairs, capped at half the target so the summary
// always gets a fair share) and converts the remaining allowance to tokens.
// The char/4 estimate is conservative here: summaries are dense prose (≈3.5
// chars/token), so aiming at tokens×4 chars overshoots the cap safely.
func offloadSummaryBudget(config Config, workingMsgs []Message) int {
	// Strip the live save_context_summary turn from the kept tail. The
	// in-place flow deliberately never answers the tool call (the rebuild wipes
	// it), so the assistant tool_call turn — the tail's LAST message — would
	// ride into the rebuilt window unanswered. On the next model call the model
	// sees its own pending save_context_summary call and repeats it verbatim:
	// rebuild → repeat → rebuild, the offload infinite loop. Any stale tool
	// results for it are dropped with it (repairTailToolPairing runs after and
	// keeps the tail pairing-valid).
	target := offloadTargetTokens(config)
	system, rest := splitSystemHead(workingMsgs)
	tail := lastNUserPairs(rest, offloadKeepTurns)
	// The tail may alone exceed the whole target (one giant turn); cap it at
	// half so the summary still has room and rebuildOffloadWindow can cut.
	tailCap := target / 2
	if contextSize(tail) > tailCap {
		tail = tail[len(tail)/2:]
	}
	fixed := contextSize(append(append([]Message{}, system...), tail...))
	// Header + instruction overhead the rebuilt context will also carry.
	fixed += 200
	avail := target - fixed
	if avail < 400 {
		avail = 400
	}
	tokens := avail
	// Leave room for the model's own completion within maxctx: the summary
	// turn must be generatable inside the window alongside the prompt.
	if mt := config.MaxTokens; mt > 0 && tokens+mt > offloadMaxContextTokens(config) {
		if room := offloadMaxContextTokens(config) - mt; room > tokens {
			tokens = room
		}
	}
	// Hard floor: a summary budget must stay positive and useful no matter
	// how the window/MaxTokens/budget knobs relate to each other.
	if tokens < 400 {
		tokens = 400
	}
	return tokens
}

// offloadToolDef is the OpenAI-format tool definition for the internal
// save_context_summary tool. It is advertised to the model on EVERY live turn
// (askAI passes it as extraTools to streamOnce) and on the offload sub-call,
// so the model can always call it — never discovers it is missing and
// improvises with create_new_file.
func offloadToolDef() map[string]interface{} {
	return map[string]interface{}{
		"type": "function",
		"function": map[string]interface{}{
			"name":        offloadToolName,
			// The description has to carry the ONE-SHOT rule: this tool is
			// advertised on every model call, so a window that was already
			// rebuilt still offers it. Without the "do not call again" clause
			// the model reads its own summary in context as "a summary is
			// needed" and calls the tool a second time (the mimic loop).
			"description": "Save the conversation summary for context offloading. Call this ONCE, and only when a [CONTEXT OFFLOAD] message instructs you to compress the context. If the context already contains a '[Conversation summary — context offloaded]' message, the offload is done: do NOT call this tool again and do NOT write another summary — just continue the user's request. Provide the full summary as 'summary' and a simple filename like 'context-YYYY-MM-DD.md' as 'path'.",
			"parameters": map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"summary": map[string]interface{}{
						"type":        "string",
						"description": "The complete compressed summary of the conversation: decisions, key facts, file paths, code, tool calls and outcomes, and open questions. Dense, no pleasantries.",
					},
					"path": map[string]interface{}{
						"type":        "string",
						"description": "A simple filename for the durable copy of the summary, e.g. context-2025-06-06.md. No directories.",
					},
				},
				"required": []string{"summary"},
			},
		},
	}
}

// offloadArmed reports whether offload mode is on (/offload on).
func offloadArmed(config Config) bool {
	return config.OffloadContext
}

// offloadInstruction is the short control message appended to the LIVE
// history that asks the model to summarize and submit via the internal tool.
// It is transient: after the summary lands, rebuildOffloadWindow wipes it
// (and the whole summarized conversation) into the rebuilt window. Kept as
// small as possible — every extra token is cache-neutral but budget-relevant.
func offloadInstruction(sizeLimit int) string {
	// Short and direct: the tool schema already carries the field docs, so
	// the message only carries what the model cannot see — the trigger, the
	// cap, and the stop rule. Repeating "the tool is in your list" invites a
	// tool-list search ("Do I have that tool?") instead of an immediate call.
	return fmt.Sprintf(`[CONTEXT OFFLOAD] Context full. Call %s now, once, with a dense summary of this conversation (decisions, key facts, files, tool outcomes, open questions; cap ~%d tokens). Do nothing else.`, offloadToolName, sizeLimit)
}

// offloadKeepTurns is how many of the newest user/assistant pairs are kept
// verbatim at the head of the rebuilt context (the rest fold into the summary).
// A "pair" is one user message plus everything up to (and including) the next
// user message or end of history — so a full assistant reply with its tool
// calls and results stays together.
// offloadKeepTurnsFn is the size-aware form of offloadKeepTurns: the kept
// tail must fit in half the target (the same share offloadSummaryBudget
// reserves for it), or the rebuilt window overshoots the target no matter
// how good the summary is and the loop re-triggers offload every turn —
// the offload ping-pong seen on a 40k budget with fat turns. Each kept
// pair costs ~estMsg tokens, so the cap is (target/2 − system − summary
// reserve) / estMsg, clamped to [1, offloadKeepTurns]. The caller measures
// the REAL tail after computing this and shrinks pair-by-pair if needed.
func offloadKeepTurnsFn(config Config, system, tailSample []Message, summaryTokens int) int {
	const fallback = 5
	// Strip the live save_context_summary turn from the kept tail. The
	// in-place flow deliberately never answers the tool call (the rebuild wipes
	// it), so the assistant tool_call turn — the tail's LAST message — would
	// ride into the rebuilt window unanswered. On the next model call the model
	// sees its own pending save_context_summary call and repeats it verbatim:
	// rebuild → repeat → rebuild, the offload infinite loop. Any stale tool
	// results for it are dropped with it (repairTailToolPairing runs after and
	// keeps the tail pairing-valid).
	target := offloadTargetTokens(config)
	// Sample the average size of one recent user pair.
	if len(tailSample) == 0 {
		return fallback
	}
	pairTok := contextSize(tailSample) / max(1, countUserMsgs(tailSample))
	pairTok = max(pairTok, 1)
	// The summary is capped at ~offloadSummaryBudget tokens by the instruction,
	// so THAT is the reserve — not a blanket target/2. Passing target/2 here
	// (what the caller used to do) makes avail == -contextSize(system)-200,
	// i.e. always negative, so this always returned 1 pair and the doc's "last
	// N pairs verbatim" was silently unreachable even for a tiny window.
	// summaryTokens is measured in the SAME units as contextSize (the caller
	// passes estMessageTokens of the actual summary message, capped at
	// target/2), so no unit conversion is needed here. Overshoot is safe: the
	// caller measures the real rebuild and shrinkOffloadWindow drops pairs
	// oldest-first if the window still exceeds the target.
	avail := target/2 - contextSize(system) - summaryTokens - 200
	if avail < pairTok {
		return 1
	}
	return min(fallback, max(1, avail/pairTok))
}

func countUserMsgs(msgs []Message) int {
	n := 0
	for _, m := range msgs {
		if m.Role == "user" {
			n++
		}
	}
	return n
}

const offloadKeepTurns = 5

// hasPendingOffloadInstruction reports whether msgs contains an UNANSWERED
// [CONTEXT OFFLOAD] instruction (see offload_instruction.go for the marker
// contract: a resolved instruction is rewritten with the resolved marker and
// is never pending again). Used by the proactive offload check to avoid
// appending a SECOND instruction while the first one is still unresolved —
// the repeated-instruction loop seen when the model answered the first one
// with text (or the turn was interrupted before the tool call landed): the
// old check stopped at the first assistant message, so a completed text answer
// made the instruction look "not pending" and a fresh one was appended on the
// very next turn even though the history still carried the original.
func hasPendingOffloadInstruction(msgs []Message) bool {
	for i := len(msgs) - 1; i >= 0; i-- {
		if !isPendingOffloadInstruction(msgs[i]) {
			continue
		}
		// The LAST pending instruction decides: once the model has answered
		// it (an assistant message follows — text summary or a tool call),
		// the instruction is resolved even though the marker text is still in
		// the history (the rebuild resolves it later). Treating such an
		// instruction as still pending made the proactive check force a
		// rebuild instead of appending a fresh one — and after the rebuild
		// the marker-free window immediately went over budget again, so the
		// check re-appended ANOTHER instruction on every iteration (the
		// re-instruction loop). Only an instruction with NOTHING after it is
		// genuinely pending.
		for j := i + 1; j < len(msgs); j++ {
			if msgs[j].Role == "assistant" {
				return false // answered by the model — resolved
			}
			if msgs[j].Role == "user" && !strings.Contains(extractText(msgs[j]), offloadInstructionMarker) {
				return false // a real user turn followed — the instruction is stale
			}
		}
		return true // the instruction is the last message: nothing answered it yet
	}
	return false
}

// lastOffloadAnswerText extracts the model's answer to a pending offload
// instruction from msgs: the content of the last user-role assistant text is
// not possible here (instructions are answered by the NEXT turn), so this
// scans backwards for the most recent substantial assistant TEXT message that
// sits between the instruction and the end of the history. When nothing
// usable is found, an empty string is returned and rebuildOffloadWindow falls
// back to its deterministic structured summary.
func lastOffloadAnswerText(msgs []Message) string {
	idx := -1
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "user" && strings.Contains(extractText(msgs[i]), offloadInstructionMarker) {
			idx = i
			break
		}
	}
	if idx < 0 {
		return ""
	}
	// After the instruction, only an assistant text reply (no tool calls) can
	// be the summary material. Anything else (tool results, more user turns)
	// is not a summary.
	for i := idx + 1; i < len(msgs); i++ {
		m := msgs[i]
		if m.Role != "assistant" {
			continue
		}
		if len(m.ToolCalls) == 0 && strings.TrimSpace(extractText(m)) != "" {
			if s := strings.TrimSpace(extractText(m)); len(s) >= 40 {
				return s
			}
		}
	}
	return ""
}

// offloadSummaryMarker identifies the rebuilt window's summary message.
const offloadSummaryMarker = "[Conversation summary — context offloaded]"

// tailContainsMsg reports whether m appears in tail (compared by serialized
// content — Messages are plain value structs here).
func tailContainsMsg(tail []Message, m Message) bool {
	b, err := json.Marshal(m)
	if err != nil {
		return false
	}
	for _, t := range tail {
		if tb, err := json.Marshal(t); err == nil && bytes.Equal(b, tb) {
			return true
		}
	}
	return false
}

// splitExistingOffloadSummary finds the rebuilt window's summary message in
// msgs (the newest one wins). ok reports whether one exists; existing is the
// summary message's full content (marker + header + summary text); tail is
// everything after it — the kept verbatim turns.
func splitExistingOffloadSummary(msgs []Message) (existing string, tail []Message, ok bool) {
	idx := -1
	for i, m := range msgs {
		if m.Role == "user" && strings.Contains(extractText(m), offloadSummaryMarker) {
			idx = i
		}
	}
	if idx < 0 {
		return "", nil, false
	}
	return extractText(msgs[idx]), dropLeadingToolMsgs(msgs[idx+1:]), true
}

// stripSummaryEnvelope removes the rebuilt window's summary header
// (marker line + the parenthesised budget note) from a summary content,
// leaving just the raw summary text. Used before feeding an EXISTING window's
// summary into shrinkOffloadWindow / rebuildOffloadWindow — those re-add the
// header themselves, so passing the enveloped text would stack two headers.
func stripSummaryEnvelope(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.Index(s, offloadSummaryMarker); i >= 0 {
		s = s[i+len(offloadSummaryMarker):]
	}
	// Drop the leading parenthesised header note: "(The full conversation …
	// verbatim.)" (or "… verbatim.)" without the trailing period in the
	// shrink-path variant). Find the closing paren and skip past it.
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "(") {
		if end := strings.Index(s, ")"); end >= 0 {
			s = s[end+1:]
		}
	}
	return strings.TrimSpace(s)
}

// offloadToolCallIDs collects the call IDs of every save_context_summary
// tool call present in msgs.
func offloadToolCallIDs(msgs []Message) map[string]bool {
	ids := map[string]bool{}
	for _, m := range msgs {
		if m.Role != "assistant" {
			continue
		}
		for _, tc := range m.ToolCalls {
			if tc.Function.Name == offloadToolName {
				ids[tc.ID] = true
			}
		}
	}
	return ids
}

// stripOffloadToolTurn removes save_context_summary plumbing from a rebuilt
// tail: the assistant tool_call turn(s) themselves, any assistant shells
// that exist only for them, and any tool results answering them. Without
// this, the unanswered call turn (the tail's last message — the in-place
// flow never appends its tool result) rides into the rebuilt window, and
// the next model call repeats the tool call verbatim: rebuild → repeat →
// rebuild, the offload infinite loop. Drops are in place; *tail is mutated.
func stripOffloadToolTurn(tail *[]Message) {
	if len(*tail) == 0 {
		return
	}
	msgs := *tail
	ids := offloadToolCallIDs(msgs)
	out := msgs[:0:0]
	for _, m := range msgs {
		if m.Role == "tool" && ids[m.ToolCallID] {
			continue
		}
		if m.Role == "assistant" {
			var kept []ToolCall
			for _, tc := range m.ToolCalls {
				if !ids[tc.ID] {
					kept = append(kept, tc)
				}
			}
			if len(kept) < len(m.ToolCalls) {
				m.ToolCalls = kept
				if len(kept) == 0 && strings.TrimSpace(extractText(m)) == "" && len(m.Thinking) == 0 {
					continue // empty shell that existed only for the offload call
				}
			}
		}
		out = append(out, m)
	}
	*tail = out
}

// dropOffloadInstructions removes every offload INSTRUCTION message (user
// role, pending OR resolved marker) from msgs. Used on the rebuilt tail so
// stale instructions from earlier failed offload attempts never ride into
// the fresh context — where they would trigger yet another summarize round.
// Resolved instructions are dropped too: their content is already folded
// into the summary, and keeping them costs budget and confuses the model.
func dropOffloadInstructions(msgs []Message) []Message {
	out := msgs[:0:0]
	for _, m := range msgs {
		if m.Role == "user" && strings.Contains(extractText(m), offloadInstructionMarker) {
			continue // covers both "[CONTEXT OFFLOAD]" and "[CONTEXT OFFLOAD — resolved]"
		}
		out = append(out, m)
	}
	return out
}

// lastUserIndex returns the index of the last user-role message in msgs, or
// -1 when there is none. Used by shrinkOffloadWindow to protect the newest
// user-anchored pair while cutting older tail messages.
func lastUserIndex(msgs []Message) int {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "user" {
			return i
		}
	}
	return -1
}

// resolveOffloadInstructions rewrites every PENDING offload instruction in
// msgs to the resolved marker, in place (a fresh slice is returned). Called
// at the top of rebuildOffloadWindow: by the time a rebuild runs, any pending
// instruction has been answered (tool call consumed or text captured), so the
// instruction must never be seen as pending again — otherwise the next turn's
// proactive check appends a second instruction (the live 2026-12-22 loop).
// dropOffloadInstructions then removes them from tails where they add nothing.
func resolveOffloadInstructions(msgs []Message) []Message {
	out := msgs[:0:0]
	for _, m := range msgs {
		if isPendingOffloadInstruction(m) {
			m.Content = rewriteResolvedText(extractText(m))
		}
		out = append(out, m)
	}
	return out
}

// pickOffloadSummary chooses the most substantial summary from every channel
// the model may have used: the save_context_summary tool argument, the copy
// captured in askAI's tool loop, or plain inline text (the model summarized
// without the tool, or the tool call was truncated mid-argument).
func pickOffloadSummary(content string, toolCalls []ToolCall) string {
	// The save_context_summary tool call is the PRIMARY capture channel — the
	// same summary the live in-place offload flow uses, and far more reliable
	// across backends than a plain-text answer. Only when no tool call landed
	// do the captured variable and the free text serve as fallbacks.
	for _, tc := range toolCalls {
		if tc.Function.Name == offloadToolName {
			var args struct {
				Path    string `json:"path"`
				Summary string `json:"summary"`
			}
			if jsonUnmarshalQuiet([]byte(tc.Function.Arguments), &args) {
				if s := strings.TrimSpace(args.Summary); s != "" {
					return s
				}
			}
		}
	}
	if strings.TrimSpace(capturedOffloadSummary) != "" {
		return capturedOffloadSummary
	}
	return strings.TrimSpace(content)
}

// sanitizeSummaryFilename makes the model-proposed filename safe to write:
// it can never escape the config directory.
//   - any directory components are stripped (only the base name is kept);
//   - ".." is collapsed;
//   - a ".md" extension is forced;
//   - an empty/unusable name falls back to "context-<timestamp>.md".
func sanitizeSummaryFilename(name string) string {
	// Keep only the base name — directory components are stripped.
	name = filepath.Base(strings.TrimSpace(name))
	// Collapse ".." components (filepath.Base above removes them, but be
	// explicit for names like ".." or a bare "...").
	for strings.HasPrefix(name, "..") {
		name = strings.TrimPrefix(name, "..")
	}
	name = strings.TrimLeft(name, "/\\.")
	// Strip an existing .md so the forced extension is appended exactly once.
	name = strings.TrimSuffix(name, ".md")
	// Empty/unusable after sanitization: fall back to a timestamped name.
	if name == "" || name == "." || strings.Trim(name, "-_ ") == "" {
		name = fmt.Sprintf("context-%s", time.Now().Format("2006-01-02-150405"))
	}
	return name + ".md"
}

// writeSummaryArtifact writes the summary to <configdir>/<name>.md as the
// durable copy (configdir = ~/.aig). Best-effort: callers keep the summary
// in the live context regardless of the result.
func writeSummaryArtifact(name, summary string) string {
	dir := filepath.Join(homeDir, ".aig")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "⚠️  Context offload: could not create %s (%v) — summary kept in memory only\n", dir, err)
		return ""
	}
	path := filepath.Join(dir, sanitizeSummaryFilename(name))
	if err := os.WriteFile(path, []byte(summary), 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "⚠️  Context offload: could not write %s (%v) — summary kept in memory only\n", path, err)
		return ""
	}
	return path
}

// rebuildOffloadWindow builds the fresh context from a just-captured summary:
// system head + one user message carrying the summary inline + the last
// offloadKeepTurns pairs verbatim, then MEASURES the result and, when it
// still exceeds the target (at most half the /ctx threshold N), cuts it down:
//  1. If the kept TAIL alone is oversized, shrink it oldest-pair-first (the
//     summary is never sacrificed to save a bloated tail) and truncate the
//     oversized tail messages when pair drops cannot converge.
//  2. Otherwise run the existing in-band compression (trimContext) to cut
//     an overlong summary.
//
// Worst case: the rebuilt window is just the summary and a short
// "continue where you left off" message.
func rebuildOffloadWindow(ctx context.Context, config Config, msgs []Message, summary string) []Message {
	system, rest := splitSystemHead(msgs)
	if len(rest) == 0 {
		return msgs
	}
	// The rebuilt window target (at most half the /ctx threshold N). Declared
	// up front: the fold/echo guard paths below shrink against it too.
	target := offloadTargetTokens(config)

	// Resolve any pending [CONTEXT OFFLOAD] instruction BEFORE the summary is
	// consumed. dropOffloadInstructions removes the instruction message from
	// the rebuilt tail; when the tail is kept wholesale (echo/fold paths) or
	// the rebuild drops nothing, rewriting the marker in place keeps the turn
	// shape without leaving a pending control message behind. Without this the
	// pending detector saw the instruction again on the next turn and appended
	// a second one — the live 2026-12-22 re-instruction loop.
	rest = resolveOffloadInstructions(rest)

	// A near-empty summary (truncated tool call, empty stream) is treated as
	// no summary: the deterministic structured fallback always yields
	// something the next turn can use.
	summary = strings.TrimSpace(summary)
	if len(summary) < 40 {
		fmt.Fprintln(os.Stderr, "⚠️  Context offload: model produced no usable summary — using structured fallback")
		summary = buildStructuredSummary(rest)
	}

	// Idempotence guard: a rebuilt window already carries the summary as its
	// "Conversation summary — context offloaded" message. When the model calls
	// save_context_summary again on such a window (it sees the marker text and
	// mimics the tool — the spontaneous-call loop), the incoming summary is
	// the PREVIOUS summary echoed back (possibly trimmed). Rebuilding on it
	// would discard the live tail — the user's real question and every turn
	// worked since the last offload — in favor of staler text: the window
	// collapses (2 msgs / ~187 tok in the repro log) and the turn never makes
	// progress. Keep the existing summary and the tail instead.
	if existingSummary, existingTail, ok := splitExistingOffloadSummary(rest); ok {
		newSum := strings.TrimSpace(summary)
		// An echo is a summary that substantially DUPLICATES the old one —
		// the mimic case where the model re-emitted what it saw in-context.
		// The old Contains(offloadSummaryMarker) check was too blunt: a
		// genuinely fresh summary that merely QUOTED the marker string (or
		// re-used the summary header while describing the offload mechanism)
		// was misjudged as an echo and discarded, keeping the stale summary
		// instead (live 2026-12-22 session). isOffloadSummaryEcho compares
		// content line-by-line instead.
		echo := isOffloadSummaryEcho(newSum, existingSummary)
		// The live tail: everything after the old summary message, with the
		// unanswered live save_context_summary turn (if any) stripped.
		tail := stripLiveOffloadTurn(dropLeadingToolMsgs(existingTail))

		// The incoming summary supersedes the old one when it is substantial
		// AND not just a verbatim re-emission of it. An exact match is the
		// mimic case: the model saw the old summary in-context and called the
		// tool with it unchanged — zero new information.
		supersedes := !echo && len(newSum) > 200 && strings.TrimSpace(existingSummary) != newSum
		if supersedes {
			// Fold in: system + new summary + tail. The new summary replaces
			// the old one — replacing keeps the window small; stacking
			// summaries on every turn was what grew the folded window back
			// toward the budget.
			fmt.Fprintln(os.Stderr, "📊 Offload mode: window already offloaded — folding in the new summary, preserving the tail")
			// The new summary REPLACES the old one outright. (An earlier
			// version of this branch kept BOTH when the old summary was rich;
			// the append that would have done so never existed, so the guard
			// was dead code, and stacking summaries is exactly what grew the
			// folded window back toward the budget.)
			rebuilt := concat(system, []Message{Message{Role: "user", Content: "[Conversation summary — context offloaded]\n" + newSum}})
			rebuilt = concat(rebuilt, tail)
			// The fold path returns the raw rebuild WITHOUT the size checks
			// the fresh-rebuild path runs below. A fold that keeps a bloated
			// tail stays over budget and the very next loop iteration fires
			// the offload instruction again — the offload ping-pong loop.
			// Run the same MEASURE/cut-down sequence here.
			if sz := contextSize(rebuilt); sz > target {
				rebuilt = shrinkOffloadWindow(ctx, config, system, summary, tail, target)
			}
			return rebuilt
		}
		// Echo/no-op: keep the existing summary and the tail verbatim — but
		// drop the live save_context_summary turn from the tail. The in-place
		// flow never answers that call (the rebuild wipes it), so an
		// unanswered assistant tool_call turn left in the tail makes the next
		// model call see its own pending call and repeat it — the mimic loop
		// that re-offloaded a ~700-token window over and over.
		fmt.Fprintln(os.Stderr, "📊 Offload mode: window already offloaded — keeping existing summary, skipping redundant rebuild")
		// existingSummary is the FULL message content (marker + parenthesised
		// budget note + summary text). Keep it verbatim here, but hand the
		// STRIPPED text to shrinkOffloadWindow: that path re-adds the header,
		// so passing the enveloped text stacks the marker/budget note twice
		// (measured: the summary message carried the marker 2 times).
		bareExisting := stripSummaryEnvelope(existingSummary)
		kept := concat(system, []Message{Message{Role: "user", Content: existingSummary}}, tail)
		// Echo/no-op keeps the OLD summary and the tail verbatim — but if the
		// window is still over budget, keeping everything verbatim guarantees
		// the offload instruction fires AGAIN on the next iteration with no
		// size change: the repeated-nudge infinite loop. Cut the window down
		// to the target so progress happens even when the model echoes.
		if sz := contextSize(kept); sz > target {
			fmt.Fprintf(os.Stderr, "✂️  Offload window still ~%d tokens (> target %d) — cutting to target\n", sz, target)
			kept = shrinkOffloadWindow(ctx, config, system, bareExisting, tail, target)
		}
		return kept
	}

	// Durable copy on disk (best-effort; the write result only decorates the
	// in-context note). The model-proposed filename from the tool call is used
	// when present — writeSummaryArtifact sanitizes it so it can never escape
	// the config dir — otherwise the timestamped fallback name is used.
	diskPath := writeSummaryArtifact(capturedOffloadPath, summary)
	diskNote := "No file copy could be written; the summary below is the durable record."
	if diskPath != "" {
		diskNote = fmt.Sprintf("A copy is saved on disk at %s.", diskPath)
	}

	// Rebuild: system head + summary + last N pairs verbatim. Stale
	// [CONTEXT OFFLOAD] instruction messages (from this or earlier failed
	// attempts) are dropped from the kept tail — they are control-plane
	// noise and, piled up, a real chunk of the budget.
	// repairTailToolPairing runs last: dropping the instruction messages can
	// sever an assistant tool_call turn from its tool result (or expose the
	// unanswered live save_context_summary turn), so the pairing repair must
	// see the tail AFTER the instruction drop.
	// Size-aware keep count: the kept tail must fit in half the target or
	// the rebuilt window overshoots and the offload loop ping-pongs. The
	// summary is capped at ~offloadSummaryBudget tokens by the instruction,
	// so reserve half the target for it when sizing the tail.
	// target declared at the top of rebuildOffloadWindow (shared with the guard paths).
	// Reserve for the summary the rebuild is about to insert: its ACTUAL
	// measured size, capped at half the target (the share
	// offloadSummaryBudget/offloadKeepTurnsFn reserve for it). Passing the
	// blanket target/2 here made avail always negative and pinned the kept
	// tail at ONE pair — the "last 5 pairs verbatim" contract was never met,
	// and a short summary left most of the budget unused (measured: 1 pair
	// kept, 3727 tok of the 4000 tok target thrown away).
	summaryReserve := estMessageTokens(Message{Role: "user", Content: summary})
	if summaryReserve > target/2 {
		summaryReserve = target / 2
	}
	keepTurns := offloadKeepTurnsFn(config, system, lastNUserPairs(rest, offloadKeepTurns), summaryReserve)
	// The kept tail MUST include the newest user message — the user's real,
	// live question. keepTurnsFn can clamp to 1 pair, and that pair is the
	// newest USER-anchored turn: when the history ends with assistant turns
	// (mid tool-loop, or the model's text reply to the offload instruction)
	// the newest user-anchored pair can be an older question, silently
	// dropping the live one. Guarantee it explicitly: if the newest user
	// message is not inside the kept tail, extend the tail to start at it.
	tail := repairTailToolPairing(dropOffloadInstructions(lastNUserPairs(rest, keepTurns)))
	lastUser := -1
	for i := len(rest) - 1; i >= 0; i-- {
		if rest[i].Role == "user" {
			lastUser = i
			break
		}
	}
	if lastUser >= 0 && !tailContainsMsg(tail, rest[lastUser]) {
		if extended := dropOffloadInstructions(rest[lastUser:]); len(extended) > 0 {
			tail = repairTailToolPairing(extended)
		}
	}
	// Strip the live save_context_summary turn from the kept tail: the
	// in-place flow deliberately never answers the tool call (the rebuild
	// wipes it), so the assistant tool_call turn — the tail's LAST message —
	// would ride into the rebuilt window unanswered. On the next model call
	// the model sees its own pending save_context_summary call and repeats it
	// verbatim: rebuild → repeat → rebuild, the offload infinite loop. Any
	// stale tool results for it go with it (repairTailToolPairing already ran;
	// dropping here cannot orphan anything because the whole turn is removed).
	stripOffloadToolTurn(&tail)
	summaryMsg := func(s string) Message {
		return Message{
			Role: "user",
			// STATUS, not a command. The old wording opened with "The full
			// conversation before this point was compressed…" and closed with
			// the imperative "Continue where you left off" — a summary-bearing
			// window that also advertises save_context_summary reads that as
			// "a summary is wanted" and calls the tool a second time (the
			// mimic call the guard then rejects). State that the offload is
			// DONE and what to do with it; no imperative that can be
			// misread as a summarize instruction.
			Content: offloadSummaryMarker + "\n" +
				fmt.Sprintf("(Context offload is COMPLETE — this is that summary; no further summarizing or save_context_summary call is needed. "+
					"%s Answer the newest user message below from this summary plus the verbatim recent turns.)\n\n",
					diskNote) + s,
		}
	}
	rebuilt := concat(system, []Message{summaryMsg(summary)}, tail)

	// Non-empty guarantee: never return an empty list.
	if len(rebuilt) <= 1 {
		return msgs
	}

	// MEASURE. The rebuilt window must land at or under half the endpoint
	// context window (the normal target). When it does not, shrink it —
	// shared with the fold/echo guard paths via shrinkOffloadWindow.
	if sz := contextSize(rebuilt); sz > target {
		rebuilt = shrinkOffloadWindow(ctx, config, system, summary, tail, target)
	}

	fmt.Fprintf(os.Stderr, "♻️  Context offloaded: %d msgs (~%d tok) → %d msgs (~%d tok; target <%d)\n",
		len(msgs), contextSize(msgs), len(rebuilt), contextSize(rebuilt), target)
	return rebuilt
}

// shrinkOffloadWindow cuts an over-budget offload window down to the target.
// Steps (shared by the fresh rebuild and the fold/echo guard paths):
//  1. If the kept TAIL alone is oversized, drop whole user-anchored pairs
//     oldest-first — the summary is never sacrificed to save a bloated tail.
//  2. Truncate oversized remaining tail messages (protecting system + summary).
//  3. As a last resort re-trim the whole window with the summary unprotected
//     (offload disarmed in a cloned config so trimContext does not recurse
//     into offloadContext).
//
// truncateOversizedTail cuts the text of the largest messages in tail until
// tail fits budgetTok. Pair-dropping cannot always converge: when ONE message
// inside the newest live pair is enormous (a giant tool result, a pasted file),
// dropping older pairs leaves it as the whole payload and the window stays over
// target. Cutting the text of the biggest messages keeps every message — and
// therefore the tool-call pairing and the user's question — while making the
// window fit. Tool-call arguments are preserved in shape (JSON-aware cut) so a
// strict endpoint parser still accepts the history.
func truncateOversizedTail(tail []Message, budgetTok int) []Message {
	if budgetTok <= 0 || contextSize(tail) <= budgetTok {
		return tail
	}
	out := make([]Message, len(tail))
	copy(out, tail)
	const markerTok = 40 // room for the "…[truncated to fit context limit]" marker
	// A tool result / pasted file that ALONE eats most of the budget is not
	// worth keeping in truncated form — the head-and-tail cut leaves a useless
	// 100KB fragment and still crowds out everything else. Replace it with a
	// short placeholder that names what it was, so the tool pairing stays valid
	// (the assistant's call still has its result) and the model knows the content
	// exists without paying for it.
	dropFloor := budgetTok / 2
	if dropFloor < 2000 {
		dropFloor = 2000
	}
	for i := range out {
		if out[i].Role != "tool" {
			continue
		}
		if estMessageTokens(out[i]) <= dropFloor {
			continue
		}
		name := out[i].Name
		if name == "" {
			name = "tool result"
		}
		out[i].Content = "[large " + name + " result omitted from the offloaded context to fit the token budget]"
		out[i].Thinking = ""
	}
	over := contextSize(out) - budgetTok
	if over <= 0 {
		return out
	}
	// Largest payloads first: one giant tool result usually IS the overage.
	order := make([]int, len(out))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool {
		return estMessageTokens(out[order[a]]) > estMessageTokens(out[order[b]])
	})
	for _, i := range order {
		if over <= 0 {
			break
		}
		m := out[i]
		// Reasoning is the cheapest loss: drop it from every message first.
		over -= len(m.Thinking) / 4
		m.Thinking = ""
		for j := range m.ToolCalls {
			args := m.ToolCalls[j].Function.Arguments
			argsTok := len(args) / 4
			if argsTok <= markerTok {
				continue
			}
			budget := argsTok - markerTok - over
			if budget < markerTok+8 {
				budget = markerTok + 8
			}
			if budget >= argsTok {
				continue
			}
			m.ToolCalls[j].Function.Arguments = truncateJSONArgs(args, budget)
			over -= argsTok - len(m.ToolCalls[j].Function.Arguments)/4
		}
		text, isString := m.Content.(string)
		if !isString {
			out[i] = m
			continue
		}
		contentTok := len(text) / 4
		if contentTok <= markerTok {
			out[i] = m
			continue
		}
		budget := contentTok - markerTok - over
		if budget < markerTok+8 {
			budget = markerTok + 8
		}
		if budget >= contentTok {
			out[i] = m
			continue
		}
		m.Content = cutToFit(text, budget)
		over -= contentTok - (budget + markerTok)
		out[i] = m
	}
	return out
}

func shrinkOffloadWindow(ctx context.Context, config Config, system []Message, summary string, tail []Message, target int) []Message {
	summaryMsg := func(s string) Message {
		return Message{
			Role: "user",
			Content: offloadSummaryMarker + "\n" +
				"(Context offload is COMPLETE — this is that summary; no further summarizing or save_context_summary call is needed. " +
				"Answer the newest user message below from this summary plus the verbatim recent turns.)\n\n" + s,
		}
	}
	rebuilt := concat(system, []Message{summaryMsg(summary)}, tail)
	if sz := contextSize(rebuilt); sz <= target {
		return rebuilt
	}
	tailSize := contextSize(tail)
	// Reserve for the summary text itself: the header above carries no summary
	// (summaryMsg("") measures the bare header), so without this reservation
	// "avail" overestimates what the tail may use and the pair-drop loop
	// converges to a window that is still over budget — the shrink-no-progress
	// case from the live 2026-12-22 session (tail ~39.5k vs target 20k).
	sumTok := estMessageTokens(Message{Role: "user", Content: summary})
	avail := target - contextSize(system) - contextSize([]Message{summaryMsg("")}) - sumTok
	if avail < 200 {
		avail = 200
	}
	if tailSize > target/2 {
		fmt.Fprintf(os.Stderr, "✂️  Kept tail alone is ~%d tokens (> %d) — shrinking it oldest-pair-first\n", tailSize, target/2)
		// The user's LAST question must survive the shrink: dropping pairs
		// until nothing is left would hand the model a summary with no task in
		// it (the "tail without them" case — offload kept 2 messages and the
		// live question was gone). Never drop the newest user message.
		lastUser := lastUserIndex(tail)
		hardFloor := len(tail)
		if lastUser >= 0 {
			hardFloor = lastUser
		}
		for contextSize(tail) > avail && hardFloor < len(tail)-1 {
			pairEnd := len(tail)
			for j := 1; j < len(tail); j++ {
				if tail[j].Role == "user" {
					pairEnd = j
					break
				}
			}
			if pairEnd >= len(tail) || pairEnd >= hardFloor {
				break // only the newest question is left — stop here
			}
			var shrunk []Message
			for j := pairEnd; j < len(tail); j++ {
				shrunk = append(shrunk, tail[j])
			}
			next := dropLeadingToolMsgs(shrunk)
			if len(next) >= len(tail) {
				break // no progress
			}
			tail = next
		}
		// Pair-dropping stopped (the newest question must stay), but the kept
		// tail may STILL be over its share because a single message inside it is
		// enormous — a giant tool result / pasted file that IS the live pair.
		// Cutting the newest message's text is the only way to converge, and it
		// keeps the message (and its tool pairing) instead of losing the turn.
		tail = truncateOversizedTail(tail, avail)
		tail = dropLeadingToolMsgs(tail)
		rebuilt = concat(system, []Message{summaryMsg(summary)}, tail)
	}
	if sz := contextSize(rebuilt); sz > target {
		// Still over — either the tail alone was oversized or the summary
		// itself is huge. Truncate the oversized messages, protecting system +
		// summary. The protection boundary is the FIRST message of the newest
		// user-anchored pair: everything after it (the live exchange) must
		// survive; older tail messages may be cut when pair-dropping could not
		// converge. The old boundary (system+1) protected the WHOLE tail, so a
		// fat newest pair (tool results) made the shrink non-convergent.
		protectedFrom := len(system) + 1
		if idx := lastUserIndex(tail); idx >= 0 {
			protectedFrom = len(system) + 1 + idx
		}
		rebuilt = truncateToTarget(rebuilt, target, protectedFrom)
		// If the protected zone alone was bigger than the budget, the protected
		// truncation could not converge (the fat tool payload sits INSIDE it).
		// Re-cut with the boundary at the summary: the newest question keeps its
		// place in the window, but an oversized payload inside the live pair is
		// truncated rather than the whole window staying over budget — an
		// over-budget window is what re-triggers the offload loop forever.
		if sz := contextSize(rebuilt); sz > target {
			rebuilt = truncateToTarget(rebuilt, target, len(system)+1)
		}
	}
	if sz := contextSize(rebuilt); sz > target {
		// Still over after the protected truncation: the surviving safe zone
		// (the newest question and its pair — including a fat tool payload) is
		// bigger than the whole budget on its own. Pair-dropping and protected
		// truncation cannot reach the target, so cut the safe zone too — an
		// over-budget window is the infinite loop (the backend rejects it and
		// the caller compresses again), which is worse than a trimmed live
		// exchange. The summary and the question's TEXT stay; oversized tool
		// payloads inside the newest pair are truncated.
		fmt.Fprintf(os.Stderr, "✂️  Newest pair alone is ~%d tokens (> target %d) — cutting it too\n", sz, target)
		rebuilt = truncateToTarget(rebuilt, target, len(system)+1)
	}
	if sz := contextSize(rebuilt); sz > target {
		// The summary itself is oversized. Re-trim with offload disarmed in a
		// cloned config so trimContext does not re-dispatch into offloadContext.
		fmt.Fprintf(os.Stderr, "✂️  Offload window still ~%d tokens (> target %d) — compressing further\n", sz, target)
		innerCfg := config
		innerCfg.OffloadContext = false
		rebuilt = trimContext(ctx, innerCfg, rebuilt)
	}
	return rebuilt
}

// offloadContext runs the full offload flow for an over-budget history:
// build the one-shot sub-history (system head + instruction + the whole
// conversation), run it through streamOnce on the summary model/endpoint
// with the internal tool advertised, and rebuild the window from the
// captured summary. It is the entry point used when the offload must happen
// without a live turn to piggyback on (askAI's reactive backend-overflow
// path, tests, batch use, /trimctx auto).
func offloadContext(ctx context.Context, config Config, msgs []Message) []Message {
	system, rest := splitSystemHead(msgs)

	// The conversation to compress is everything after the system head.
	toCompress := rest
	if len(toCompress) == 0 {
		// Nothing but a system prompt — nothing to offload.
		return msgs
	}

	// ONE-SHOT GUARD. This path spends a DEDICATED model call on the summary,
	// so it must never run for a turn that already produced one: that is the
	// "ask the model to summarize again and again" loop — a second summary of
	// the very conversation the model just summarized, plus a second .md
	// artifact. trimContext gates on this too; the check lives here so every
	// caller (batch, tests, future paths) is covered.
	if !offloadAllowedThisTurn() {
		fmt.Fprintln(os.Stderr, "📊 Offload mode: window already offloaded — compressing in place instead of a second summarize call")
		return compressOffloadWindowInPlace(ctx, config, msgs, "window already offloaded")
	}

	// --- 1. Build the one-shot sub-history ---
	// The whole live history is re-sent (system head + instruction +
	// conversation) so the backend prefix-caches everything up to the
	// instruction — the summarize request itself adds almost no prefill.
	subMsgs := make([]Message, 0, len(toCompress)+2)
	subMsgs = append(subMsgs, system...)
	subMsgs = append(subMsgs, Message{Role: "user", Content: offloadInstruction(offloadSummaryBudget(config, msgs))})
	subMsgs = append(subMsgs, toCompress...)

	// --- 2. Advertise the internal tool and run one model turn on the
	// summary model / summary endpoint ---
	// Clear any stale capture from an earlier turn so pickOffloadSummary can
	// only see THIS sub-call's summary (the live askAI loop may have captured
	// one when offload was toggled on mid-session).
	capturedOffloadSummary = ""
	capturedOffloadPath = ""
	subCtx, subCfg := offloadSubCfg(ctx, config)
	content, _, toolCalls, err := streamOnce(subCtx, subCfg, subMsgs, true, offloadToolDef())
	if err != nil {
		// The configured summary endpoint (SUMMARY_MODEL_URL) may be down or
		// out of capacity — retry once on the main endpoint before settling
		// for whatever partial answer exists.
		fmt.Fprintf(os.Stderr, "⚠️  Offload summary call failed (%v) — retrying on the main endpoint\n", err)
		subCfg.BaseURL = config.BaseURL
		content, _, toolCalls, err = streamOnce(subCtx, subCfg, subMsgs, true, offloadToolDef())
	}

	if p := offloadProposedFilename(toolCalls); p != "" {
		capturedOffloadPath = p
	}
	summary := pickOffloadSummary(content, toolCalls)
	_ = err // an errored-but-usable partial summary is still worth keeping;
	// rebuildOffloadWindow falls back to the structured summary when empty.

	// Both attempts errored with nothing usable: the conversation itself is
	// likely bigger than the endpoint context (prompt is too long), so ANY
	// full-history summarize request will keep failing. Go straight to the
	// deterministic chunked structured summary — it needs no model call and
	// its size is bounded, so the rebuild always succeeds.
	if err != nil && strings.TrimSpace(summary) == "" {
		fmt.Fprintln(os.Stderr, "📊 Offload: both summary attempts failed — using chunked structured summary (no model call)")
		summary = buildChunkedStructuredSummary(rest)
	}

	// --- 3. Measured rebuild (writes the .md artifact + enforces the
	// half-budget target) ---
	rebuilt := rebuildOffloadWindow(ctx, config, msgs, summary)
	// The sub-call's capture is consumed by the rebuild: clear it so no later
	// pickOffloadSummary in this turn (or another offloadContext call) can
	// resurrect this stale summary, and so the artifact name cannot leak into
	// the next, unrelated summary file.
	capturedOffloadSummary = ""
	capturedOffloadPath = ""
	// Record the one-shot: this turn has now spent its single summarize.
	noteOffloadRebuild(config.OffloadContext)
	return rebuilt
}

// lastNUserPairs returns the newest n user-anchored turns from msgs, where a
// turn is one user message plus everything up to the next user message. It
// drops any leading orphan tool results so the rebuilt tail is a valid payload
// (a tool result must follow an assistant tool_call).
func lastNUserPairs(msgs []Message, n int) []Message {
	if n <= 0 {
		return nil
	}
	// Find the start index of the newest n user messages.
	userIdx := []int{}
	for i, m := range msgs {
		if m.Role == "user" {
			userIdx = append(userIdx, i)
		}
	}
	if len(userIdx) == 0 {
		// No user message at all — keep the tail verbatim as-is.
		return dropLeadingToolMsgs(msgs)
	}
	start := 0
	if len(userIdx) > n {
		start = userIdx[len(userIdx)-n]
	} else {
		start = userIdx[0]
	}
	return dropLeadingToolMsgs(repairTailToolPairing(msgs[start:]))
}

// repairTailToolPairing restores the assistant/tool pairing inside a message
// slice so a resent request stays valid for strict backends. Two repairs:
//
//   - a tool result whose assistant tool_call is NOT present earlier in the
//     slice gets its role folded to "user" (the information survives, the
//     pairing rule is satisfied);
//   - an assistant turn whose tool calls have no results later in the slice
//     gets those unanswered calls dropped, keeping its text. When nothing
//     but the calls remains, the message is dropped entirely — llama-server
//     rejects a history ENDING in an assistant message with tool calls that
//     have no results ("Cannot continue an assistant message that contains
//     tool calls.", HTTP 400), which is exactly what the offload rebuild
//     produced when the live save_context_summary turn rode into the kept
//     tail with its tool call still unanswered (the rebuild breaks out of
//     the tool loop without appending the result).
//
// Quadratic in message count — fine for histories in the hundreds, and
// correctness of the pairing beats micro-optimising it.
func repairTailToolPairing(msgs []Message) []Message {
	if len(msgs) == 0 {
		return msgs
	}
	out := make([]Message, len(msgs))
	copy(out, msgs)

	// Pass 1: fold orphan tool results into user messages.
	seenCalls := map[string]bool{}
	for i, m := range out {
		if m.Role == "assistant" {
			for _, tc := range m.ToolCalls {
				seenCalls[tc.ID] = true
			}
			continue
		}
		if m.Role == "tool" {
			if !seenCalls[m.ToolCallID] {
				// Orphan result: fold into a user message so the pairing
				// rule holds and the content survives.
				out[i].Role = "user"
				out[i].Name = ""
			}
		}
	}

	// Pass 2: drop assistant tool calls that are never answered.
	answered := map[string]bool{}
	for _, m := range out {
		if m.Role == "tool" {
			answered[m.ToolCallID] = true
		}
	}
	for i, m := range out {
		if m.Role != "assistant" || len(m.ToolCalls) == 0 {
			continue
		}
		var kept []ToolCall
		for _, tc := range m.ToolCalls {
			if answered[tc.ID] {
				kept = append(kept, tc)
			}
		}
		if len(kept) == len(m.ToolCalls) {
			continue // all answered — untouched
		}
		m.ToolCalls = kept
		out[i] = m
	}

	// Pass 3: drop assistant shells that ended up with no text and no tool
	// calls (nothing left but a dangling unanswered call) — and, as the very
	// last message, any assistant-with-calls that would end the slice
	// unanswerable (llama-server 400s on those).
	keptMsgs := out[:0:0]
	for i, m := range out {
		if m.Role == "assistant" {
			empty := strings.TrimSpace(extractText(m)) == "" && len(m.ToolCalls) == 0
			trailing := len(m.ToolCalls) > 0 && i == len(out)-1
			if empty || trailing {
				if extractText(m) != "" {
					m.ToolCalls = nil
					keptMsgs = append(keptMsgs, m)
				}
				continue
			}
		}
		keptMsgs = append(keptMsgs, m)
	}
	return keptMsgs
}

// jsonUnmarshalQuiet unmarshals into v, returning false instead of erroring
// on malformed input.
func jsonUnmarshalQuiet(b []byte, v interface{}) bool {
	return json.Unmarshal(b, v) == nil
}

// stripLiveOffloadTurn removes the live save_context_summary assistant turn
// and its stale tool results from a message slice. The in-place offload flow
// never answers that call (the rebuild wipes it), so leaving it in a window
// makes the next model call see its own pending call and repeat it.
func stripLiveOffloadTurn(msgs []Message) []Message {
	if len(msgs) == 0 {
		return msgs
	}
	tail := msgs
	stripOffloadToolTurn(&tail)
	return tail
}
