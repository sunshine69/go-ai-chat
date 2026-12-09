package main

// Charset repair for the conversation sent to the LLM endpoint — REACTIVE
// variant: zero per-request overhead, repair only when the server proves the
// history is poisoned.
//
// WHY THIS EXISTS
//
// llama-server re-sends the whole conversation history on every turn, and the
// history contains the assistant's earlier tool_calls — including their raw
// `function.arguments` JSON string. The model (llama.cpp chat template) is
// not always careful about JSON grammar: at random times it emits a raw LF
// inside a string literal when the history is rendered back. llama-server
// then fails to parse the history and rejects the whole request with:
//
//	{"error":{"code":500,"message":"Failed to parse tool call arguments as
//	JSON: [json.exception.parse_error.101] parse error at line 2, column 0:
//	syntax error while parsing value - invalid string: control character
//	U+000A (LF) must be escaped to \\u000A or \\n; last read: '\"pa<U+000A>'",
//	"type":"server_error"}}
//
// The server-side sanitizer (mcp/charset.go) can never see this: it repairs
// INBOUND MCP requests, while the poison sits in the conversation history
// this package POSTs to the chat-completions endpoint. ONE polluted
// assistant turn poisons EVERY subsequent request — including the
// context-compression sub-call — so the conversation is dead until repaired.
//
// STRATEGY (as designed): askAI already has an error-classify → sanitize →
// append user nudge → continue loop for stalls/cutoffs/malformed calls.
// This class plugs into the same loop:
//
//   - streamOnce returns the raw server body with the error, tagged
//     errEndpointParse (see ai-action.go).
//   - askAI recognizes it, runs sanitizeMessagesForEndpoint over the working
//     history (raw control bytes inside tool-call argument string literals
//     become canonical escapes; content strings get the value pass), and if
//     something changed appends a "continue" user nudge and retries.
//   - If nothing changed, the error is surfaced as a terminal one — the
//     poison is not in what WE can see, and a blind nudge would just loop.
//
// Every repair logs one |CHARSET| line to stderr, same pipe-delimited format
// as the MCP server's charsetLog, so both ends grep together:
//
//	grep '|CHARSET|' aig.log
//
// Ported from mcp/charset.go (wire pass + value pass). mcp and aig are
// separate modules, so the code is duplicated rather than shared.

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"
)

// errEndpointParse tags the "server rejected our own history as unparseable
// JSON" error class. askAI reacts by sanitizing the history and nudging.
var errEndpointParse = errors.New("ENDPOINT PARSE ERROR")

// errUnsupportedToolCall tags the "server rejected the STRUCTURE of a stored
// tool call" error class — llama-server reports it as:
//
//	"Failed to parse messages: Unsupported tool call type: {...}"
//
// Same family as errEndpointParse (server cannot digest our history) but a
// different poison: a tool call whose "type" / "id" / "function.arguments"
// fields are missing or empty strings instead of the shape OpenAI/llama.cpp
// expects. The reactive fix is repairToolCallsForEndpoint (normalize the
// shape), NOT the charset value pass.
var errUnsupportedToolCall = errors.New("UNSUPPORTED TOOL CALL SHAPE")

// isEndpointParseError recognizes the llama-server family of "I could not
// parse the tool call arguments (JSON) in what you sent me" errors. Matched
// against the lowercased error string:
//
//	"Failed to parse tool call arguments as JSON: [json.exception.parse_error...]"
//
// Kept deliberately specific — a generic 500 is NOT this class, and must not
// trigger a sanitize+nudge (that would mask real server faults in a loop).
func isEndpointParseError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "failed to parse tool call arguments")
}

// isUnsupportedToolCallError recognizes llama-server's "the history contains
// a tool call I cannot digest" rejection:
//
//	"Failed to parse messages: Unsupported tool call type: {...}"
//
// Observed when a stored assistant tool call has "id":"" and "type":"" —
// llama.cpp's parser switches on the type tag and refuses an empty one.
// Deliberately narrow: only this structure-rejection class matches, never a
// generic 500. The bare "failed to parse messages" prefix is NOT enough on
// its own — llama-server uses the same prefix for other message-level parse
// failures (unknown roles, malformed tool results), which the structural
// repair cannot fix and which would then loop until the retry budget died.
// Only the "unsupported tool call type" rejection (optionally with the
// offending JSON appended) belongs to this class.
func isUnsupportedToolCallError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unsupported tool call type") ||
		strings.Contains(msg, "unsupported tool call")
}

// ---------------------------------------------------------------------------
// Stats accumulation (one log line per repair round, not one per character)
// ---------------------------------------------------------------------------

type charStats struct {
	hits map[rune]int // original character -> count
}

func newCharStats() *charStats { return &charStats{hits: map[rune]int{}} }

func (c *charStats) add(r rune) {
	if c.hits == nil {
		c.hits = map[rune]int{}
	}
	c.hits[r]++
}

func (c *charStats) total() int {
	n := 0
	for _, v := range c.hits {
		n += v
	}
	return n
}

// render turns the counts into readable, order-stable log text: "NBSP(x3)"
// style entries, comma-separated.
func (c *charStats) render() string {
	if len(c.hits) == 0 {
		return ""
	}
	keys := make([]rune, 0, len(c.hits))
	for r := range c.hits {
		keys = append(keys, r)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	parts := make([]string, 0, len(keys))
	for _, r := range keys {
		parts = append(parts, fmt.Sprintf("%s(x%d)", charName(r), c.hits[r]))
	}
	return strings.Join(parts, ",")
}

func charName(r rune) string {
	switch r {
	case '\n':
		return "LF"
	case '\r':
		return "CR"
	case '\t':
		return "TAB"
	case 0x00:
		return "NUL"
	case 0x07:
		return "BEL"
	case 0x1B:
		return "ESC"
	case 0x7F:
		return "DEL"
	case 0xA0:
		return "NBSP"
	case 0xAD:
		return "SHY"
	case 0x200B:
		return "ZWSP"
	case 0x200C:
		return "ZWNJ"
	case 0x200D:
		return "ZWJ"
	case 0x2028:
		return "LS"
	case 0x2029:
		return "PS"
	case 0x3000:
		return "IDEO-SP"
	case 0xFFFD:
		return "BAD-BYTE"
	}
	return fmt.Sprintf("U+%04X", r)
}

// ---------------------------------------------------------------------------
// Value-level pass (content strings): blanks, zero-width, separators, CRLF
// ---------------------------------------------------------------------------

func sanitizeStringValue(s string, r *charStats) string {
	if !needsCharsetScan(s) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		c := s[i]
		if c < utf8.RuneSelf {
			if c == '\r' {
				// CRLF pair or bare CR -> single LF
				if i+1 < len(s) && s[i+1] == '\n' {
					i++ // consume the LF of the pair; one LF is written below
				}
				b.WriteByte('\n')
				r.add('\r')
				i++
				continue
			}
			b.WriteByte(c)
			i++
			continue
		}
		rn, size := utf8.DecodeRuneInString(s[i:])
		written := s[i : i+size] // what lands in b; "" means "dropped"
		switch {
		case rn == utf8.RuneError && size <= 1:
			// invalid byte / truncated surrogate: drop
			r.add(0xFFFD)
			written = ""
		case isBlankSpace(rn): // unicode blanks -> U+0020
			r.add(rn)
			written = " "
		case rn == 0xAD: // soft hyphen -> removed
			r.add(rn)
			written = ""
		case rn == 0x200B || rn == 0x200C || rn == 0x2060 || rn == 0xFEFF:
			r.add(rn) // zero-width -> removed
			written = ""
		case rn == 0x200D: // ZWJ: kept inside emoji sequences, removed elsewhere
			if isWordRune(prevRune(&b)) && nextIsWordChar(s, i+size) {
				// keep
			} else {
				r.add(rn)
				written = ""
			}
		case rn == 0x2028 || rn == 0x2029: // line separators -> LF
			r.add(rn)
			written = "\n"
		case rn >= 0xD800 && rn <= 0xDFFF: // bare surrogate value
			r.add(rn)
			written = ""
		}
		if written != "" {
			b.WriteString(written)
		}
		i += size
	}
	return b.String()
}

func prevRune(b *strings.Builder) rune {
	s := b.String()
	if s == "" {
		return -1
	}
	r, _ := utf8.DecodeLastRuneInString(s)
	return r
}

func isBlankSpace(r rune) bool {
	switch r {
	case 0xA0, 0x202F, 0x205F, 0x3000:
		return true
	}
	return r >= 0x2000 && r <= 0x200A
}

func nextIsWordChar(s string, i int) bool {
	if i >= len(s) {
		return false
	}
	r, _ := utf8.DecodeRuneInString(s[i:])
	return isWordRune(r)
}

func isWordRune(r rune) bool {
	switch {
	case r >= 0xD800 && r <= 0xDFFF: // surrogate half of an emoji pair
		return true
	case r >= 0x1F000: // emoji and supplemental planes
		return true
	case r >= 0x200 && r <= 0x20FF: // combining diacriticals
		return true
	}
	return r == '_' ||
		(r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
		r > 0x7F // letters of every script
}

func needsCharsetScan(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf || s[i] == '\r' {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// Wire-level pass (tool-call arguments): escape raw control chars inside
// string literals so llama-server's strict JSON parser can read the history
// back. Structural bytes and already-escaped pairs are untouched.
// ---------------------------------------------------------------------------

func sanitizeStringLiterals(raw []byte, st *charStats) []byte {
	var out []byte
	inStr := false
	escaped := false
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		switch {
		case inStr && escaped:
			out = append(out, c)
			escaped = false
		case inStr && c == '\\':
			out = append(out, c)
			escaped = true
		case inStr && c == '"':
			out = append(out, c)
			inStr = false
		case !inStr && c == '"':
			out = append(out, c)
			inStr = true
		case inStr && c < 0x20:
			// Raw control char inside the string literal: emit its canonical
			// escape. The decoded value is identical to what the model meant;
			// only the wire form is repaired. CRLF pairs collapse to one \n.
			switch c {
			case '\r':
				if i+1 < len(raw) && raw[i+1] == '\n' {
					i++ // swallow the LF; one \n is emitted below
				}
				out = append(out, '\\', 'n')
				st.add('\r')
			case '\n':
				out = append(out, '\\', 'n')
				st.add('\n')
			case '\t':
				out = append(out, '\\', 't')
				st.add('\t')
			default:
				out = append(out, '\\', 'u', '0', '0', hexDigit(c>>4), hexDigit(c&0xF))
				st.add(rune(c))
			}
		default:
			out = append(out, c)
		}
	}
	// Unterminated string literal: the payload ends while still inside a
	// quote (a stored tool-call argument cut mid-string, or a stream that
	// stopped mid-call). Strict JSON parsers reject the whole history with
	// "missing closing quote" and the control-char pass above never sees a
	// byte to escape — so the poison survives every sanitize round and the
	// turn dies with "nothing in it was repairable". Close the literal and
	// any enclosing containers so the value parses again.
	if inStr {
		out = append(out, '"')
		st.add('"')
		depth := 0
		inStr2, escaped := false, false
		for _, c := range out {
			switch {
			case inStr2 && escaped:
				escaped = false
			case inStr2 && c == '\\':
				escaped = true
			case inStr2 && c == '"':
				inStr2 = false
			case !inStr2 && c == '"':
				inStr2 = true
			case !inStr2 && (c == '{' || c == '['):
				depth++
			case !inStr2 && (c == '}' || c == ']'):
				if depth > 0 {
					depth--
				}
			}
		}
		for depth > 0 {
			out = append(out, '}')
			depth--
		}
	}
	return out
}

func hexDigit(v byte) byte {
	if v < 10 {
		return '0' + v
	}
	return 'a' + v - 10
}

// sanitizeToolCallArguments repairs one tool call's `arguments` JSON string:
// raw 0x00-0x1F bytes inside string literals become canonical escapes, and a
// string literal left unterminated by a mid-string cut gets its closing
// quote — making the value parseable by strict JSON parsers (nlohmann/json
// in llama-server). Values that are already clean JSON are returned untouched.
func sanitizeToolCallArguments(args string, st *charStats) string {
	needsWirePass := false
	for i := 0; i < len(args); i++ {
		if args[i] < 0x20 {
			needsWirePass = true
			break
		}
	}
	// Unterminated trailing string literal (a stored argument cut mid-string
	// by context truncation): the control-char scan alone never fires, yet
	// the endpoint rejects the whole history with "missing closing quote".
	if !needsWirePass {
		inStr, escaped := false, false
		for i := 0; i < len(args); i++ {
			c := args[i]
			switch {
			case inStr && escaped:
				escaped = false
			case inStr && c == '\\':
				escaped = true
			case inStr && c == '"':
				inStr = false
			case !inStr && c == '"':
				inStr = true
			}
		}
		needsWirePass = inStr
	}
	if !needsWirePass {
		return args
	}
	before := st.total()
	fixed := sanitizeStringLiterals([]byte(args), st)
	if st.total() == before {
		return args // nothing inside a string literal; don't touch structure
	}
	return string(fixed)
}

// ---------------------------------------------------------------------------
// Structural pass: tool-call shape (id / type / arguments)
// ---------------------------------------------------------------------------

// repairToolCallShape fixes ONE tool call whose shape llama-server refuses to
// parse:
//
//   - Type == ""        → "function" (the parser switches on the type tag;
//     an empty tag is the literal "Unsupported tool call type" trigger)
//   - ID == ""          → synthetic unique id ("aigcall-<n>") so the
//     assistant tool_calls and their tool results stay pairable
//   - Arguments == ""   → "{}" (an empty arguments string is not valid JSON;
//     llama-server parses arguments even for stored turns)
//
// Returns true if the call was changed.
func repairToolCallShape(tc *ToolCall, syntheticID func() string) bool {
	changed := false
	if tc.Type == "" {
		tc.Type = "function"
		changed = true
	}
	if strings.TrimSpace(tc.ID) == "" {
		tc.ID = syntheticID()
		changed = true
	}
	if strings.TrimSpace(tc.Function.Arguments) == "" {
		tc.Function.Arguments = "{}"
		changed = true
	}
	// A stored call whose arguments string is unparseable JSON (cut mid-string
	// by context truncation, or a stream that stopped mid-call) is rejected by
	// the endpoint on every later request. Replace it with an empty object —
	// the tool result message still carries the real outcome for the model.
	var tmp interface{}
	if err := json.Unmarshal([]byte(tc.Function.Arguments), &tmp); err != nil {
		tc.Function.Arguments = "{}"
		changed = true
	}
	return changed
}

// repairToolCallsForEndpoint returns a copy of msgs in which every stored
// tool call has the canonical OpenAI shape (type="function", non-empty id,
// non-empty JSON arguments) — the form llama-server's strict message parser
// accepts. Tool-result messages get their tool_call_id backfilled from the
// preceding assistant turn so no pair is left dangling.
//
// Reactive counterpart of errUnsupportedToolCall: run only after the server
// proved the stored history was structurally rejected.
//
// The backfill counter counts only the tool results appended since the last
// assistant tool-call turn — the previous version counted every tool message
// in the whole output slice, so a second id-less tool result after any earlier
// tool result ever was mispaired (k too large → id never backfilled, or
// worse, paired with the wrong call).
func repairToolCallsForEndpoint(msgs []Message) []Message {
	n := 0
	syntheticID := func() string {
		n++
		return fmt.Sprintf("aigcall-%04d", n)
	}
	out := make([]Message, 0, len(msgs))
	// lastToolCallIDs remembers the ids of the most recent assistant
	// tool-call turn, for pairing orphaned tool results; resultsSinceLastCall
	// counts how many tool results were appended since that turn.
	var lastToolCallIDs []string
	resultsSinceLastCall := 0
	for _, m := range msgs {
		fixed := m
		if len(m.ToolCalls) > 0 {
			fixed.ToolCalls = make([]ToolCall, len(m.ToolCalls))
			copy(fixed.ToolCalls, m.ToolCalls)
			lastToolCallIDs = nil
			resultsSinceLastCall = 0
			for i := range fixed.ToolCalls {
				repairToolCallShape(&fixed.ToolCalls[i], syntheticID)
				if fixed.ToolCalls[i].ID != "" {
					lastToolCallIDs = append(lastToolCallIDs, fixed.ToolCalls[i].ID)
				}
			}
		}
		if m.Role == "tool" {
			if strings.TrimSpace(m.ToolCallID) == "" {
				// Backfill positionally: this tool result is the
				// resultsSinceLastCall-th result after the last assistant
				// tool-call turn.
				if resultsSinceLastCall < len(lastToolCallIDs) {
					fixed.ToolCallID = lastToolCallIDs[resultsSinceLastCall]
				}
				resultsSinceLastCall++
			}
		}
		out = append(out, fixed)
	}
	return out
}

// ---------------------------------------------------------------------------
// Message-level entry point
// ---------------------------------------------------------------------------

// sanitizeMessagesForEndpoint returns a copy of msgs with every string
// repaired: message content / name / tool_call_id through the value pass,
// and each tool call's arguments through the wire pass. The input slice is
// not mutated in place; the caller replaces its own working copy with the
// result.
func sanitizeMessagesForEndpoint(msgs []Message, st *charStats) []Message {
	out := make([]Message, 0, len(msgs))
	for _, m := range msgs {
		fixed := m
		if s, ok := m.Content.(string); ok {
			if fs := sanitizeStringValue(s, st); fs != s {
				fixed.Content = fs
			}
		}
		if fixed.Name != "" {
			if fs := sanitizeStringValue(fixed.Name, st); fs != fixed.Name {
				fixed.Name = fs
			}
		}
		if fixed.ToolCallID != "" {
			if fs := sanitizeStringValue(fixed.ToolCallID, st); fs != fixed.ToolCallID {
				fixed.ToolCallID = fs
			}
		}
		if len(m.ToolCalls) > 0 {
			fixed.ToolCalls = make([]ToolCall, len(m.ToolCalls))
			for i, tc := range m.ToolCalls {
				fct := tc.Function
				if args := sanitizeToolCallArguments(tc.Function.Arguments, st); args != tc.Function.Arguments {
					fct.Arguments = args
				}
				if name := sanitizeStringValue(tc.Function.Name, st); name != tc.Function.Name {
					fct.Name = name
				}
				fixed.ToolCalls[i].Function = fct
				// Index / ID / Type / ExtraContent pass through as-is.
			}
		}
		out = append(out, fixed)
	}
	return out
}

// ---------------------------------------------------------------------------
// stderr reporting — same |CHARSET| pipe format as the MCP server's charset.go
// ---------------------------------------------------------------------------

var charsetMu sync.Mutex

// charsetLog prints one |CHARSET| record when a repair round changed anything.
// Pipe-delimited fields for awk/cut:
//
//	|CHARSET|<who>|<pass>|<total>|<NAME(xN),...>
func charsetLog(who, pass string, st *charStats) {
	if st == nil || st.total() == 0 {
		return
	}
	charsetMu.Lock()
	defer charsetMu.Unlock()
	fmt.Fprintf(os.Stderr, "|CHARSET|%s|%s|%d|%s\n", who, pass, st.total(), st.render())
}
