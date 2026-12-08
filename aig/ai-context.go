package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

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
func trimContext(ctx context.Context, cfg Config, msgs []Message) []Message {
	system, rest := splitSystemHead(msgs)

	// Target size to reach. If no explicit limit is configured (reactive
	// trim after a truncation), aim for ~60% of the current size.
	target := cfg.ContextLimit / 2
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

	dropOldest := func() []Message {
		// Nothing left to compress — drop the OLDEST non-system messages
		// to make room. Never the newest one: that is the user's current
		// request and dropping it loses the task itself. (Pins were lifted
		// out above, so every remaining message is droppable.)
		trimmed := concat(system, rest)
		quiet := trimQuietOrphanWarnings
		trimQuietOrphanWarnings = true
		for contextSize(trimmed) > target && len(trimmed) > len(system)+1 {
			next := dropOldestUnit(trimmed, len(system))
			if len(next) == len(trimmed) {
				break // no progress — stop rather than spin
			}
			trimmed = next
		}
		trimQuietOrphanWarnings = quiet
		return truncateToTarget(trimmed, target)
	}

	// Question-anchored tail boundary: computed up front so even the
	// "not enough messages to compress" fallback protects the preserved tail
	// from the oldest-drop loop.
	tailStart := computeTailStart(rest)

	if len(rest) <= keepHead+keepTail {
		fmt.Fprintln(os.Stderr, "not enough messages to compress — dropping oldest messages to make room")
		// Drop oldest non-system messages, but never the question-anchored
		// tail: dropping a preserved user question is the "lost latest
		// context" bug. Pinned messages survive the drop (skipped, and the
		// loop stops when the remainder is all pinned).
		trimStart := tailStart
		trimmed := concat(system, rest[:trimStart])
		quiet := trimQuietOrphanWarnings
		trimQuietOrphanWarnings = true
		for contextSize(trimmed) > target && trimStart > len(system)+keepHead {
			next := dropOldestUnit(trimmed, len(system))
			if len(next) == len(trimmed) {
				break // no progress — stop rather than spin
			}
			trimmed = next
		}
		trimQuietOrphanWarnings = quiet
		return truncateToTarget(trimmed, target)
	}

	head := rest[:keepHead]
	// Question-anchored tail: last keepTail messages, grown toward the start
	// when needed so the preserved tail actually contains user questions
	// (never a pure tool-call strip). computeTailStart already prefers a
	// user-message boundary; dropLeadingToolMsgs is the safety net that keeps
	// the API happy in degenerate cases.
	middle := rest[keepHead:tailStart]
	tail := rest[tailStart:]
	tail = dropLeadingToolMsgs(tail)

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
	// the tail — never system, head, or the last 2 messages. Drop in whole
	// units so an assistant tool_call message is never separated from its tool
	// results (the old `tail[2:]` could slice a pair in half → API rejection).
	// The drop stops at a user-message boundary when one is reachable, so the
	// preserved tail never loses its user questions — those are exactly what
	// the live request continues, and losing them is the "lost latest
	// context" bug. truncateToTarget then truncates oversized messages
	// (oldest first) instead of dropping them.
	quiet := trimQuietOrphanWarnings
	trimQuietOrphanWarnings = true
	for contextSize(trimmed) > target && len(tail) > 2 {
		next := dropOldestFromTail(tail, 2)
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
	// result). Cut oversized messages rather than drop them — but the
	// question-anchored tail is protected from the cut as well (see
	// truncateToTarget's protectedFrom index).
	protectedFrom := len(trimmed) - len(tail)
	return restorePinnedUnits(truncateToTarget(trimmed, target, protectedFrom), pins, pinIdx, restOrigin)
}

// tryAISummary attempts to summarise msgs via the AI model within the
// configured timeout. Returns a structured manual summary on any failure.
func tryAISummary(ctx context.Context, cfg Config, msgs []Message) string {
	const aiPrefix = "[Conversation summary — AI compressed]\n"
	const manualPrefix = "[Conversation summary — auto compressed]\n"

	if cfg.SummaryModel == "" && cfg.ContextLimit == 0 {
		// Summarisation disabled entirely — go straight to manual.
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
	if cfg.SummaryModel != "" {
		summaryCfg.Model = cfg.SummaryModel
	} else {
		return manualPrefix + buildStructuredSummary(msgs)
	}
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

Constraints:
- Maintain all specific technical specifications, data points, dates, and metrics exactly as written.
- If specific source URLs or document titles are mentioned, they MUST be preserved in the summary.
- Do not attempt to analyze, critique, or second-guess the validity of the information.
- Output a dense, chronological compression. Do not use reasoning tokens.
`},
		{Role: "user", Content: prompt},
	}

	content, _, _, err := streamOnce(subCtx, summaryCfg, summaryMsgs, true)
	if err != nil {
		summaryCfg.BaseURL = cfg.BaseURL // fall back
		content, _, _, err = streamOnce(subCtx, summaryCfg, summaryMsgs, true)
	}
	if err != nil || strings.TrimSpace(content) == "" {
		if subCtx.Err() == context.DeadlineExceeded {
			fmt.Fprintln(os.Stderr, "⏱️  AI summary timed out — using structured fallback")
		} else {
			fmt.Fprintln(os.Stderr, "⚠️  AI summary failed — using structured fallback")
		}
		return manualPrefix + buildStructuredSummary(msgs)
	}

	return aiPrefix + content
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
		"Be dense — omit pleasantries only.\n\n" +
		transcript
}

// buildStructuredSummary produces a dense, structured plain-text summary of
// the given messages without any AI call. It extracts:
//   - each turn's role
//   - tool calls with names and argument snippets
//   - a content snippet per message (capped to keep the summary tight)
//
// This is used both as the AI prompt transcript and as the standalone fallback.
func buildStructuredSummary(msgs []Message) string {
	var b strings.Builder

	for i, m := range msgs {
		fmt.Fprintf(&b, "--- turn %d [%s] ---\n", i+1, m.Role)

		text := extractText(m)
		if len(text) > 400 {
			text = cutBytesRuneSafe(text, 397) + "…"
		}
		if text != "" {
			b.WriteString(text)
			b.WriteString("\n")
		}

		for _, tc := range m.ToolCalls {
			args := tc.Function.Arguments
			if len(args) > 200 {
				args = cutBytesRuneSafe(args, 197) + "…"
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
		// Nothing droppable — force progress so the caller's loop cannot spin.
		dropped = tail[1:]
	}
	// A single unit (1 assistant tool_call + N parallel tool results) can be
	// bigger than the window: dropping it whole, plus the orphan sweep that
	// follows, can return a slice shorter than minKeep — or empty. The caller
	// indexes [0] on the result, so an empty return is a hard panic.
	dropped = dropLeadingToolMsgs(dropped)
	if len(dropped) < minKeep && len(tail) >= minKeep {
		// Not safe to return: give back the newest minKeep messages instead.
		return tail[len(tail)-minKeep:]
	}
	return dropped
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
// protectedFrom is the index where the question-anchored tail begins: those
// messages are exempt from cutting entirely (they hold the user's questions).
// Pass len(msgs) to disable the exemption; the legacy 3-message newest window
// still applies as a floor when protectedFrom leaves nothing older to cut.
func truncateToTarget(msgs []Message, target int, protectedFrom ...int) []Message {
	if target <= 0 || contextSize(msgs) <= target {
		return msgs
	}
	// Deep copy: Message.ToolCalls is a slice header, so a flat copy(out, msgs)
	// shares the backing array with the caller and every cut below silently
	// rewrites the caller's live history (and the copy askAI took, and the
	// slice loaded from the context file). Content is an interface holding
	// either a string (immutable) or []ContentPart; []ContentPart is left
	// alone below ("structured content is not half-written"), so cloning the
	// tool-call slices is all that is needed.
	out := make([]Message, len(msgs))
	copy(out, msgs)
	for i := range out {
		if len(out[i].ToolCalls) > 0 {
			out[i].ToolCalls = append([]ToolCall(nil), out[i].ToolCalls...)
		}
	}
	markerTok := len(truncMarker) / 4

	protectFrom := len(out)
	if len(protectedFrom) > 0 && protectedFrom[0] >= 0 && protectedFrom[0] < len(out) {
		protectFrom = protectedFrom[0]
	}
	// Floor: when the caller gives no boundary, the newest 3 messages stay out
	// of the cut zone. It may only ever move the boundary LEFT (widening the
	// exempt zone) — never right. The old form (`len(out)-3 > protectFrom`)
	// moved it right and cut messages the caller had explicitly protected,
	// i.e. it shredded the question-anchored tail.
	if n3 := len(out) - 3; n3 >= 0 && n3 < protectFrom {
		protectFrom = n3
	}
	bySize := func(idx []int) []int {
		sort.SliceStable(idx, func(a, b int) bool {
			return estMessageTokens(out[idx[a]]) > estMessageTokens(out[idx[b]])
		})
		return idx
	}
	var older, newer, summaries []int
	for i := range out {
		if strings.HasPrefix(textOf(out[i]), summaryPrefix) {
			summaries = append(summaries, i)
			continue
		}
		if i < protectFrom {
			older = append(older, i)
		} else {
			newer = append(newer, i)
		}
	}
	// Priority: biggest of the older region first, then the protected window
	// OLDEST-FIRST (not biggest-first) so the newest turns — the live ask and
	// its answers — are the last thing damaged, then summaries as the very
	// last resort. The protected window stays in the cut order so a context
	// whose only oversized payload lives inside it can still converge; keeping
	// it exempt entirely would leave trimContext permanently over target.
	sort.SliceStable(newer, func(a, b int) bool { return newer[a] < newer[b] })
	order := append(bySize(older), newer...)
	order = append(order, bySize(summaries)...)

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
		// oversized arguments only — and shrink them STRUCTURALLY. Cutting the
		// arguments string at a raw byte offset produces invalid JSON containing
		// a raw control byte (the marker starts with \n inside a string
		// literal): exactly the payload llama-server's strict parser rejects.
		// The compressor used to be the author of that poison.
		for j := range m.ToolCalls {
			args := m.ToolCalls[j].Function.Arguments
			argsTok := len(args) / 4
			budget := argsTok - markerTok - over
			if budget < minKeep {
				budget = minKeep
			}
			if budget >= argsTok {
				continue
			}
			cut, ok := truncateJSONArgs(args, budget)
			if !ok {
				continue // not shrinkable without breaking JSON — leave intact
			}
			m.ToolCalls[j].Function.Arguments = cut
			over -= argsTok - len(cut)/4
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

// truncJSONMarker is the marker used INSIDE a JSON string value. Unlike
// truncMarker it contains no raw control byte, so the document stays valid.
const truncJSONMarker = "…[truncated]"

// truncateJSONArgs shrinks a tool call's `arguments` JSON document to
// roughly budgetTok tokens WITHOUT breaking it. Strategy: decode, then shrink
// the largest string *values* (that is where the bulk lives — file contents,
// command text) with a rune-safe cut that keeps the document well-formed.
// Structural bytes, numbers, bools and nesting are never touched.
//
// Returns ok=false when the document cannot be parsed or cannot be shrunk
// enough; the caller then leaves the arguments alone rather than corrupting
// them. A truncated tool call is a lie the model cannot act on — a valid but
// oversized payload is recoverable, an invalid one poisons every later turn.
func truncateJSONArgs(args string, budgetTok int) (string, bool) {
	trimmed := strings.TrimSpace(args)
	if trimmed == "" || trimmed[0] != '{' {
		return "", false
	}
	if !json.Valid([]byte(trimmed)) {
		return "", false // already broken upstream: repairing is not ours to attempt
	}
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return "", false
	}
	budgetBytes := budgetTok * 4
	// Try progressively smaller string budgets until we fit or run out.
	for strBudget := budgetBytes; strBudget >= 16; strBudget = strBudget * 3 / 4 {
		shrinkStrings(v, strBudget)
		out, err := json.Marshal(v)
		if err != nil {
			return "", false
		}
		if len(out)/4 <= budgetTok {
			return string(out), true
		}
	}
	return "", false
}

// shrinkStrings walks a decoded JSON value and cuts every string longer than
// maxBytes to a rune boundary plus a marker. Re-run repeatedly (the walk
// rebuilds nothing, so shrinking is monotonic).
func shrinkStrings(v any, maxBytes int) {
	switch t := v.(type) {
	case map[string]any:
		for k, val := range t {
			if s, ok := val.(string); ok {
				if len(s) > maxBytes {
					t[k] = cutBytesRuneSafe(s, maxBytes-len(truncJSONMarker)) + truncJSONMarker
				}
				continue
			}
			shrinkStrings(val, maxBytes)
		}
	case []any:
		for i, val := range t {
			if s, ok := val.(string); ok {
				if len(s) > maxBytes {
					t[i] = cutBytesRuneSafe(s, maxBytes-len(truncJSONMarker)) + truncJSONMarker
				}
				continue
			}
			shrinkStrings(val, maxBytes)
		}
	}
}

// cutBytesRuneSafe truncates to at most maxBytes without splitting a rune.
func cutBytesRuneSafe(s string, maxBytes int) string {
	if maxBytes <= 0 || maxBytes >= len(s) {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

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
		// Both cuts must land on rune boundaries: cutting at an arbitrary byte
		// offset emits invalid UTF-8, which strict backends reject outright.
		head := cutBytesRuneSafe(text, mid)
		start := len(text) - tailKeep
		if start < len(head) {
			start = len(head)
		}
		for start < len(text) && !utf8.RuneStart(text[start]) {
			start++
		}
		return head + truncMarker + text[start:]
	}
	return cutBytesRuneSafe(text, mid) + truncMarker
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
