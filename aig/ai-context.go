package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	u "github.com/sunshine69/golang-tools/utils"
)

// printContextSummary prints a compact table of the current message slice so
// you can eyeball which entries are worth dropping to reclaim token budget.
//
//	idx  role       tokens  preview
//	  0  system        142  You are a helpful assistant that…
//	  1  user           18  Can you help me refactor the…
func printContextSummary(msgs []Message) {
	total := 0
	fmt.Fprintf(os.Stderr, "\n%-4s  %-10s  %-7s  %s\n", "idx", "role", "tokens", "preview")
	fmt.Fprintln(os.Stderr, strings.Repeat("─", 72))

	for i, m := range msgs {
		// Reuse the existing per-message token logic from contextSize.
		tokens := contextSize([]Message{m})

		// Build a one-line preview: tool call names take priority over text.
		preview := extractText(m)
		if len(m.ToolCalls) > 0 {
			names := make([]string, len(m.ToolCalls))
			for j, tc := range m.ToolCalls {
				names[j] = tc.Function.Name + "()"
			}
			preview = "[tools: " + strings.Join(names, ", ") + "] " + preview
		}
		if len(preview) > 45 {
			preview = preview[:42] + "…"
		}

		fmt.Fprintf(os.Stderr, "%-4d  %-10s  %-7d  %s\n", i, m.Role, tokens, preview)
		total += tokens
	}

	fmt.Fprintln(os.Stderr, strings.Repeat("─", 72))
	fmt.Fprintf(os.Stderr, "%-4s  %-10s  %-7d\n\n", "tot", "", total)
}

// contextSize estimates the token cost of the payload exactly as it will be
// sent to the API. The old estimate counted only Content and tool arguments,
// so assistant reasoning (Message.Thinking — serialized and replayed on every
// turn, and usually the largest part of the history) and tool call names were
// invisible: on a reasoning model the real request blew past CONTEXT_LIMIT
// while the estimate stayed under it, so the auto-compression never fired.
func contextSize(msgs []Message) int {
	total := 0
	for _, m := range msgs {
		switch v := m.Content.(type) {
		case string:
			total += len(v) / 4
		case []ContentPart:
			for _, p := range v {
				total += len(p.Text) / 4
			}
		default:
			// Multimodal / structured content: estimate from its JSON form.
			if b, err := json.Marshal(v); err == nil {
				total += len(b) / 4
			}
		}
		total += len(m.Thinking) / 4
		for _, tc := range m.ToolCalls {
			total += len(tc.Function.Name) / 4
			total += len(tc.Function.Arguments) / 4
		}
		total += 4
	}
	return total
}

// estimateTokens gives a fast token count estimate (chars/4 is the standard rule of thumb).
func estimateTokens(msgs []Message) int {
	return contextSize(msgs)
}

const (
	// keepHead: first N non-system messages preserved verbatim — the original
	// user request, so the task itself is never summarised away.
	keepHead = 1
	// keepTail: base size of the preserved tail in messages — the newest
	// keepTail messages. The tail must contain the user's questions, not just
	// an AI tool-call strip: when the newest keepTail messages hold no user
	// message, the boundary moves toward the start (compressing less) until
	// the tail holds keepTailMinUsers user questions instead.
	keepTail = 5
	// keepTailMinUsers: how many user questions the tail must hold once the
	// base tail turned out to be question-free tool chatter.
	keepTailMinUsers = 3
	// safePairs: the newest N user/assistant pairs are NEVER compressed,
	// dropped or truncated by any path in trimContext. The compression
	// boundary is max(computeTailStart, safePairStart) and every drop loop
	// and truncateToTarget call honours it.
	safePairs = 5
)

// computeTailStart returns the index into rest (the non-system messages) where
// the preserved tail begins.
//
// Rules, in order:
//  1. Base tail = the newest keepTail messages.
//  2. If that base tail holds no user message — it is pure tool-call /
//     assistant output — walk the boundary back toward the start until the
//     tail holds keepTailMinUsers user questions. The walked-over messages
//     join the compressed middle instead of being preserved.
//  3. The tail must begin on a user message when one can be found, so the
//     preserved tail shows the question that was asked, never an orphan tool
//     result or a mid-turn tool strip.
//
// When the history holds no user question at all (pure tool session), fall
// back to the fixed-size tail so the middle still compresses.
func computeTailStart(rest []Message) int {
	minStart := keepHead
	if len(rest) <= minStart+keepTail {
		return minStart
	}
	countUsers := func(s int) int {
		c := 0
		for i := s; i < len(rest); i++ {
			if rest[i].Role == "user" {
				c++
			}
		}
		return c
	}
	if countUsers(minStart) == 0 {
		// No user questions anywhere: keep a fixed-size tail and let the
		// middle compress normally.
		return len(rest) - keepTail
	}
	start := len(rest) - keepTail
	if countUsers(start) == 0 {
		// Newest messages are question-free tool chatter: move the boundary
		// toward the start until the tail holds keepTailMinUsers questions.
		for start > minStart && countUsers(start) < keepTailMinUsers {
			start--
		}
	}
	// Turn alignment: back up to the most recent user message at or before
	// start so the tail begins with the question, not a tool result.
	for start > minStart && rest[start].Role != "user" {
		start--
	}
	return start
}

// trimOption tunes a single trimContext call. The zero value is the normal,
// budget-driven, AI-assisted compression; options are how the forced,
// backend-overflow recovery path opts out of that.
type trimOption func(*trimContextFlags)

// trimContextFlags holds the resolved options for one trimContext call.
type trimContextFlags struct {
	// force, when set, means the caller has ALREADY been rejected by the
	// backend as over its context window. The trim then:
	//   - runs DETERMINISTICALLY only — no AI summarize sub-call, because the
	//     endpoint that just rejected the request would reject that too (it
	//     re-sends the same oversized prompt);
	//   - ignores the offload branch entirely (offload's summarize sub-call is
	//     a model round-trip against the same full endpoint — the exact
	//     chicken-and-egg that loops);
	//   - aims for at most half the endpoint's PHYSICAL window
	//     (MAX_CONTEXT_TOKENS/2), the largest target the endpoint can actually
	//     accept, rather than the /ctx budget (which our local estimate
	//     under-counts against the server — it does not include MCP tool
	//     schemas and per-request overhead).
	force bool
}

func newTrimContextFlags(opts ...trimOption) trimContextFlags {
	var f trimContextFlags
	for _, o := range opts {
		if o != nil {
			o(&f)
		}
	}
	return f
}

// forceBackendOverflowTrim returns a trimOption that forces a deterministic,
// no-AI in-band trim aimed at half the endpoint's physical window. It is the
// option the backend-overflow recovery path passes to trimContext so a full
// context is shrunk like the normal auto-trim (off off) instead of being handed
// to the offload/summarize routine the endpoint can no longer serve.
func forceBackendOverflowTrim() trimOption {
	return func(f *trimContextFlags) { f.force = true }
}

// forceTrimContext is the deterministic backend-overflow recovery path: the
// endpoint has REJECTED the request as over its context, so the window must be
// shrunk WITHOUT any model round-trip (the endpoint is full — an AI summarize
// sub-call would just be rejected too) and down to at most half the endpoint's
// physical window. It reuses the SAME drop/truncate machinery as the normal
// in-band compression, with the safe zone relaxed: when the backend says the
// context is over, keeping the newest safePairs verbatim can keep the payload
// over the limit, so if dropping the safe zone still cannot converge, the
// truncation floor is allowed to cut into it — an over-budget window that the
// backend rejects forever is worse than a trimmed live exchange.
//
// It NEVER calls the model and NEVER dispatches to the offload routine.
func forceTrimContext(ctx context.Context, cfg Config, msgs []Message) []Message {
	// Target: at most half the endpoint's PHYSICAL window (the user's rule).
	// MAX_CONTEXT_TOKENS is the number the backend actually rejects against
	// (n_ctx); our local contextSize under-counts it (no MCP tool schemas, no
	// per-message wire overhead), so the /ctx budget is NOT a safe target here.
	// When a /ctx budget IS configured we clamp the target DOWN to ContextLimit/2
	// as well, so the forced trim never lands above the proactive trigger — that
	// would just re-enter the offload/summarize path on the next loop iteration.
	// "At most maxctx/2" is the ceiling; the budget/2 keeps it under the trigger.
	target := 0
	if cfg.MaxContextTokens > 0 {
		target = cfg.MaxContextTokens / 2
	}
	if b := trimBudget(cfg); b > 0 {
		half := b / 2
		if target <= 0 || half < target {
			target = half
		}
	}
	if target <= 0 {
		// Neither knob configured: aim at ~60% of the current size so we still
		// make progress toward whatever the backend considers full.
		target = contextSize(msgs) * 3 / 5
	}
	if contextSize(msgs) <= target {
		// Our estimate already sits under the forced target — but the backend
		// disagrees (it counts what we do not). Shrink toward the target anyway
		// using the deterministic floor so we hand the backend a smaller prompt
		// rather than the exact bytes it just rejected.
		target = contextSize(msgs) * 3 / 5
		if target < 1 {
			target = 1
		}
	}

	system, rest := splitSystemHead(msgs)
	fmt.Fprintf(os.Stderr, "✂️  Backend reported context overflow (~%d tokens) — forced deterministic trim to <~%d tokens (no AI summarize) ... ",
		contextSize(msgs), target)

	if len(rest) == 0 {
		// Nothing but a system head — nothing we can cut without emptying the
		// request (the API rejects that). Return as-is; the caller reacts.
		fmt.Fprintln(os.Stderr, "only a system head — nothing to trim")
		return msgs
	}

	// Lift pins out so they survive the drop loop untouched (same as the normal
	// path), then measure the rest.
	restWork, pins, pinIdx := extractPinnedUnits(rest)
	restOrigin := make([]int, len(restWork))
	{
		ri := 0
		for i := range rest {
			if !rest[i].Pinned {
				restOrigin[ri] = i
				ri++
			}
		}
	}
	rest = restWork

	// Keep the head anchor (the first rest message, normally the original
	// request) verbatim, then a small newest tail anchored on a user question.
	head := rest[:min(keepHead, len(rest))]
	tailStart := computeTailStart(rest)
	if tailStart < len(head) {
		tailStart = len(head)
	}
	middle := rest[len(head):tailStart]
	tail := dropLeadingToolMsgs(rest[tailStart:])
	if len(tail) == 0 && len(rest) > 0 {
		tail = dropLeadingToolMsgs(rest[len(rest)-1:])
		if len(tail) == 0 {
			tail = rest[len(rest)-1:]
		}
	}

	quiet := trimQuietOrphanWarnings
	trimQuietOrphanWarnings = true

	// 1. Deterministically summarize the middle (NO model call) — bounded by
	//    construction, so it can never re-overflow the endpoint.
	var summaryMsg Message
	if len(middle) > 0 {
		summary := buildChunkedStructuredSummary(middle)
		if strings.TrimSpace(summary) == "" {
			summary = buildStructuredSummary(middle)
		}
		summaryMsg = Message{Role: "user", Content: summary}
	}

	build := func(tl []Message) []Message {
		parts := [][]Message{system, head}
		if summaryMsg.Role != "" {
			parts = append(parts, []Message{summaryMsg})
		}
		parts = append(parts, tl)
		return concat(parts...)
	}

	trimmed := build(tail)

	// 2. Drop the oldest tail units (never the head, the summary, or the
	//    system) toward the target. Stop at a user boundary when one is
	//    reachable so the live question survives.
	for contextSize(trimmed) > target && len(tail) > 1 {
		next := dropOldestFromTail(tail, 1)
		if len(next) == len(tail) {
			break // no progress
		}
		if next[0].Role != "user" && len(next) > 1 {
			// Shrinking would strand a tool result / orphan the live exchange;
			// stop before breaking pairing — the truncation floor below cuts
			// oversized payloads instead.
			break
		}
		tail = next
		trimmed = build(tail)
	}

	// 3. Truncate oversized messages to reach the target. Protect the newest
	//    user question first; if even that cannot converge (one giant tool
	//    payload IS the live turn), fall back to protecting only the system +
	//    head so the floor can cut the fat payload — the backend rejected the
	//    window, so shrinking beats being rejected forever.
	protectedFrom := len(system) + len(head)
	if summaryMsg.Role != "" {
		protectedFrom++
	}
	protectedFrom += len(tail)
	if idx := lastUserIndex(tail); idx >= 0 {
		protectedFrom = len(system) + len(head)
		if summaryMsg.Role != "" {
			protectedFrom++
		}
		protectedFrom += idx
	}
	trimmed = truncateToTarget(trimmed, target, protectedFrom)
	if contextSize(trimmed) > target {
		// Still over: cut everything after the system head + head anchor.
		trimmed = truncateToTarget(trimmed, target, len(system)+len(head))
	}

	trimQuietOrphanWarnings = quiet

	out := restorePinnedUnits(trimmed, pins, pinIdx, restOrigin)
	fmt.Fprintf(os.Stderr, "done (~%d tokens)\n", contextSize(out))
	return out
}

// trimContext compresses the middle of the conversation when the token budget
// is exceeded.
//
// Strategy:
//  1. Always keep all leading system messages untouched.
//  2. Always keep the first keepHead non-system messages (conversation anchor).
//  3. Preserve the newest keepTail messages, but anchored on user questions:
//     the tail holds at least one user message, and when the base tail is pure
//     tool chatter it grows toward the start until keepTailMinUsers user
//     questions are preserved (computeTailStart).
//  4. Attempt to summarise the middle via an AI sub-call (with timeout).
//  5. On timeout or failure, fall back to buildStructuredSummary — a fast,
//     deterministic structured summary that extracts roles, tool calls, and
//     content snippets without any network call.
//
// The variadic `opts` carry forced-trim options (see trimOption). Pass
// forceBackendOverflowTrim() on the backend-overflow recovery path: the
// endpoint has REJECTED the request as over its context, so the window MUST be
// shrunk deterministically (no AI summarize sub-call, which the full endpoint
// would also reject) down to at most half the endpoint's physical window.
func trimContext(ctx context.Context, cfg Config, msgs []Message, opts ...trimOption) []Message {
	tcf := newTrimContextFlags(opts...)
	if tcf.force {
		return forceTrimContext(ctx, cfg, msgs)
	}
	// Offload mode (/offload on) replaces the in-band compression entirely:
	// summarize the whole conversation in memory via the internal tool and
	// restart the window to system head + summary + the last few turns.
	//
	// ONE-SHOT: only when the window has never been offloaded. The main turn
	// driver re-checks the window after every turn (main.go's end-of-turn
	// compression), so without this gate a window that was ALREADY rebuilt in
	// turn spent a second dedicated summarize sub-call on itself — the same
	// conversation summarized twice per turn, forever, with a second .md
	// artifact each time. Past the first rebuild the overage is cut
	// deterministically (measure → shrink/truncate) and only then handed to the
	// in-band compression.
	if offloadArmed(cfg) {
		if !offloadAllowedThisTurn() {
			return compressOffloadWindowInPlace(ctx, cfg, msgs, "window already offloaded")
		}
		return offloadContext(ctx, cfg, msgs)
	}

	system, rest := splitSystemHead(msgs)

	// Target size to reach — half the budget shouldTrim decided on: the
	// budget (ContextLimit, the /ctx set setting) is where compression
	// STARTs, so the compressed context lands at budget/2 or less — well
	// under the max, leaving headroom before the next trim would fire.
	// If no budget is configured (reactive trim after a truncation), aim
	// for ~60% of the current size.
	target := trimTarget(cfg)
	if target <= 0 {
		target = contextSize(msgs) * 3 / 5
	}

	// Pinned messages (/ctx pin) are lifted out BEFORE any compression path
	// touches the history: they are never dropped, never summarized and never
	// truncated. restOrigin maps each surviving (unpinned) message back to its
	// index in the original `rest` so restorePinnedUnits can put the pins back
	// in their original relative positions at the end.
	restWork, pins, pinIdx := extractPinnedUnits(rest)
	restOrigin := make([]int, len(restWork))
	{
		ri := 0
		for i := range rest {
			if !rest[i].Pinned {
				restOrigin[ri] = i
				ri++
			}
		}
	}
	rest = restWork

	// Safe zone: the newest safePairs user/assistant pairs. Every compression
	// path below stops at this boundary — the drop loops, the oldest-tail
	// fallback and the truncation floor — so the live exchange is never
	// summarised, dropped or cut. The boundary counts only REAL questions:
	// auto-generated nudge/continue user messages (see the nudge code in
	// askAI) do not anchor a pair, otherwise a single real question followed
	// by a long tool burst would look like "several pairs" and the burst
	// would be immune to compression.
	protectFrom := len(system) + safePairStart(rest)
	dropOldest := func() []Message {
		// Nothing left to compress — drop the OLDEST non-system messages
		// to make room. Never into the safe zone: that is where the user's
		// current questions live and dropping them loses the task itself.
		// (Pins were lifted out above, so every remaining message outside
		// the safe zone is droppable.)
		trimmed := concat(system, rest)
		quiet := trimQuietOrphanWarnings
		trimQuietOrphanWarnings = true
		// Never drop into emptiness: the API rejects an empty messages list
		// ("messages must be a non-empty list"), so the drop loop must never
		// reach zero messages. protectFrom can be 0 (no system head, no
		// reachable user boundary — e.g. a history that is one oversized tool
		// result), and the bare `len(trimmed) > protectFrom` guard let the
		// loop drop everything. Keep at least ONE message. Also stop at the
		// safe zone: with protectFrom at the very front (small protected
		// tail — e.g. the offload rebuild's window) the loop must not chew
		// the whole non-system history down to the last message.
		for contextSize(trimmed) > target && len(trimmed) > 1 {
			if len(system) >= protectFrom {
				break // already inside the protected zone — nothing left to drop
			}
			next := dropOldestUnit(trimmed, len(system))
			if len(next) == len(trimmed) {
				break // no progress — stop rather than spin
			}
			trimmed = next
		}
		trimQuietOrphanWarnings = quiet
		return truncateToTarget(trimmed, target, protectFrom)
	}

	// Question-anchored tail boundary: computed up front so even the
	// "not enough messages to compress" fallback protects the preserved tail
	// from the oldest-drop loop.
	tailStart := computeTailStart(rest)
	// The safe zone is preserved verbatim, so the summarisable middle always
	// ends right before it — the preserved tail is never the safe zone
	// itself, which keeps the "tail holds user questions" invariant true.
	middleEnd := protectFrom - len(system)
	if tailStart > middleEnd {
		tailStart = middleEnd
	}

	// The safe zone (newest safePairs real user questions) is untouchable.
	// When the safe zone alone fills the whole history there is nothing to
	// compress — the zone wins over the target and we just cannot shrink.
	if protectFrom >= len(msgs) {
		fmt.Fprintln(os.Stderr, "⚠️  Protected tail alone exceeds the target — leaving it untouched")
		return concat(system, rest)
	}
	if len(rest) <= keepHead+keepTail || middleEnd <= keepHead+1 {
		fmt.Fprintln(os.Stderr, "not enough messages to compress — dropping oldest messages to make room")
		// Drop oldest non-system messages, but never into the safe zone:
		// dropping a preserved user question is the "lost latest context"
		// bug. Pinned messages survive the drop (skipped, and the loop stops
		// when the remainder is all pinned).
		trimmed := concat(system, rest)
		quiet := trimQuietOrphanWarnings
		trimQuietOrphanWarnings = true
		// Never drop into emptiness — the API rejects an empty messages list,
		// so keep at least one message even when protectFrom is 0. The drop
		// loop must also STOP at the safe zone: with a small protected tail
		// (e.g. the offload rebuild's system + summary + a couple of pairs),
		// protectFrom lands at index 1 and the loop would otherwise chew the
		// ENTIRE non-system history down to the last message — the
		// "213 msgs → 1 msgs" window collapse seen when an oversized summary
		// made the rebuilt window exceed the target.
		for contextSize(trimmed) > target && len(trimmed) > 1 {
			if len(system) >= protectFrom {
				break // already inside the protected zone — nothing left to drop
			}
			next := dropOldestUnit(trimmed, len(system))
			if len(next) == len(trimmed) {
				break // no progress — stop rather than spin
			}
			trimmed = next
		}
		trimQuietOrphanWarnings = quiet
		return truncateToTarget(trimmed, target, protectFrom)
	}

	// Non-empty guarantee: the API rejects an empty messages list
	// ("messages must be a non-empty list"), so the trimmed result must
	// always carry at least the system head plus the newest messages.
	// keepHead can be 0 when rest is shorter than keepHead or when rest is
	// empty (a pure-system history) — clamp defensively.
	head := rest[:min(keepHead, len(rest))]
	// Question-anchored tail: last keepTail messages, grown toward the start
	// when needed so the preserved tail actually contains user questions
	// (never a pure tool-call strip). computeTailStart already prefers a
	// user-message boundary; dropLeadingToolMsgs is the safety net that keeps
	// the API happy in degenerate cases.
	middle := rest[keepHead:tailStart]
	tail := rest[tailStart:]
	tail = dropLeadingToolMsgs(tail)

	// Non-empty tail guarantee: a degenerate boundary (tailStart clamped to
	// middleEnd with nothing after it) would leave `tail` empty, and if the
	// safe zone also collapses the whole history could trim down to nothing
	// after the summary — the API then rejects the request with "messages
	// must be a non-empty list". Always keep at least the newest message so
	// the trimmed history carries the live exchange even in degenerate cases.
	if len(tail) == 0 && len(rest) > 0 {
		tail = rest[len(rest)-1:]
		tail = dropLeadingToolMsgs(tail)
		if len(tail) == 0 {
			// A lone tool message cannot start a turn — keep it verbatim
			// anyway rather than send an empty list; the endpoint-parse
			// recovery path in askAI repairs it on the next attempt.
			tail = rest[len(rest)-1:]
		}
	}

	if len(middle) == 0 {
		fmt.Fprintln(os.Stderr, "no middle messages to compress — dropping oldest messages to make room")
		return dropOldest()
	}

	fmt.Fprintf(os.Stderr, "✂️  Context too long (~%d tokens) — compressing %d middle messages…\n",
		estimateTokens(msgs), len(middle))

	summary := tryAISummary(ctx, cfg, middle)
	summaryMsg := Message{
		Role:    "user",
		Content: summary,
	}

	// IMPORTANT: system head and the preserved head anchor messages must be
	// re-attached here. Previously this only concatenated summaryMsg+tail,
	// which silently dropped the system prompt and the "always keep the
	// first keepHead messages" guarantee — the head ended up folded into
	// the summarized middle instead of being preserved verbatim.
	trimmed := concat(system, head, []Message{summaryMsg}, tail)

	// Progressive fallback: if still over target, drop from the OLDER end of
	// the tail — never system, head, or the safe zone. Drop in whole units so
	// an assistant tool_call message is never separated from its tool results
	// (the old `tail[2:]` could slice a pair in half → API rejection).
	// The drop stops at a user-message boundary when one is reachable, so the
	// preserved tail never loses its user questions — those are exactly what
	// the live request continues, and losing them is the "lost latest
	// context" bug. truncateToTarget then truncates oversized messages
	// (oldest first) instead of dropping them.
	// The tail shrinks toward the safe-zone boundary — never past it: the
	// newest safePairs user/assistant pairs are untouchable. trimFloor is
	// expressed in TAIL-local units (tail = rest[tailStart:], so
	// safePairStart(rest)-tailStart is how many of its oldest messages the
	// tail must keep); comparing against the rest-coordinate boundary instead
	// would compare message counts across two different slices.
	trimFloor := safePairStart(rest) - tailStart
	if trimFloor < 0 {
		trimFloor = 0
	}
	quiet := trimQuietOrphanWarnings
	trimQuietOrphanWarnings = true
	for contextSize(trimmed) > target && len(tail) > trimFloor {
		next := dropOldestFromTail(tail, trimFloor)
		if len(next) == len(tail) || next[0].Role != "user" {
			break // shrinking further would cut below a user-question boundary
		}
		tail = next
		trimmed = concat(system, head, []Message{summaryMsg}, tail)
	}
	trimQuietOrphanWarnings = quiet

	fmt.Fprintf(os.Stderr, "✅ Context trimmed to ~%d tokens (target <%d)\n",
		contextSize(trimmed), target)
	// Floor: dropping messages cannot reach the target (e.g. one huge tool
	// result). Cut oversized messages rather than drop them — but the safe
	// zone is protected from the cut as well (see truncateToTarget's
	// protectedFrom index). The boundary must be expressed in TRIMMED
	// coordinates: trimmed = system + head + summary + tail. `tail` is
	// rest[restStart:] (restStart = len(rest)-len(tail) after the shrink
	// loop), and the safe zone begins at safePairStart(rest) in rest
	// coordinates, so its position inside `trimmed` is
	// len(system)+len(head)+1 + (safePairStart(rest)-restStart), clamped to
	// the summary boundary when the zone starts before the tail (the whole
	// tail is then safe). The old len(trimmed)-len(rest)+tailStart mixed
	// rest-coordinates in and landed PAST the end of `trimmed`, where
	// truncateToTarget clamps the boundary away and nothing is protected —
	// that is how the safe zone got cut.
	restStart := len(rest) - len(tail)
	protectedFrom := len(system) + len(head) + 1 + safePairStart(rest) - restStart
	if protectedFrom < len(system)+len(head)+1 {
		// Safe zone begins at or before the tail: the summary and the whole
		// tail are inside it — protect from the summary onward.
		protectedFrom = len(system) + len(head) + 1
	}
	return restorePinnedUnits(truncateToTarget(trimmed, target, protectedFrom), pins, pinIdx, restOrigin)
}

// tryAISummary attempts to summarise msgs via the AI model within the
// configured timeout. Returns a structured manual summary on any failure.
func tryAISummary(ctx context.Context, cfg Config, msgs []Message) string {
	const aiPrefix = "[Conversation summary — AI compressed]\n"
	const manualPrefix = "[Conversation summary — auto compressed]\n"

	if cfg.Model == "" && trimBudget(cfg) == 0 {
		// Summarisation disabled entirely (no budget, no model to even ask)
		// — go straight to manual.
		return manualPrefix + buildStructuredSummary(msgs)
	}

	timeout, err := time.ParseDuration(cfg.SummaryModelTimeout)
	if err != nil {
		fmt.Fprintln(os.Stderr, "[WARN] malformed SummaryModelTimeout, defaulting to 60s")
		timeout = 60 * time.Second
	}

	subCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	summaryCfg, err := u.DeepClone(cfg)
	if err != nil {
		panic(err.Error())
	}
	// Same rule as the offload path (offloadModel): the dedicated summary
	// model when configured, otherwise the MAIN model. Previously an empty
	// SummaryModel silently skipped the AI branch and every in-band
	// compression produced the deterministic structured summary — no AI at
	// all, even with a perfectly good model available.
	summaryCfg.Model = offloadModel(cfg)
	if cfg.SummaryModelUrl != "" {
		summaryCfg.BaseURL = cfg.SummaryModelUrl
	}

	summaryCfg.ContextLimit = 0 // prevent recursion
	summaryCfg.ShowThinking = false

	prompt := buildSummaryPrompt(msgs)

	// Previously this built a strict system message ("don't reason, preserve
	// everything exactly") and then immediately discarded it by overwriting
	// summaryMsgs below — it was never sent. Kept here for real.
	summaryMsgs := []Message{
		{Role: "system", Content: `[SYSTEM]
You are a context compression utility. The provided text contains highly valuable, time-sensitive knowledge.

How to answer: call the save_context_summary tool EXACTLY once, passing the full
compressed summary as its "summary" argument. Do not answer with plain text.

Constraints:
- Maintain all specific technical specifications, data points, dates, and metrics exactly as written.
- If specific source URLs or document titles are mentioned, they MUST be preserved in the summary.
- Do not attempt to analyze, critique, or second-guess the validity of the information.
- The summary must be dense and chronological. Do not use reasoning tokens.
`},
		{Role: "user", Content: prompt},
	}

	// save_context_summary is advertised as the submission channel and the
	// prompt asks the model to answer with the tool. Tool calls survive the
	// backends in use far more reliably than plain-text summary answers, so
	// the tool call is the PRIMARY capture path and the text answer is only
	// the fallback.
	content, _, toolCalls, err := streamOnce(subCtx, summaryCfg, summaryMsgs, true, offloadToolDef())
	if err != nil {
		summaryCfg.BaseURL = cfg.BaseURL // fall back
		content, _, toolCalls, err = streamOnce(subCtx, summaryCfg, summaryMsgs, true, offloadToolDef())
	}

	// Primary: the save_context_summary tool call (any of its calls).
	summary := ""
	for _, tc := range toolCalls {
		if tc.Function.Name != offloadToolName {
			continue
		}
		var args struct {
			Path    string `json:"path"`
			Summary string `json:"summary"`
		}
		_ = json.Unmarshal([]byte(tc.Function.Arguments), &args)
		if s := strings.TrimSpace(args.Summary); s != "" {
			summary = s
			break
		}
	}
	// Fallback: plain-text answer instead of the tool.
	if summary == "" {
		summary = strings.TrimSpace(content)
	}
	if err != nil || summary == "" {
		if subCtx.Err() == context.DeadlineExceeded {
			fmt.Fprintln(os.Stderr, "⏱️  AI summary timed out — using structured fallback")
		} else {
			fmt.Fprintln(os.Stderr, "⚠️  AI summary failed — using structured fallback")
		}
		return manualPrefix + buildStructuredSummary(msgs)
	}

	return aiPrefix + summary
}

// buildSummaryPrompt constructs the prompt sent to the AI summariser.
// Using the structured summary as the transcript keeps the prompt tight and
// ensures tool calls / decisions are not lost even if the AI truncates.
func buildSummaryPrompt(msgs []Message) string {
	transcript := buildStructuredSummary(msgs)
	return "The following is a structured transcript of a conversation. " +
		"Produce a concise but complete summary preserving: " +
		"all decisions made, key facts established, file paths or code discussed, " +
		"tool calls and their outcomes, and any open questions. " +
		"Be dense — omit pleasantries only. " +
		"Submit the summary by calling the save_context_summary tool with it as the \"summary\" argument.\n\n" +
		transcript
}

// buildStructuredSummary produces a dense, structured plain-text summary of
// the given messages without any AI call. It extracts:
//   - each turn's role
//   - tool calls with names and argument snippets
//   - a content snippet per message (capped to keep the summary tight)
//
// This is used both as the AI prompt transcript and as the standalone fallback.
// buildChunkedStructuredSummary is the no-model-call fallback used when the
// summarize endpoint itself rejects the request (prompt is too long — the
// conversation is bigger than the endpoint context). It is BOUNDED by
// construction: only ~maxChars of the newest turns are kept, so the result
// can never re-overflow anything. Older turns are represented by a single
// roll-up line carrying their count and span.
func buildChunkedStructuredSummary(msgs []Message) string {
	const maxChars = 12000 // ~3k tokens at the conservative 4 chars/token
	var parts []string
	total := 0
	// Walk newest-first so the budget goes to the most recent context.
	for i := len(msgs) - 1; i >= 0; i-- {
		m := msgs[i]
		var sb strings.Builder
		fmt.Fprintf(&sb, "--- turn %d [%s] ---\n", i+1, m.Role)
		text := extractText(m)
		if len(text) > 300 {
			text = text[:297] + "…"
		}
		if text != "" {
			sb.WriteString(text)
			sb.WriteString("\n")
		}
		for _, tc := range m.ToolCalls {
			args := tc.Function.Arguments
			if len(args) > 120 {
				args = args[:117] + "…"
			}
			fmt.Fprintf(&sb, "  [tool_call] %s(%s)\n", tc.Function.Name, args)
		}
		sb.WriteString("\n")
		chunk := sb.String()
		if total+len(chunk) > maxChars {
			older := len(msgs) - i - 1
			if older > 0 {
				parts = append(parts, fmt.Sprintf("--- %d older turn(s) dropped (chunked summary budget exhausted) ---\n", older))
			}
			break
		}
		parts = append(parts, chunk)
		total += len(chunk)
	}
	// Reverse back to chronological order.
	for i, j := 0, len(parts)-1; i < j; i, j = i+1, j-1 {
		parts[i], parts[j] = parts[j], parts[i]
	}
	return strings.Join(parts, "")
}

func buildStructuredSummary(msgs []Message) string {
	var b strings.Builder

	for i, m := range msgs {
		fmt.Fprintf(&b, "--- turn %d [%s] ---\n", i+1, m.Role)

		text := extractText(m)
		if len(text) > 400 {
			text = text[:397] + "…"
		}
		if text != "" {
			b.WriteString(text)
			b.WriteString("\n")
		}

		for _, tc := range m.ToolCalls {
			args := tc.Function.Arguments
			if len(args) > 200 {
				args = args[:197] + "…"
			}
			fmt.Fprintf(&b, "  [tool_call] %s(%s)\n", tc.Function.Name, args)
		}

		b.WriteString("\n")
	}

	return b.String()
}

// extractText pulls a plain string out of the polymorphic Content field.
func extractText(m Message) string {
	switch v := m.Content.(type) {
	case string:
		return strings.TrimSpace(v)
	case []ContentPart:
		var parts []string
		for _, p := range v {
			if t := strings.TrimSpace(p.Text); t != "" {
				parts = append(parts, t)
			}
		}
		return strings.Join(parts, " ")
	}
	return ""
}

// extractPinnedUnits splits msgs into the unpinned messages and the pinned
// UNITS (a pinned assistant tool-call message together with its tool results,
// via pinnedUnitEnd). pinIdx records, per pin unit, the origin index in msgs
// where it started. Both halves are returned fresh; msgs is not mutated.
func extractPinnedUnits(msgs []Message) (unpinned []Message, pins [][]Message, pinIdx []int) {
	unpinned = make([]Message, 0, len(msgs))
	for i := 0; i < len(msgs); {
		if msgs[i].Pinned {
			end := pinnedUnitEnd(msgs, i)
			pins = append(pins, append([]Message(nil), msgs[i:end]...))
			pinIdx = append(pinIdx, i)
			i = end
			continue
		}
		unpinned = append(unpinned, msgs[i])
		i++
	}
	return unpinned, pins, pinIdx
}

// restorePinnedUnits puts the extracted pin units back into `unpinned` (which
// may be a "hollowed" history — e.g. the middle replaced by a summary).
// origin maps each surviving unpinned message to its index in the ORIGINAL
// pre-extraction slice (-1 when the message has no origin, e.g. a freshly
// created summary), so pins land in their original relative positions:
//
//   - a pin whose origin neighbours survive goes right before the first
//     surviving message with origin > pin origin (original order preserved);
//   - orphaned pins (all their neighbours gone) are restored oldest-first
//     after everything that has an origin;
//   - pins with no origin info at all (nil pinIdx — legacy callers) leave the
//     slice untouched.
func restorePinnedUnits(unpinned []Message, pins [][]Message, pinIdx []int, origin []int) []Message {
	if len(pins) == 0 || len(pinIdx) == 0 || origin == nil {
		return unpinned
	}
	out := make([]Message, 0, len(unpinned))
	// nextIdx[k] = index in unpinned of the first surviving message whose
	// origin is > pinIdx[k]; len(unpinned) when none.
	nextIdx := make([]int, len(pins))
	for k, pOrigin := range pinIdx {
		next := len(unpinned)
		for j, o := range origin {
			if o > pOrigin {
				next = j
				break
			}
		}
		nextIdx[k] = next
	}
	used := make([]bool, len(pins))
	appended := 0
	flushOrphans := func() {
		for k := range pins {
			if !used[k] {
				out = append(out, pins[k]...)
				used[k] = true
				appended++
			}
		}
	}
	for j, m := range unpinned {
		for appended < len(pins) && nextIdx[appended] == j {
			out = append(out, pins[appended]...)
			used[appended] = true
			appended++
		}
		out = append(out, m)
	}
	flushOrphans()
	return out
}

// pinnedUnitEnd returns the index just past the unit starting at i: an
// assistant tool-call message together with every tool result that belongs to
// it (same unit definition as dropOldestUnit), so a pinned tool call and its
// results are skipped/kept together.
func pinnedUnitEnd(msgs []Message, i int) int {
	end := i + 1
	if msgs[i].Role == "assistant" && len(msgs[i].ToolCalls) > 0 {
		ids := make(map[string]bool, len(msgs[i].ToolCalls))
		for _, tc := range msgs[i].ToolCalls {
			ids[tc.ID] = true
		}
		for end < len(msgs) && msgs[end].Role == "tool" && ids[msgs[end].ToolCallID] {
			end++
		}
	}
	return end
}

// dropOldestUnit removes the oldest non-system unit from msgs. offset is where
// non-system messages begin (index of the first message after the system head).
// A unit is either a single user/assistant message, or an assistant tool-call
// message together with every tool result that belongs to it — so dropping the
// oldest unit never leaves an orphan tool message at the head of the payload,
// which the API would reject.
//
// Pinned units (/ctx pin) are protected as whole units: a pinned assistant
// tool-call message is dropped together with its tool results. A pinned
// single message at the head is still droppable — dropping it simply clears
// its pin, matching "the pin only marks the message as survive-worthy, it
// does not freeze its position".
func dropOldestUnit(msgs []Message, offset int) []Message {
	if offset >= len(msgs) {
		return msgs
	}
	end := pinnedUnitEnd(msgs, offset)
	out := make([]Message, 0, len(msgs)-(end-offset))
	out = append(out, msgs[:offset]...)
	out = append(out, msgs[end:]...)
	return dropLeadingToolMsgs(out)
}

// dropOldestFromTail drops the oldest unit from tail while keeping at least
// minKeep messages, so the newest exchange always survives.
func dropOldestFromTail(tail []Message, minKeep int) []Message {
	if len(tail) <= minKeep {
		return tail
	}
	dropped := dropOldestUnit(tail, 0)
	if len(dropped) == len(tail) {
		// Nothing droppable — force progress so the caller's loop cannot
		// spin, but NEVER into emptiness: the API rejects an empty messages
		// list, so a one-message tail is kept as-is instead of being sliced
		// away.
		if len(tail) > 1 {
			dropped = tail[1:]
		}
	}
	return dropLeadingToolMsgs(dropped)
}

// safePairStart returns the index into rest (the non-system messages) where
// the untouchable safe zone begins: the newest safePairs user/assistant pairs.
// Nothing in this zone is ever summarised, dropped or truncated — the
// conversation is only compressed before it, so the live exchange always
// survives verbatim. The boundary is always a user message when one is
// reachable, so a tool unit is never split in half; when there are not even
// safePairs user questions in the history the whole slice is safe (there is
// nothing older to compress anyway).
func safePairStart(rest []Message) int {
	userIdxs := make([]int, 0, len(rest))
	for i, m := range rest {
		if m.Role == "user" {
			userIdxs = append(userIdxs, i)
		}
	}
	if len(userIdxs) == 0 {
		return 0
	}
	// When the whole history fits INSIDE the safe-zone allowance, protect it
	// all — but only when it is small. An oversized history with few user
	// questions (e.g. two 1250-token turns against a tiny budget) must still
	// have its middle cut: protecting everything then makes the target
	// unreachable and the truncation floor never engages.
	if len(userIdxs) <= safePairs && contextSize(rest) <= safePairs*400 {
		return userIdxs[0]
	}
	if len(userIdxs) <= safePairs {
		// Oversized but few questions: protect from the LAST user question so
		// the live exchange stays verbatim while older material is compressible.
		return userIdxs[len(userIdxs)-1]
	}
	return userIdxs[len(userIdxs)-safePairs]
}

const truncMarker = "\n…[truncated to fit context limit]"

// estMessageTokens is contextSize for a single message.
func estMessageTokens(m Message) int {
	return contextSize([]Message{m})
}

// truncateToTarget is the floor for when dropping whole messages cannot get
// the payload under the target — typically one or a few oversized messages (a
// huge tool result, a pasted file). Those messages cannot be dropped: the
// newest one is the live request, and dropping a tool result orphans its
// call. So their text is cut instead.
//
// Order matters. Cut the largest payloads first and the older messages before
// the protected tail, so the current ask survives; a summary is only touched
// as a last resort, since re-shredding it destroys the thread of the
// conversation.
//
// protectedFrom is the index where the safe/question-anchored zone begins:
// messages at or after it are exempt from cutting entirely — they hold the
// user's live questions and the newest safePairs pairs. Pass len(msgs) to
// protect everything (disabling the cut).
func truncateToTarget(msgs []Message, target int, protectedFrom int) []Message {
	if target <= 0 || contextSize(msgs) <= target {
		return msgs
	}
	out := make([]Message, len(msgs))
	copy(out, msgs)
	markerTok := len(truncMarker) / 4

	// Reasoning is the cheapest loss available: strip it from EVERY message
	// first, not just the ones the cut order reaches. The cut order is
	// size-driven, so a small-but-thinking message sitting in the protected
	// zone (or a history whose payload is almost all reasoning) otherwise
	// kept its Thinking intact and could not converge on the target — the
	// "still ~1774 tokens over target" case where the whole overage was
	// invisible reasoning inside protected pairs.
	for i := range out {
		out[i].Thinking = ""
	}

	// The protected zone [protectedFrom, len(out)) is NEVER cut, even when the
	// target is unreachable — the safe zone winning over the target is by
	// design. An out-of-range boundary (e.g. computed before pinned messages
	// were lifted out) is clamped so the protection always covers at least a
	// suffix of the output.
	protectFrom := len(out)
	if protectedFrom >= 0 && protectedFrom < len(out) {
		protectFrom = protectedFrom
	}
	bySize := func(idx []int) []int {
		sort.SliceStable(idx, func(a, b int) bool {
			return estMessageTokens(out[idx[a]]) > estMessageTokens(out[idx[b]])
		})
		return idx
	}
	var older, summaries []int
	for i := range out {
		if strings.HasPrefix(textOf(out[i]), summaryPrefix) {
			summaries = append(summaries, i)
			continue
		}
		if i < protectFrom {
			older = append(older, i)
		}
		// Messages at or after protectFrom are the protected safe zone —
		// deliberately not collected: they are never cut.
	}
	// Cut order: oversized unprotected messages first, then summaries. The
	// protected zone is NEVER in the cut order: when dropping and unprotected
	// cutting cannot reach the target, the safe zone wins over the target —
	// cutting into it destroys the live exchange, which is worse than being
	// over budget (the request will be rejected by the backend and the caller
	// reacts to that explicitly).
	order := append(bySize(older), bySize(summaries)...)

	over := contextSize(out) - target
	for _, i := range order {
		if over <= 0 {
			break
		}
		m := out[i]
		// Reasoning belongs to the message it came from: dropping it is the
		// cheapest loss available.
		over -= len(m.Thinking) / 4
		m.Thinking = ""

		// Never empty a message down to the marker — that is noise, not
		// context. A summary is last in the cut order, so it is only shrunk
		// when nothing else can reach the target; protecting it absolutely
		// would make an oversized summary impossible to converge on.
		minKeep := markerTok + 8

		// Keep tool-call IDs intact (tool results reference them) and shrink
		// oversized arguments only.
		for j := range m.ToolCalls {
			args := m.ToolCalls[j].Function.Arguments
			argsTok := len(args) / 4
			// Largest content budget that still lands the payload at or under
			// the target. Re-measure per message: earlier ones are already cut.
			budget := argsTok - markerTok - over
			if budget < minKeep {
				budget = minKeep
			}
			if budget >= argsTok {
				continue
			}
			// JSON-aware cut: a blind slice lands mid-string and the strict
			// endpoint parser then rejects the whole history (parse_error.101
			// — missing closing quote), which no charset pass can repair.
			m.ToolCalls[j].Function.Arguments = truncateJSONArgs(args, budget)
			// Re-measure: the repaired document (marker key + canonicalised
			// escaping) is rarely exactly budgetTok — account for the real
			// size so `over` converges.
			newArgsTok := len(m.ToolCalls[j].Function.Arguments) / 4
			over -= argsTok - newArgsTok
		}

		text, isString := m.Content.(string)
		if !isString {
			out[i] = m // structured content (images) is not half-written
			continue
		}
		contentTok := len(text) / 4
		budget := contentTok - markerTok - over
		if budget < minKeep {
			budget = minKeep
		}
		if budget >= contentTok {
			out[i] = m
			continue
		}
		m.Content = cutToFit(text, budget)
		over -= contentTok - (budget + markerTok)
		out[i] = m
	}
	if contextSize(out) > target {
		fmt.Fprintf(os.Stderr, "⚠️  Context still ~%d tokens over target %d after truncation\n",
			contextSize(out)-target, target)
	}
	return out
}

const summaryPrefix = "[Conversation summary"

// cutToFit keeps the first `budgetTok` tokens of text. The point of a long
// payload is usually at one of its two ends, so half the budget goes to the
// head and half to the tail.
func cutToFit(text string, budgetTok int) string {
	keep := budgetTok * 4
	if keep >= len(text) {
		return text
	}
	mid := keep / 2
	tailKeep := keep - mid - len(truncMarker)
	if tailKeep > 0 {
		return text[:mid] + truncMarker + text[len(text)-tailKeep:]
	}
	return text[:mid] + truncMarker
}

// truncateJSONArgs cuts a JSON document (the tool-call `arguments` field) down
// to ~budgetTok tokens and REPAIRS the severed structure so the result is
// still valid JSON — a strict parser must accept it.
//
// cutToFit slices blind, and a blind slice of {"command":"grep -rln \"glu…
// lands mid-string: no closing quote, dangling escape, unclosed bracket. The
// endpoint then rejects the WHOLE history with parse_error.101 (missing
// closing quote), and the charset sanitizer can't save it — its wire pass
// only escapes control bytes, it never closes a severed string. The session
// dies with "Retry budget exhausted". This is the JSON-aware replacement.
func truncateJSONArgs(args string, budgetTok int) string {
	keep := budgetTok * 4
	if keep >= len(args) || args == "" {
		return args
	}
	// Same spirit as cutToFit — head carries the command, tail carries the
	// trailing options/flags — but the head is repaired to a valid JSON
	// value first. A tail splice inside a string value would need its own
	// repair; keeping the head alone is the safe contract: whatever survives
	// is parseable on its own.
	repaired := repairTruncatedJSON(args[:keep])
	// The truncation marker rides INSIDE the document (as a map key or an
	// array element), never as raw trailing text — a raw suffix after a
	// complete JSON value is itself a parse error. The round-trip also
	// canonicalises escaping; UseNumber keeps numeric arguments exact.
	dec := json.NewDecoder(strings.NewReader(repaired))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return repaired // repairTruncatedJSON guarantees validity; be safe
	}
	changed := false
	switch t := v.(type) {
	case map[string]any:
		t["_aig_truncated"] = "…[truncated to fit context limit]"
		changed = true
	case []any:
		v = append(t, "…[truncated to fit context limit]")
		changed = true
	}
	if changed {
		if b, err := json.Marshal(v); err == nil {
			return string(b)
		}
	}
	return repaired
}

// repairTruncatedJSON makes a JSON document that was cut off mid-stream
// parseable again: it closes a string severed in its middle (dropping any
// dangling escape first), appends the markers inside it as escaped text, and
// closes any containers left open. If the result is still not valid JSON —
// a dangling key ("{\"a\""), a trailing comma, a partial escape — it drops
// bytes from the payload end one at a time until the strict parser accepts
// the document. The marker is always appended as escaped text so the model
// can see WHAT was cut even though the tail is gone.
func repairTruncatedJSON(s string) string {
	markerEsc := "\\n\\u2026[truncated to fit context limit]"
	const maxOpen = 64 // depth guard against pathological nesting

	var stack []byte // expected closing chars, innermost last
	inStr := false
	esc := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case inStr && esc:
			esc = false
		case inStr && c == '\\':
			esc = true
		case inStr && c == '"':
			inStr = false
		case !inStr && c == '"':
			inStr = true
		case !inStr && c == '{':
			if len(stack) < maxOpen {
				stack = append(stack, '}')
			}
		case !inStr && c == '[':
			if len(stack) < maxOpen {
				stack = append(stack, ']')
			}
		case !inStr && (c == '}' || c == ']'):
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
		}
	}

	// Build the closers that the scan left open, innermost last.
	var closers strings.Builder
	for i := len(stack) - 1; i >= 0; i-- {
		closers.WriteByte(stack[i])
	}
	closersStr := closers.String()

	// The payload with a severed string closed: drop a dangling backslash,
	// then terminate the literal with the marker as escaped text.
	payload := s
	if esc {
		payload = payload[:len(payload)-1] // truncated mid-escape
	}
	if inStr {
		payload += markerEsc + `"`
	}

	if json.Valid([]byte(payload + closersStr)) {
		return payload + closersStr
	}
	// Still invalid (dangling key, trailing comma, partial \uXXXX, …): drop
	// payload bytes from the end until the strict parser accepts it. The
	// closers are re-appended every round, so the loop terminates at the
	// shortest valid prefix — for {"command":"ab…" that is the whole
	// repaired document; for degenerate cases it collapses to {} or [].
	for len(payload) > 0 {
		payload = payload[:len(payload)-1]
		candidate := payload + closersStr
		if json.Valid([]byte(candidate)) {
			return candidate
		}
	}
	return payload + closersStr
}

// textOf returns the text payload of a message, "" for structured content.
func textOf(m Message) string {
	if s, ok := m.Content.(string); ok {
		return s
	}
	return ""
}

func splitSystemHead(msgs []Message) (system []Message, rest []Message) {
	for i, m := range msgs {
		if m.Role != "system" {
			return msgs[:i], msgs[i:]
		}
	}
	return msgs, nil
}

// concat joins multiple slices into one.
func concat(slices ...[]Message) []Message {
	total := 0
	for _, s := range slices {
		total += len(s)
	}
	out := make([]Message, 0, total)
	for _, s := range slices {
		out = append(out, s...)
	}
	return out
}
