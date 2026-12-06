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
//	  pin [idx]      pin a message (idx counts from the NEWEST message:
//	                 0 = last, 1 = second to last, …) so it survives the
//	                 auto context compression. No idx pins the newest.
//	  unpin [idx]    unpin one message; no idx unpins everything
//	  search <re>    search the current conversation with a Go regex and
//	                 list the matching messages
//	  view [idx]     print one message in full (no idx shows the newest)
//	  delete <idx>   remove a message from the conversation
//	  edit [idx]     open $EDITOR on a message and save the result back
//	  <number>       set the context token limit (the classic /ctx <N>)
//	  off            disable the context limit
//	  sum            print the per-message context summary table
//	  (nothing)      show the limit and current usage
//
// Every idx is "from the latest": 0 = newest message, 1 = the one before
// it, and negatives count from the start (-1 = first message), matching
// /trimctx. All sub-commands operate on the CURRENT conversation in the
// session (the in-memory history bound to currentContextPath).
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
	default:
		// Classic behaviour: /ctx <tokens> sets the limit.
		n, err := strconv.Atoi(sub)
		if err != nil || n < 500 {
			ctxPrintUsage()
			return
		}
		config.ContextLimit = n
		if !nonInteractive {
			saveConfig()
		}
		fmt.Fprintf(os.Stderr, "✅ Context limit set to %d tokens. Current usage: ~%d tokens.\n",
			n, estimateTokens(*history))
	}
}

// ctxShowStatus prints the limit / usage line (the old bare "/ctx") plus the
// list of pinned messages, if any.
func ctxShowStatus(history []Message) {
	if config.ContextLimit == 0 {
		fmt.Fprintln(os.Stderr, "ℹ️  Context trimming disabled. Use /ctx <tokens> to enable (e.g. /ctx 6000).")
	} else {
		fmt.Fprintf(os.Stderr, "ℹ️  Context limit: %d tokens (~%d chars). Current usage: ~%d tokens.\n",
			config.ContextLimit, config.ContextLimit*4, estimateTokens(history))
	}
	if pins := ctxPinnedList(history); pins != "" {
		fmt.Fprintf(os.Stderr, "📌 Pinned messages: %s\n", pins)
	}
}

// ctxPinnedList renders the pinned messages as "from-latest N (abs M, role)".
func ctxPinnedList(history []Message) string {
	var out []string
	for i, m := range history {
		if m.Pinned {
			out = append(out, fmt.Sprintf("from-latest %d (abs %d, %s)", len(history)-1-i, i, m.Role))
		}
	}
	return strings.Join(out, ", ")
}

func ctxPrintUsage() {
	fmt.Fprintln(os.Stderr, "Usage: /ctx [cmd]")
	fmt.Fprintln(os.Stderr, "  /ctx                     show the context limit and current usage")
	fmt.Fprintln(os.Stderr, "  /ctx <N>|off             set the context token limit (min 500) or disable it")
	fmt.Fprintln(os.Stderr, "  /ctx sum                 print the per-message context summary table")
	fmt.Fprintln(os.Stderr, "  /ctx pin [idx]           pin a message so it survives auto compression")
	fmt.Fprintln(os.Stderr, "  /ctx unpin [idx]         unpin one message; no idx unpins everything")
	fmt.Fprintln(os.Stderr, "  /ctx search <go-regex>   search the conversation and list matching messages")
	fmt.Fprintln(os.Stderr, "  /ctx view [idx]          print one message in full")
	fmt.Fprintln(os.Stderr, "  /ctx delete <idx>        delete a message")
	fmt.Fprintln(os.Stderr, "  /ctx edit [idx]          edit a message in $EDITOR and save it")
	fmt.Fprintln(os.Stderr, "  idx counts from the newest message: 0 = last, 1 = second to last, … (-1 = first)")
}

// ctxResolveIdx maps a "from the latest" index to an absolute index in msgs.
// 0 = last message, 1 = second to last; negatives count from the start
// (-1 = oldest, -len = first message, matching /trimctx). ok is false when
// out of range.
func ctxResolveIdx(msgs []Message, idx int) (int, bool) {
	n := len(msgs)
	var abs int
	if idx >= 0 {
		abs = n - 1 - idx
	} else {
		// -1 = oldest (n-1), -n = first (0); same as /trimctx. Written
		// via subtraction to keep the intent unambiguous.
		abs = (n - 1) - (-idx - 1)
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

// ctxPinCommand handles "/ctx pin [idx]" and "/ctx unpin [idx]".
func ctxPinCommand(sub, args string, history *[]Message, nonInteractive bool) {
	if args == "" {
		if sub == "pin" {
			args = "0" // no idx: pin the newest message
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
		fmt.Fprintln(os.Stderr, "❌ Index must be an integer (0 = newest message).")
		return
	}
	abs, ok := ctxResolveIdx(*history, idx)
	if !ok {
		fmt.Fprintf(os.Stderr, "❌ Index %d out of range (conversation has %d messages).\n", idx, len(*history))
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
	fmt.Fprintf(os.Stderr, "✅ %s message from-latest %d (abs %d, %s): %s\n",
		verb, idx, abs, (*history)[abs].Role, ctxPreview((*history)[abs]))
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
		abs, idx int
		m        Message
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
			hits = append(hits, hit{abs: i, idx: len(history) - 1 - i, m: m})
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
		fmt.Fprintf(os.Stderr, "  %s from-latest %-3d abs %-3d %-9s %s\n",
			pin, h.idx, h.abs, h.m.Role, ctxPreview(h.m))
	}
}

// ctxViewCommand handles "/ctx view [idx]": print one message in full.
func ctxViewCommand(args string, history []Message) {
	idx := 0
	if args != "" {
		n, err := strconv.Atoi(args)
		if err != nil {
			fmt.Fprintln(os.Stderr, "❌ Index must be an integer (0 = newest message).")
			return
		}
		idx = n
	}
	abs, ok := ctxResolveIdx(history, idx)
	if !ok {
		fmt.Fprintf(os.Stderr, "❌ Index %d out of range (conversation has %d messages).\n", idx, len(history))
		return
	}
	m := history[abs]
	fmt.Fprintf(os.Stderr, "👁️  Message from-latest %d (abs %d):\n", idx, abs)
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
		fmt.Fprintln(os.Stderr, "Usage: /ctx delete <idx> (0 = newest message)")
		return
	}
	idx, err := strconv.Atoi(args)
	if err != nil {
		fmt.Fprintln(os.Stderr, "❌ Index must be an integer (0 = newest message).")
		return
	}
	abs, ok := ctxResolveIdx(*history, idx)
	if !ok {
		fmt.Fprintf(os.Stderr, "❌ Index %d out of range (conversation has %d messages).\n", idx, len(*history))
		return
	}
	m := (*history)[abs]
	*history = append((*history)[:abs], (*history)[abs+1:]...)
	if !nonInteractive {
		ctxPersist(*history)
	}
	fmt.Fprintf(os.Stderr, "🗑️  Deleted message from-latest %d (abs %d, %s): %s\n",
		idx, abs, m.Role, ctxPreview(m))
}

// ctxEditCommand handles "/ctx edit [idx]": open $EDITOR on the message
// (same mechanism as /edit) and save the result back into the conversation.
func ctxEditCommand(args string, history *[]Message, nonInteractive bool) {
	if args == "" {
		fmt.Fprintln(os.Stderr, "Usage: /ctx edit <idx> (0 = newest message)")
		return
	}
	idx, err := strconv.Atoi(args)
	if err != nil {
		fmt.Fprintln(os.Stderr, "❌ Index must be an integer (0 = newest message).")
		return
	}
	abs, ok := ctxResolveIdx(*history, idx)
	if !ok {
		fmt.Fprintf(os.Stderr, "❌ Index %d out of range (conversation has %d messages).\n", idx, len(*history))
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
	fmt.Fprintf(os.Stderr, "✅ Edited and saved message from-latest %d (abs %d, %s).\n",
		idx, abs, (*history)[abs].Role)
}
