// offload_oneshot.go — the ONE-SHOT rule for context offloading.
//
// Offload asks the model to summarize AT MOST ONCE per conversation turn.
// Everything after that first summary must be done WITHOUT another model
// round-trip: create the context, MEASURE it, and — when it is still over the
// target — cut middle messages, drop oldest pairs or truncate. Asking again is
// the loop: a rebuild leaves a small window, the model sees the summary marker
// (the tool is always advertised) and calls save_context_summary again, or the
// proactive check appends a second [CONTEXT OFFLOAD] instruction — rebuild →
// summarize → rebuild → … forever.
//
// Why this is not a local askAI variable
// --------------------------------------
// The previous implementation counted rebuilds in an askAI local, so the rule
// only covered askAI's own loop. The turn does not end there:
//
//   - main.go re-checks the persisted window the moment askAI returns
//     (shouldTrim → trimContext) — the end-of-turn compression;
//   - trimContext branches to offloadContext whenever offload is armed, so that
//     check spent a SECOND dedicated summarize sub-call on the window askAI had
//     just rebuilt — the same conversation summarized twice, with a second .md
//     artifact, and (when the shrink did not converge) again on every turn.
//
// So the state is a package-level "session" shared by askAI and by the
// compression that runs right after it. It is spent by whatever actually
// produced the summary in the window and cleared for the next turn.
package main

import (
	"context"
	"fmt"
	"os"
	"strings"
)

// offloadSess holds the offload one-shot state for the CURRENT turn.
// askAI, the REPL and the non-interactive driver are single-threaded per
// window (like capturedOffloadSummary), so no locking is needed.
type offloadSession struct {
	// spent is true once a summary has been captured for the current turn's
	// window and the window rebuilt. While it is set NO summarize request may
	// be made (neither the in-place [CONTEXT OFFLOAD] instruction nor the
	// dedicated offloadContext sub-call): the overage is cut
	// deterministically instead.
	spent bool
	// armed records whether offload mode was on when the rebuild happened
	// (diagnostics only).
	armed bool
	// compressTries counts the deterministic in-place compressions performed
	// after the single rebuild. Bounded: shrinkOffloadWindow protects the
	// newest user-anchored pair over the target by design, so a window whose
	// live exchange alone is oversized cannot converge. Past the budget of
	// tries the window is sent as-is and the backend-overflow path reacts.
	compressTries int
}

// offloadSess is the live session state.
var offloadSess = &offloadSession{}

// ResetOffloadSession drops all one-shot state — no summarize has been spent
// for the window now in effect. Called by /new and whenever the context is
// replaced by something that carries no offload summary.
func ResetOffloadSession() {
	offloadSess = &offloadSession{}
}

// hasOffloadSummary reports whether msgs already carries a rebuilt-window
// summary message ([Conversation summary — context offloaded]).
func hasOffloadSummary(msgs []Message) bool {
	_, _, ok := splitExistingOffloadSummary(msgs)
	return ok
}

// beginOffloadTurn opens a fresh turn: the one-shot is unspent, so the
// window MAY ask the model to summarize (once).
func beginOffloadTurn() {
	offloadSess.spent = false
	offloadSess.compressTries = 0
}

// noteOffloadRebuild records that the window has just been rebuilt from a
// freshly captured summary. The summarize request for this turn is spent.
func noteOffloadRebuild(armed bool) {
	offloadSess.spent = true
	offloadSess.armed = armed
	offloadSess.compressTries = 0
}

// syncOffloadSession reconciles the one-shot state with a window that is about
// to become THE context (askAI's return value, the value main.go persists).
//
// A window that still carries the summary we just wrote counts as spent — that
// is what stops the caller's end-of-turn compression from summarizing it a
// second time. A window without a summary (a /new, a resumed context, a rolled
// back turn) is unspent and free to offload.
func syncOffloadSession(window []Message) {
	if !hasOffloadSummary(window) {
		ResetOffloadSession()
		return
	}
	offloadSess.spent = true
}

// offloadAllowedThisTurn reports whether a MODEL summary request (the
// [CONTEXT OFFLOAD] instruction, or the dedicated offloadContext sub-call) may
// run against the current window.
//
// False once the current turn's window has been offloaded: past that point the
// overage is cut deterministically (compressOffloadWindowInPlace) or, as a last
// resort, by the in-band compression. Never a second summarize round-trip —
// that is the infinite loop.
func offloadAllowedThisTurn() bool {
	return !offloadSess.spent
}

// offloadAlreadyOffloaded is the inverse, used by the callers for diagnostics.
func offloadAlreadyOffloaded() bool {
	return offloadSess.spent
}

// offloadCompressBudgetExhausted reports whether the deterministic in-place
// compressions are used up — past that the window is sent as-is and the
// backend-overflow path reacts.
func offloadCompressBudgetExhausted() bool {
	return offloadSess.compressTries >= 2
}

// ---------------------------------------------------------------------------
// The deterministic compress path — the ONLY thing that runs after the single
// offload rebuild. It never calls the model.
// ---------------------------------------------------------------------------

// deterministicSummaryFor returns the best deterministic (no model call)
// summary for a window that has to be compressed without asking the model.
func deterministicSummaryFor(rest []Message) string {
	if s := buildStructuredSummary(rest); strings.TrimSpace(s) != "" {
		return s
	}
	return buildChunkedStructuredSummary(rest)
}

// compressOffloadWindowInPlace cuts an over-budget window down to the offload
// target WITHOUT asking the model to summarize again. It is the single
// implementation of "measure it and cut it", shared by the askAI proactive
// check, the askAI backend-overflow path, the end-of-turn compression and the
// trimContext→offloadContext gate.
//
// Order: keep the existing summary plus the newest turns when they fit;
// otherwise shrink the kept tail oldest-pair-first, truncate the oversized
// messages and only then fall back to the in-band compression (offload disarmed
// in a cloned config, so trimContext cannot come back here).
//
// Returns the shrunk window, or msgs unchanged when there is nothing to
// compress.
func compressOffloadWindowInPlace(ctx context.Context, config Config, msgs []Message, why string) []Message {
	target := offloadTargetTokens(config)
	if contextSize(msgs) <= target {
		// Nothing to cut — but the CALLER only reached us because the window
		// is over its own trigger budget, so this attempt makes no progress
		// either. Spend a try anyway: without it offloadCompressBudgetExhausted
		// never fires and the caller's `continue` re-enters with an identical
		// window — the livelock. (offloadTargetTokens now also clamps target
		// under the trigger budget, so this path should be unreachable; the
		// counter is the belt-and-braces guard.)
		offloadSess.compressTries++
		return msgs
	}
	system, rest := splitSystemHead(msgs)
	offloadSess.compressTries++
	fmt.Fprintf(os.Stderr, "📊 Offload mode: %s — compressing in place to <~%d tokens, NO new summarize request ... ",
		why, target)
	defer fmt.Fprintln(os.Stderr, "done")

	if sum, tail, ok := splitExistingOffloadSummary(rest); ok {
		// The window already carries a summary: fold into it / cut around it.
		return shrinkOffloadWindow(ctx, config, system,
			stripSummaryEnvelope(sum),
			stripLiveOffloadTurn(dropLeadingToolMsgs(tail)),
			target)
	}
	// No summary in the window yet: summarize it deterministically (no model
	// call) and keep the newest turns — the shape the offload rebuild produces,
	// minus the AI summary.
	return shrinkOffloadWindow(ctx, config, system,
		deterministicSummaryFor(rest),
		lastNUserPairs(rest, offloadKeepTurns),
		target)
}
