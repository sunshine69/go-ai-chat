package main

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
)

// ---------------------------------------------------------------------------
// /ctx — conversation management for the current session
//
//	/ctx [cmd] where cmd is one of:
//	  pin [idx]      pin a message so it survives the auto context
//	                 compression. No idx pins the message at idx 0.
//	  unpin [idx]    unpin one message; no idx unpins everything
//	  search <re>    search the current conversation with a Go regex and
//	                 list the matching messages
//	  view [idx]     print one message in full (no idx shows idx 0)
//	  delete <idx>   remove a message from the conversation
//	  edit [idx]     open $EDITOR on a message and save the result back
//	  set <N>        set the context token limit (the single budget knob)
//	  off            disable the context limit
//	  sum            print the per-message context summary table
//	  (nothing)      show the limit and current usage
//
// Indices are the normal conversation-list indices — exactly the ones
// printed by /h and /ctx sum (0 = first message, matching /history).
// A negative idx counts from the end Python-style: -1 = last message,
// -2 = the one before it, and so on. All sub-commands operate on the
// CURRENT conversation in the session (the in-memory history bound to
// currentContextPath).
// ---------------------------------------------------------------------------

func handleCtxCommand(text string, history *[]Message, nonInteractive bool) {
	rest := strings.TrimSpace(strings.TrimPrefix(text, "/ctx"))
	sub, subArgs := "", ""
	if rest != "" {
		fields := strings.Fields(rest)
		sub = strings.ToLower(fields[0])
		// subArgs keeps everything after the sub-command verbatim (trimmed),
		// so a search regex may contain spaces.
		subArgs = strings.TrimSpace(strings.TrimPrefix(rest, fields[0]))
	}

	switch sub {
	case "":
		ctxShowStatus(*history)
	case "off":
		config.ContextLimit = 0
		config.CtxOverSizeAllowed = 0
		if !nonInteractive {
			saveConfig()
		}
		fmt.Fprintln(os.Stderr, "✅ Context trimming disabled.")
	case "sum":
		printContextSummary(*history)
	case "pin", "unpin":
		ctxPinCommand(sub, subArgs, history, nonInteractive)
	case "search":
		ctxSearchCommand(subArgs, *history)
	case "view":
		ctxViewCommand(subArgs, *history)
	case "delete", "del", "rm":
		ctxDeleteCommand(subArgs, history, nonInteractive)
	case "edit":
		ctxEditCommand(subArgs, history, nonInteractive)
	case "set":
		ctxSetLimit(subArgs, nonInteractive)
	default:
		ctxPrintUsage()
	}
}

// ctxShowStatus prints the limit / usage line (the old bare "/ctx") plus the
// list of pinned messages, if any.
func ctxShowStatus(history []Message) {
	if config.ContextLimit == 0 {
		fmt.Fprintln(os.Stderr, "ℹ️  Context trimming disabled. Use /ctx set <tokens> to enable (e.g. /ctx set 6000).")
	} else {
		// The trim budget IS the configured limit now (ContextLimit is the
		// single knob), shown for parity with the trim messages.
		fmt.Fprintf(os.Stderr, "ℹ️  Context limit: %d tokens (~%d chars), trim budget: %d tokens. Current usage: ~%d tokens.\n",
			config.ContextLimit, config.ContextLimit*4, trimBudget(*config), estimateTokens(history))
	}
	if pins := ctxPinnedList(history); pins != "" {
		fmt.Fprintf(os.Stderr, "📌 Pinned messages: %s\n", pins)
	}
}

// ctxPinnedList renders the pinned messages as "idx N (role)".
func ctxPinnedList(history []Message) string {
	var out []string
	for i, m := range history {
		if m.Pinned {
			out = append(out, fmt.Sprintf("%d (%s)", i, m.Role))
		}
	}
	return strings.Join(out, ", ")
}

func ctxPrintUsage() {
	fmt.Fprintln(os.Stderr, "Usage: /ctx [cmd]")
	fmt.Fprintln(os.Stderr, "  /ctx                     show the context limit and current usage")
	fmt.Fprintln(os.Stderr, "  /ctx set <N>|off         set the context token limit (min 500) or disable it")
	fmt.Fprintln(os.Stderr, "  /ctx sum                 print the per-message context summary table")
	fmt.Fprintln(os.Stderr, "  /ctx pin [idx]           pin a message so it survives auto compression")
	fmt.Fprintln(os.Stderr, "  /ctx unpin [idx]         unpin one message; no idx unpins everything")
	fmt.Fprintln(os.Stderr, "  /ctx search <go-regex>   search the conversation and list matching messages")
	fmt.Fprintln(os.Stderr, "  /ctx view [idx]          print one message in full")
	fmt.Fprintln(os.Stderr, "  /ctx delete <idx>        delete a message")
	fmt.Fprintln(os.Stderr, "  /ctx edit [idx]          edit a message in $EDITOR and save it")
	fmt.Fprintln(os.Stderr, "  idx is the normal conversation index (same as /h: 0 = first);")
	fmt.Fprintln(os.Stderr, "  negative counts from the end Python-style (-1 = last message)")
}

// ctxResolveIdx maps a conversation index to an absolute index in msgs.
// Positive idx is the normal list index (0 = first message, matching /h);
// a negative idx counts from the end Python-style: -1 = last message,
// -2 = the one before it, …, -len = first message. ok is false when out
// of range.
func ctxResolveIdx(msgs []Message, idx int) (int, bool) {
	n := len(msgs)
	abs := idx
	if abs < 0 {
		abs += n // Python-style: -1 → n-1, -n → 0
	}
	if abs < 0 || abs >= n {
		return 0, false
	}
	return abs, true
}

// ctxPersist writes the conversation back to its context file so pins,
// edits and deletions survive a restart. No-op in one-shot mode.
func ctxPersist(history []Message) {
	if currentContextPath == "" {
		return
	}
	if err := saveHistoryOf(history); err != nil {
		fmt.Fprintf(os.Stderr, "⚠️  Could not save history: %v\n", err)
	}
}

// ctxPreview is a one-line, length-capped preview of a message used in the
// list/search output.
func ctxPreview(m Message) string {
	text := strings.ReplaceAll(extractText(m), "\n", " ")
	if text == "" && len(m.ToolCalls) > 0 {
		var names []string
		for _, tc := range m.ToolCalls {
			names = append(names, tc.Function.Name)
		}
		text = "[tools: " + strings.Join(names, ", ") + "]"
	}
	runes := []rune(text)
	if len(runes) > 70 {
		return string(runes[:69]) + "…"
	}
	return text
}

// ctxSetLimit handles "/ctx set <N>": the single context token limit knob.
func ctxSetLimit(args string, nonInteractive bool) {
	if args == "" {
		fmt.Fprintln(os.Stderr, "Usage: /ctx set <tokens> (min 500), e.g. /ctx set 6000")
		return
	}
	n, err := strconv.Atoi(args)
	if err != nil || n < 500 {
		fmt.Fprintln(os.Stderr, "❌ Usage: /ctx set <tokens> (min 500)")
		return
	}
	config.ContextLimit = n
	// Re-derive the tool-burst ceiling: ContextLimit participates in the
	// budget, so the allowance must follow it.
	config.CtxOverSizeAllowed = deriveCtxOverSize(*config, ctxOversizeFactor())
	if !nonInteractive {
		saveConfig()
	}
	fmt.Fprintf(os.Stderr, "✅ Context limit set to %d tokens (burst ceiling: %d). Current usage: ~%d tokens.\n",
		n, config.CtxOverSizeAllowed, estimateTokensFromHistory())
}

// estimateTokensFromHistory is a tiny helper so ctxSetLimit can report the
// live usage without threading the history through.
func estimateTokensFromHistory() int {
	return estimateTokens(currentHistorySnapshot())
}

// currentHistorySnapshot returns the package-level history slice.
func currentHistorySnapshot() []Message {
	return history
}

// ctxPinCommand handles "/ctx pin [idx]" and "/ctx unpin [idx]".
func ctxPinCommand(sub, args string, history *[]Message, nonInteractive bool) {
	if args == "" {
		if sub == "pin" {
			args = "0" // no idx: pin the message at index 0
		} else {
			// unpin without idx: unpin everything.
			n := 0
			for i := range *history {
				if (*history)[i].Pinned {
					(*history)[i].Pinned = false
					n++
				}
			}
			if !nonInteractive {
				ctxPersist(*history)
			}
			fmt.Fprintf(os.Stderr, "✅ Unpinned %d message(s).\n", n)
			return
		}
	}
	idx, err := strconv.Atoi(args)
	if err != nil {
		fmt.Fprintln(os.Stderr, "❌ Index must be an integer (0 = first message, -1 = last).")
		return
	}
	abs, ok := ctxResolveIdx(*history, idx)
	if !ok {
		fmt.Fprintf(os.Stderr, "❌ Index %d out of range (conversation has %d messages, valid: 0-%d or -1--%d).\n",
			idx, len(*history), len(*history)-1, len(*history))
		return
	}
	(*history)[abs].Pinned = sub == "pin"
	if !nonInteractive {
		ctxPersist(*history)
	}
	verb := "pinned"
	if sub != "pin" {
		verb = "unpinned"
	}
	fmt.Fprintf(os.Stderr, "✅ %s message at idx %d (%s): %s\n",
		verb, abs, (*history)[abs].Role, ctxPreview((*history)[abs]))
}

// ctxSearchCommand handles "/ctx search <go-regex>": match the regex against
// message text and tool-call names/arguments, then list the hits.
func ctxSearchCommand(pattern string, history []Message) {
	if pattern == "" {
		fmt.Fprintln(os.Stderr, "Usage: /ctx search <go-regex>")
		return
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		fmt.Fprintf(os.Stderr, "❌ Bad regex %q: %v\n", pattern, err)
		return
	}
	type hit struct {
		idx int
		m   Message
	}
	var hits []hit
	for i, m := range history {
		haystack := extractText(m)
		if len(m.ToolCalls) > 0 {
			var parts []string
			for _, tc := range m.ToolCalls {
				parts = append(parts, tc.Function.Name+" "+tc.Function.Arguments)
			}
			haystack += " " + strings.Join(parts, " ")
		}
		if re.MatchString(haystack) {
			hits = append(hits, hit{idx: i, m: m})
		}
	}
	if len(hits) == 0 {
		fmt.Fprintf(os.Stderr, "🔍 No match for /%s/ in %d message(s).\n", pattern, len(history))
		return
	}
	fmt.Fprintf(os.Stderr, "🔍 %d match(es) for /%s/:\n", len(hits), pattern)
	for _, h := range hits {
		pin := "  "
		if h.m.Pinned {
			pin = "📌"
		}
		fmt.Fprintf(os.Stderr, "  %s idx %-3d %-9s %s\n", pin, h.idx, h.m.Role, ctxPreview(h.m))
	}
}

// ctxViewCommand handles "/ctx view [idx]": print one message in full.
func ctxViewCommand(args string, history []Message) {
	idx := 0
	if args != "" {
		n, err := strconv.Atoi(args)
		if err != nil {
			fmt.Fprintln(os.Stderr, "❌ Index must be an integer (0 = first message, -1 = last).")
			return
		}
		idx = n
	}
	abs, ok := ctxResolveIdx(history, idx)
	if !ok {
		fmt.Fprintf(os.Stderr, "❌ Index %d out of range (conversation has %d messages, valid: 0-%d or -1--%d).\n",
			idx, len(history), len(history)-1, len(history))
		return
	}
	m := history[abs]
	fmt.Fprintf(os.Stderr, "👁️  Message at idx %d:\n", abs)
	if m.Pinned {
		fmt.Fprintln(os.Stderr, "   📌 pinned — survives auto compression")
	}
	fmt.Fprintf(os.Stderr, "   role: %s\n", m.Role)
	if m.ToolCallID != "" {
		fmt.Fprintf(os.Stderr, "   tool_call_id: %s\n", m.ToolCallID)
	}
	for _, tc := range m.ToolCalls {
		fmt.Fprintf(os.Stderr, "   tool_call: %s(%s)\n", tc.Function.Name, tc.Function.Arguments)
	}
	if m.Thinking != "" {
		fmt.Fprintf(os.Stderr, "Thinking:\n%s\n", m.Thinking)
	}
	switch v := m.Content.(type) {
	case string:
		fmt.Fprintln(os.Stderr, "Content:")
		fmt.Fprintln(os.Stderr, v)
	default:
		if b, err := json.MarshalIndent(v, "", "  "); err == nil {
			fmt.Fprintln(os.Stderr, "Content:")
			fmt.Fprintln(os.Stderr, string(b))
		} else {
			fmt.Fprintln(os.Stderr, "Content: [non-text]")
		}
	}
}

// ctxDeleteCommand handles "/ctx delete <idx>".
func ctxDeleteCommand(args string, history *[]Message, nonInteractive bool) {
	if args == "" {
		fmt.Fprintln(os.Stderr, "Usage: /ctx delete <idx> (0 = first message, -1 = last)")
		return
	}
	idx, err := strconv.Atoi(args)
	if err != nil {
		fmt.Fprintln(os.Stderr, "❌ Index must be an integer (0 = first message, -1 = last).")
		return
	}
	abs, ok := ctxResolveIdx(*history, idx)
	if !ok {
		fmt.Fprintf(os.Stderr, "❌ Index %d out of range (conversation has %d messages, valid: 0-%d or -1--%d).\n",
			idx, len(*history), len(*history)-1, len(*history))
		return
	}
	m := (*history)[abs]
	*history = append((*history)[:abs], (*history)[abs+1:]...)
	if !nonInteractive {
		ctxPersist(*history)
	}
	fmt.Fprintf(os.Stderr, "🗑️  Deleted message at idx %d (%s): %s\n",
		abs, m.Role, ctxPreview(m))
}

// ctxEditCommand handles "/ctx edit [idx]": open $EDITOR on the message
// (same mechanism as /edit) and save the result back into the conversation.
func ctxEditCommand(args string, history *[]Message, nonInteractive bool) {
	if args == "" {
		fmt.Fprintln(os.Stderr, "Usage: /ctx edit <idx> (0 = first message, -1 = last)")
		return
	}
	idx, err := strconv.Atoi(args)
	if err != nil {
		fmt.Fprintln(os.Stderr, "❌ Index must be an integer (0 = first message, -1 = last).")
		return
	}
	abs, ok := ctxResolveIdx(*history, idx)
	if !ok {
		fmt.Fprintf(os.Stderr, "❌ Index %d out of range (conversation has %d messages, valid: 0-%d or -1--%d).\n",
			idx, len(*history), len(*history)-1, len(*history))
		return
	}
	var initial string
	switch v := (*history)[abs].Content.(type) {
	case string:
		initial = v
	default:
		fmt.Fprintln(os.Stderr, "⚠️  Only text messages can be edited (this one is structured).")
		return
	}
	edited, err := openInEditor(initial)
	if err != nil {
		fmt.Fprintf(os.Stderr, "❌ Editor error: %v\n", err)
		return
	}
	if strings.TrimSpace(edited) == "" {
		fmt.Fprintln(os.Stderr, "⚠️  Empty input — keeping the original message.")
		return
	}
	if edited == initial {
		fmt.Fprintln(os.Stderr, "ℹ️  No change.")
		return
	}
	(*history)[abs].Content = edited
	if !nonInteractive {
		ctxPersist(*history)
	}
	fmt.Fprintf(os.Stderr, "✅ Edited and saved message at idx %d (%s).\n",
		abs, (*history)[abs].Role)
}
