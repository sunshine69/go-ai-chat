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
// Note the layering, because it is why this is invisible locally: `arguments`
// is a JSON *string* inside the request body, so json.Marshal escapes the raw
// LF for the OUTER layer and our own client round-trips it happily. It is the
// INNER document — the one llama-server re-parses after the chat template
// echoes the turn back — that is invalid. So the payload looks fine in every
// log and round-trip until the endpoint refuses it.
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
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"
)

// Structural repairs are counted in the same stats map as character repairs,
// under negative sentinels (no real rune is negative) so charName renders them
// as words rather than "U+XXXX".
const (
	runeStructuralString rune = -1
	runeStructuralDoc    rune = -2
	runeStructuralEscape rune = -3
)

// errEndpointParse tags the "server rejected our own history as unparseable
// JSON" error class. askAI reacts by sanitizing the history and nudging.
var errEndpointParse = errors.New("ENDPOINT PARSE ERROR")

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
	case runeStructuralString:
		return "CLOSE-STRING"
	case runeStructuralDoc:
		return "CLOSE-DOC"
	case runeStructuralEscape:
		return "FIX-ESCAPE"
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
			if c == 0x1B {
				// ANSI/terminal escape sequence: tool output is full of them
				// (coloured compiler errors, progress bars). Removing only the
				// ESC byte would leave "[31m" noise behind, so drop the whole
				// sequence.
				if next := consumeEscapeSeq(s, i); next > i+1 {
					r.add(0x1B)
					i = next
					continue
				}
				r.add(0x1B) // lone ESC: nothing to consume, drop the byte
				i++
				continue
			}
			if (c < 0x20 && c != '\n' && c != '\t') || c == 0x7F {
				// Remaining C0 controls and DEL: never meaningful in chat
				// content, and exactly the bytes a strict JSON string parser
				// rejects. Drop them (NUL from a binary file read is the
				// common case).
				r.add(rune(c))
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

// needsCharsetScan is the zero-overhead gate: a string made only of printable
// ASCII and \n / \t needs no work, and that is the overwhelming majority of
// traffic. Everything else (any non-ASCII rune, CR, ESC, NUL, DEL, other C0
// controls) goes through the full pass.
func needsCharsetScan(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= utf8.RuneSelf || c == '\r' || c == 0x7F {
			return true
		}
		if c < 0x20 && c != '\n' && c != '\t' {
			return true
		}
	}
	return false
}

// consumeEscapeSeq returns the index just past a terminal escape sequence
// starting at s[i] == 0x1B. It understands CSI (ESC [ … final byte 0x40-0x7E),
// OSC (ESC ] … BEL or ST) and the two-byte Fe escapes (ESC X). Returns i+1 for
// anything it cannot classify, i.e. drop just the ESC byte.
func consumeEscapeSeq(s string, i int) int {
	if i+1 >= len(s) {
		return i + 1
	}
	switch s[i+1] {
	case '[': // CSI: parameter/intermediate bytes, then one final byte
		j := i + 2
		for j < len(s) {
			c := s[j]
			if c >= 0x40 && c <= 0x7E { // final byte
				return j + 1
			}
			if c < 0x20 || c == 0x7F { // broken sequence
				return j
			}
			j++
		}
		return j
	case ']': // OSC: terminated by BEL or ESC \
		for j := i + 2; j < len(s); j++ {
			if s[j] == 0x07 {
				return j + 1
			}
			if s[j] == 0x1B && j+1 < len(s) && s[j+1] == '\\' {
				return j + 2
			}
		}
		return len(s)
	default: // ESC + single char (Fe escape): two bytes
		return i + 2
	}
}

// ---------------------------------------------------------------------------
// repairTruncatedJSON closes an unterminated string literal and balances
// brackets so a structurally truncated document (the compressor used to cut
// arguments at raw byte offsets) can be re-parsed. The escaping pass alone
// cannot do this: escaping an LF inside a literal that was never closed still
// yields "unexpected end of input".
func repairTruncatedJSON(raw []byte, st *charStats) []byte {
	out := raw
	if last, inStr := scanJSONState(raw); inStr {
		if last == '\\' { // dangling escape at the cut point
			out = append(append([]byte(nil), out[:len(out)-1]...), 'n')
			st.add(runeStructuralEscape)
		}
		out = append(out, '"')
		st.add(runeStructuralString)
		if bal := jsonBracketBalance(out); bal > 0 {
			out = append(out, []byte(strings.Repeat("]", bal))...)
		} else if bal < 0 {
			out = append([]byte(strings.Repeat("[", -bal)), out...)
		}
		out = append(out, '}')
		st.add(runeStructuralDoc)
	}
	return out
}

// scanJSONState returns the last byte of raw and whether a string literal is
// open at the end of the input.
func scanJSONState(raw []byte) (last byte, openString bool) {
	inStr, escaped := false, false
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		last = c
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
	return last, inStr
}

// jsonBracketBalance counts unclosed '[' minus unclosed ']', ignoring brackets
// inside string literals.
func jsonBracketBalance(raw []byte) int {
	bal, inStr, escaped := 0, false, false
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		switch {
		case inStr && escaped:
			escaped = false
		case inStr && c == '\\':
			escaped = true
		case inStr && c == '"':
			inStr = false
		case !inStr && c == '"':
			inStr = true
		case !inStr && c == '[':
			bal++
		case !inStr && c == ']':
			bal--
		}
	}
	return bal
}

// ---------------------------------------------------------------------------
// Wire-level pass (tool-call arguments): escape raw control chars inside
// string literals so llama-server's strict JSON parser can read the history
// back. Structural bytes and already-escaped pairs are untouched. Control
// bytes OUTSIDE a string literal are dropped — they are never valid JSON
// whitespace and a strict parser rejects them outright.
// ---------------------------------------------------------------------------

func sanitizeStringLiterals(raw []byte, st *charStats) []byte {
	var out []byte
	inStr := false
	escaped := false
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		switch {
		case inStr && escaped:
			// A control byte directly after a backslash is a BROKEN escape
			// (`\` + raw LF), not an escaped pair — that is what a byte-offset
			// truncation leaves behind. Passing it through verbatim keeps the
			// document unparseable, so repair it: drop the dangling backslash
			// and emit the canonical escape for the control byte.
			if c < 0x20 {
				if n := len(out); n > 0 && out[n-1] == '\\' {
					out = out[:n-1] // drop the dangling backslash
				}
				out = appendControlEscape(out, c, st)
			} else {
				out = append(out, c)
			}
			escaped = false
		case !inStr && c < 0x20:
			// Control bytes outside a string literal are never valid JSON
			// whitespace; a strict parser rejects them. Drop them.
			st.add(rune(c))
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
			if c == '\r' && i+1 < len(raw) && raw[i+1] == '\n' {
				i++ // swallow the LF; one \n is emitted below
			}
			out = appendControlEscape(out, c, st)
		default:
			out = append(out, c)
		}
	}
	return out
}

// appendControlEscape emits the canonical JSON escape for a raw control byte
// and records the hit. CRLF collapsing is handled by the caller (it needs the
// lookahead).
func appendControlEscape(out []byte, c byte, st *charStats) []byte {
	switch c {
	case '\r', '\n':
		st.add(rune(c))
		return append(out, '\\', 'n')
	case '\t':
		st.add('\t')
		return append(out, '\\', 't')
	default:
		st.add(rune(c))
		return append(out, '\\', 'u', '0', '0', hexDigit(c>>4), hexDigit(c&0xF))
	}
}

func hexDigit(v byte) byte {
	if v < 10 {
		return '0' + v
	}
	return 'a' + v - 10
}

// sanitizeToolCallArguments repairs one tool call's `arguments` JSON string:
// raw 0x00-0x1F bytes inside string literals become canonical escapes, making
// the value parseable by strict JSON parsers (nlohmann/json in llama-server).
// Values without raw control bytes are returned untouched.
//
// Must stay IDEMPOTENT: askAI's retry path can call this repeatedly over the
// same history, and a sanitizer that re-encodes an already-valid document
// stacks escape layers onto it (turning {"a":"b"} into "{\"a\":\"b\"}" — a
// JSON *string*, not an object) and permanently shreds the saved context.
// Guard: an input that already parses is returned untouched.
func sanitizeToolCallArguments(args string, st *charStats) string {
	if json.Valid([]byte(args)) {
		return args // already parseable — nothing to repair, never re-encode
	}
	fixed := sanitizeStringLiterals([]byte(args), st)
	if !bytes.Equal(fixed, []byte(args)) {
		if json.Valid(fixed) {
			return string(fixed)
		}
	}
	// The escaping pass was not enough: the document is structurally broken,
	// not merely mis-escaped (an unterminated literal whose tail was chopped
	// off). Close it so the retry can parse it.
	repaired := repairTruncatedJSON(fixed, st)
	if json.Valid(repaired) {
		return string(repaired)
	}
	if bytes.Equal(fixed, []byte(args)) {
		return args // nothing inside a string literal; don't touch structure
	}
	return string(fixed)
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
			// Copy the whole slice first: the loop below only touches the two
			// string fields. Assigning into a fresh slice without copying first
			// silently zeroed ID/Type/Index, and a tool_call with an empty ID
			// can never be matched to its tool result again — the endpoint
			// rejects such a history outright ("tool_call_id not found"), which
			// is a second, self-inflicted poisoning path.
			fixed.ToolCalls = append([]ToolCall(nil), m.ToolCalls...)
			for i, tc := range m.ToolCalls {
				if args := sanitizeToolCallArguments(tc.Function.Arguments, st); args != tc.Function.Arguments {
					fixed.ToolCalls[i].Function.Arguments = args
				}
				if name := sanitizeStringValue(tc.Function.Name, st); name != tc.Function.Name {
					fixed.ToolCalls[i].Function.Name = name
				}
				// Index / ID / Type / ExtraContent pass through untouched.
			}
		}

		out = append(out, fixed)
	}
	return out
}

// Deliberately NOT applied to user-role messages. User content is a plain
// string field: json.Marshal escapes it for the OUTER request layer and the
// endpoint never re-parses it. The poison this file fixes is specific to
// ToolCalls[].Function.Arguments, which is a JSON document *inside* a JSON
// string and therefore gets decoded twice — the inner decode is the one
// llama-server's strict parser refuses. Adding value-level sanitizing to user
// text would mangle paste content (ANSI, tabs, CRLF from terminals) for zero
// protocol benefit. If a user pastes hostile bytes, that is their problem,
// not the transport's.
//
// sanitizeCapturedMessage runs both passes over one message as it is captured
// into the history. askAI's endpoint-rejection handler only sanitizes *after*
// llama-server has already refused the payload, which costs a wasted request
// per poisoned turn — and one polluted turn keeps failing every later request.
// Cleaning at capture is cheap (both passes short-circuit on clean strings)
// and is the only place the poison can be removed BEFORE it is written to the
// context file, where it otherwise survives across sessions.
func sanitizeCapturedMessage(m Message) Message {
	st := newCharStats()
	out := sanitizeMessagesForEndpoint([]Message{m}, st)
	charsetLog("capture", "message", st)
	return out[0]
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
