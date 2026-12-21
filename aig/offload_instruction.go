// offload_instruction.go — the [CONTEXT OFFLOAD] instruction marker contract.
//
// The offload flow appends ONE short user instruction asking the model to
// summarize via save_context_summary. After the flow resolves (tool call
// consumed, or the text answer folded into a rebuild), the instruction is
// either dropped from the rebuilt window or REWRITTEN in place with a
// resolved marker. The resolved marker matters: a rewritten instruction still
// sits in the history (so the tail keeps the turn shape), but the pending
// detector must not treat it as an unanswered control message again — that
// false negative re-appended a second instruction on every subsequent turn
// (the live 2026-12-22 session: instruction → text summary → instruction
// appended again → echo-guard discarded the fresh summary → shrink could not
// converge → loop).
package main

import "strings"

const (
	// offloadInstructionMarker identifies a PENDING [CONTEXT OFFLOAD]
	// instruction: it asks the model to summarize and has not been resolved.
	offloadInstructionMarker = "[CONTEXT OFFLOAD]"
	// offloadResolvedMarker identifies an instruction that WAS answered
	// (summary captured, rebuild done or fold performed) and was left in the
	// window rewritten as a resolved note. Never matched by the pending
	// detector.
	offloadResolvedMarker = "[CONTEXT OFFLOAD — resolved]"
)

// resolvedSuffix is appended to the resolved marker so the rewrite reads as a
// complete note even when the original instruction ended mid-sentence.
const resolvedSuffix = " — instruction answered; summary folded into the context window. Do not respond to this note."

// isPendingOffloadInstruction reports whether m is an unanswered offload
// instruction: it carries the marker and NOT the resolved marker.
func isPendingOffloadInstruction(m Message) bool {
	if m.Role != "user" {
		return false
	}
	t := extractText(m)
	if !containsOffloadMarker(t) {
		return false
	}
	return !containsOffloadResolvedMarker(t)
}

// rewriteOffloadInstructionResolved rewrites the LAST pending offload
// instruction in msgs in place: pending marker → resolved marker. The turn
// shape is preserved (the instruction keeps its place in the history), but
// hasPendingOffloadInstruction no longer sees it. Returns true when a pending
// instruction was found and rewritten.
func rewriteOffloadInstructionResolved(msgs []Message) bool {
	for i := len(msgs) - 1; i >= 0; i-- {
		if !isPendingOffloadInstruction(msgs[i]) {
			continue
		}
		msgs[i].Content = rewriteResolvedText(extractText(msgs[i]))
		return true
	}
	return false
}

// containsOffloadMarker reports whether t contains the pending marker but is
// not a resolved note. Resolved notes are rewritten by the flow; a raw
// pending marker anywhere else in the history is still pending.
func containsOffloadMarker(t string) bool {
	return strings.Contains(t, offloadInstructionMarker)
}

func containsOffloadResolvedMarker(t string) bool {
	return strings.Contains(t, offloadResolvedMarker)
}

// rewriteResolvedText swaps the pending marker for the resolved marker in t.
// The resolved marker CONTAINS the pending marker as a substring, so this is
// idempotent: resolving twice cannot double-rewrite.
func rewriteResolvedText(t string) string {
	if i := strings.Index(t, offloadInstructionMarker); i >= 0 {
		if containsOffloadResolvedMarker(t) {
			return t // already resolved
		}
		return t[:i] + offloadResolvedMarker + resolvedSuffix + t[i+len(offloadInstructionMarker):]
	}
	return t
}

// isOffloadSummaryEcho reports whether a candidate summary is a re-emission of
// the summary already in the window.
//
// The old check was strings.Contains(new, offloadSummaryMarker) — too blunt: a
// GENUINELY fresh summary that merely QUOTES the marker string (describing the
// offload mechanism, as the 2026-12-22 session's summary did) was misjudged as
// an echo and discarded, keeping the stale summary instead. An echo is an echo
// only when it substantially DUPLICATES the old summary: high containment of
// the old summary's text in the new one (the mimic case) or a near-verbatim
// copy. A fresh summary shares only boilerplate with the old one.
func isOffloadSummaryEcho(newSum, existingSummary string) bool {
	newSum = strings.TrimSpace(newSum)
	existingSummary = strings.TrimSpace(existingSummary)
	if newSum == "" || existingSummary == "" {
		return false
	}
	if newSum == existingSummary {
		return true
	}
	// Containment: fraction of the new summary's lines that already appeared
	// in the old one. The mimic case is line-for-line identical; a fresh
	// summary reuses only the header/boilerplate.
	oldLines := splitNonEmptyLines(existingSummary)
	if len(oldLines) == 0 {
		return false
	}
	newLines := splitNonEmptyLines(newSum)
	if len(newLines) == 0 {
		return false
	}
	matched := 0
	for _, nl := range newLines {
		for _, ol := range oldLines {
			if strings.TrimSpace(nl) == strings.TrimSpace(ol) {
				matched++
				break
			}
		}
	}
	floatPct := matched * 100 / len(newLines)
	return floatPct >= 70
}

func splitNonEmptyLines(s string) []string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if strings.TrimSpace(l) != "" {
			out = append(out, l)
		}
	}
	return out
}
