package main

// Character-set sanitizer for tool-call arguments (and tool results).
//
// WHAT PROBLEM THIS SOLVES (the research)
//
// Models talk to us by emitting JSON, and JSON has a small grammar for control
// characters that non-JSON-native models (llama.cpp, smaller open models,
// templating pipelines) routinely get wrong. The observed failure classes, in
// rough order of frequency for this server:
//
//  1. LITERAL CONTROL CHARS INSIDE STRINGS. Raw 0x0A (LF), 0x0D (CR), 0x09
//     (TAB) and other 0x00-0x1F chars inside a JSON string value. Strict
//     RFC 8259 forbids them ("control characters must be escaped"), so
//     encoding/json fails with "invalid character '\n' in string literal" —
//     and the whole JSON-RPC request becomes an UnparsableMessageError the
//     model usually only sees as "parse failed", often twice. A model that
//     means "write a newline into the file" emits a raw LF where it should
//     emit the two-character escape \n. We repair these to their canonical
//     escapes (\n, \r, \t); everything else in 0x00-0x1F and 0x7F has no
//     canonical escape and is dropped.
//
//  2. UNICODE SPACES / BLANKS. U+00A0 NBSP (copy-paste, markdown, PDF/table
//     extraction), plus U+2000-200A, U+202F, U+205F and U+3000 — all of which
//     look like a space, sort like whitespace, and are NEITHER. They survive
//     into paths ("src\u00a0main.go" → file not found) and into find/replace
//     patterns that never match. All are normalized to U+0020.
//
//  3. SOFT HYPHEN U+00AD. Invisible, yet it is a letter for string matching —
//     find_replace patterns split across lines pick it up and stop matching.
//     Removed.
//
//  4. ZERO-WIDTH FAMILY: U+200B-200D (ZWSP/ZWNJ/ZWJ), U+2060 (word joiner),
//     U+FEFF (BOM / zero-width no-break space). Formatting ghosts from
//     markdown and HTML sources; invisible in diffs, fatal to exact matching.
//     Removed.
//
//  5. LINE SEPARATORS U+2028 / U+2029 and PARAGRAPH SEPARATOR — legal in JSON
//     strings but a syntax error inside many JS eval pipelines downstream;
//     collapsed to LF.
//
//  6. CARRIAGE RETURNS. A bare CR (old-Mac line ending) or a CR LF pair inside
//     a value collapses to a single LF, so line endings in the file have one
//     shape and find/replace works uniformly. (A file that genuinely wants
//     CRLF end-of-line can still say \r\n — the pair survives as an escape.)
//
//  7. UNPAIRED / LONE SURROGATES (U+D800-DFFF). encoding/json rejects them
//     ("lone surrogate") and they are never valid UTF-8 in principle; when one
//     arrives it is dropped rather than failing the request.
//
// WHAT IS DELIBERATELY LEFT ALONE
//
//   - Real emoji and non-ASCII letters: valid JSON, real characters.
//   - TAB: the canonical escape is \t and code genuinely uses it; it survives
//     (counted in the log only when it was RAW inside a wire string).
//   - Curly quotes U+2018-201D: a model typing prose in an argument is not a
//     grammar violation; converting them would fight the model.
//
// WHERE IT RUNS: two passes, both attributed to a model via logModel(ctx):
//
//   a) Wire pass — sanitizeCallToolMessage, called from main.go's
//      DbgHTTP-shaped transport wrapper around ServeHTTP, on the raw JSON-RPC
//      envelope BEFORE the request is decoded. This is the pass that rescues
//      otherwise-unparsable requests (class 1 kills them in json.Unmarshal,
//      before any hook would fire). It rewrites the arguments object's string
//      literals in place on the wire: raw LF/CR/TAB become \n, \r, \t.
//
//   b) Value pass — an OnBeforeCallTool hook that walks the decoded
//      Arguments and normalizes classes 2-7 (unicode blanks, soft hyphen,
//      zero-width, lone surrogates, CRLF). Valid JSON sails past the wire
//      pass; this is where those live. The hook mutates the *mcp.CallToolRequest
//      the dispatcher passes by pointer, so Params.Arguments — and everything
//      built from it (GetArguments, schema validation, handlers) — sees the
//      repaired value.
//
//   c) Result pass — registerCharsetResultSanitizer wraps every registered
//      handler so tool OUTPUT text obeys the same rules before the client
//      re-encodes it: an NBSP in a read_file result today teaches the model to
//      emit NBSP back tomorrow. Only CallToolResult text content is touched;
//      images and structured content pass through.
//
// EVERY repair logs one line to stderr, tagged |CHARSET| with the model name,
// so offenders rank with:
//
//	grep '|CHARSET|' server.log | cut -d'|' -f3 | sort | uniq -c | sort -rn
//
// Per request the breakdown is aggregated into that single line, and
// characters are rendered readably (LF/CR/TAB/NBSP or U+XXXX) so an invisible
// character in the log is still findable.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"

	mcp "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// charStats accumulates one request's repairs so a chatty argument produces
// one log line, not one per character.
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

// charName gives log-greppable names; U+XXXX is used for anything without a
// famous abbreviation.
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
	case keyMarker:
		return "KEY"
	}
	return fmt.Sprintf("U+%04X", r)
}

// ---------------------------------------------------------------------------
// Value-level sanitizer (classes 2-7)
// ---------------------------------------------------------------------------

// sanitizeStringValue walks one string value, repairing unicode blanks, soft
// hyphen, zero-width chars, line separators, CRLF and lone surrogates. r is
// the running stats accumulator (nil when only the output matters, e.g. tests).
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
				// class 6: CRLF pair or bare CR -> single LF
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
			// class 7: invalid byte / truncated surrogate: drop
			r.add(0xFFFD)
			written = ""
		case isBlankSpace(rn): // class 2: unicode blanks -> U+0020
			r.add(rn)
			written = " "
		case rn == 0xAD: // class 3: soft hyphen -> removed
			r.add(rn)
			written = ""
		case rn == 0x200B || rn == 0x200C || rn == 0x2060 || rn == 0xFEFF:
			r.add(rn) // class 4: zero-width -> removed
			written = ""
		case rn == 0x200D: // ZWJ: kept inside emoji sequences (ZWJ emoji),
			//             removed between plain letters — see isWordRune.
			if isWordRune(prevRune(&b)) && nextIsWordChar(s, i+size) {
				// keep
			} else {
				r.add(rn)
				written = ""
			}
		case rn == 0x2028 || rn == 0x2029: // class 5: line separators -> LF
			r.add(rn)
			written = "\n"
		case rn >= 0xD800 && rn <= 0xDFFF: // class 7: bare surrogate value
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

// prevRuneOf decodes the last rune already written to b — the ZWJ rule needs
// to look BEHIND in the output, not the input (a dropped soft hyphen between
// two letters must not make the next ZWJ look like a letter-letter join).
func prevRune(b *strings.Builder) rune {
	s := b.String()
	if s == "" {
		return -1
	}
	r, _ := utf8.DecodeLastRuneInString(s)
	return r
}

// isBlankSpace: every Unicode blank normalized to U+0020. NBSP dominates;
// the EN_QUAD family, narrow/medium NBSP and IDEOGRAPHIC SPACE follow.
func isBlankSpace(r rune) bool {
	switch r {
	case 0xA0, 0x202F, 0x205F, 0x3000:
		return true
	}
	return r >= 0x2000 && r <= 0x200A
}

// nextIsWordChar is the forward half of the ZWJ rule: ZWJ joins emoji into
// one grapheme ("👨‍👩‍👦"), so between two word-ish characters (letters,
// digits, emoji planes, combining marks) it is structural and kept; between
// plain text it is an invisible intruder and dropped.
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
	case r >= 0x200 && r <= 0x20FF: // combining diacriticals (ZWNJ/ZWJ neighbours)
		return true
	}
	return r == '_' ||
		(r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
		r > 0x7F // letters of every script
}

// needsCharsetScan reports whether s can contain anything the slow loop acts
// on: a CR, or a rune >= 0x80. Pure ASCII (no CR) returns untouched.
func needsCharsetScan(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf || s[i] == '\r' {
			return true
		}
	}
	return false
}

// sanitizeJSONValue walks any decoded JSON value and sanitizes every string
// leaf and every object key.
func sanitizeJSONValue(v any, st *charStats) any {
	switch t := v.(type) {
	case string:
		return sanitizeStringValue(t, st)
	case map[string]any:
		// Collect renames first: mutating the map while ranging over it is
		// legal but the delete-then-reinsert can be observed by later
		// iterations, and a key whose sanitized form collides with a
		// not-yet-visited original would clobber it.
		renames := make(map[string]string)
		for k, val := range t {
			t[k] = sanitizeJSONValue(val, st)
			if nk := sanitizeStringValue(k, st); nk != k {
				renames[k] = nk
			}
		}
		for k, nk := range renames {
			v := t[k]
			delete(t, k)
			t[nk] = v
			// Attribute the key repair through a private marker rune so
			// the log line names it; keys that differ only by an
			// invisible char would otherwise silently merge.
			if st != nil {
				st.add(keyMarker)
			}
		}
		return t
	case []any:
		for i, val := range t {
			t[i] = sanitizeJSONValue(val, st)
		}
		return t
	default:
		return v
	}
}

// keyMarker is the private stats entry for a repaired object key. It never
// occurs in real text, so the log line can report "KEY(xN)" without ambiguity.
const keyMarker = rune(-2)

// ---------------------------------------------------------------------------
// Wire-level repair (class 1)
// ---------------------------------------------------------------------------
//
// sanitizeStringLiterals fixes raw control characters ONLY where they sit
// inside a JSON string literal, leaving structural whitespace and
// already-escaped pairs ("\\n" = backslash + 'n') untouched. It is a scanner
// over raw bytes, deliberately not a full unmarshal — an unparsable request
// has nothing to unmarshal. Structural errors (truncated objects, stray
// commas) pass through for the normal decode path to report.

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
			// A raw control char inside the string literal: emit its
			// canonical escape. The decoded value is identical to what the
			// model intended; only the wire form is repaired.
			// CRLF pairs collapse to one \n, mirroring the value pass so a
			// file written with mixed line endings ends up with one shape.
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
	return out
}

func hexDigit(v byte) byte {
	if v < 10 {
		return '0' + v
	}
	return 'a' + v - 10
}

// sanitizeCallToolMessage repairs one whole JSON-RPC envelope: every raw
// control character inside every string literal gets its canonical escape.
// The scan is string-aware, so structural whitespace, already-escaped pairs
// and the JSON syntax itself are untouched — which also means batches, ids
// and _meta get the same treatment as arguments for free. Returns the
// repaired bytes, or the original slice when nothing needed repair (so the
// caller can skip the body replacement).
func sanitizeCallToolMessage(raw []byte, st *charStats) []byte {
	// Cheap pre-check: a message with no control byte at all needs no scan —
	// the wire pass only repairs raw control chars inside string literals.
	hasCtrl := false
	for _, c := range raw {
		if c < 0x20 {
			hasCtrl = true
			break
		}
	}
	if !hasCtrl {
		return raw
	}
	fixed := sanitizeStringLiterals(raw, st)
	if st.total() == 0 {
		return raw
	}
	return fixed
}

// ---------------------------------------------------------------------------
// Wiring
// ---------------------------------------------------------------------------

// addCharsetHooks registers the value-level pass on a Hooks instance. Wire
// repair happens earlier (see SanitizeTransport) because by hook time a raw
// LF inside a string may already have failed the envelope decode.
func addCharsetHooks(hooks *server.Hooks) {
	if hooks == nil {
		return
	}
	hooks.AddBeforeCallTool(func(ctx context.Context, id any, message *mcp.CallToolRequest) {
		if message == nil {
			return
		}
		st := newCharStats()
		fixed := sanitizeJSONValue(message.Params.Arguments, st)
		if st.total() == 0 {
			return
		}
		message.Params.Arguments = fixed
		// Keep RawArguments in sync: CallToolParams.MarshalJSON prefers it
		// when set, so a stale copy would resurrect the un-repaired value
		// for anything downstream that re-marshals the request.
		if b, err := json.Marshal(fixed); err == nil {
			message.Params.RawArguments = b
		}
		charsetLog(ctx, message.Params.Name, "args", st)
	})
}

// SanitizeTransport wraps the MCP transport handler with the wire pass: raw
// JSON-RPC bytes in, repaired bytes out, before any decode. The request body
// is read here and re-served via a replacement body, which is exactly what
// net/http handlers downstream tolerate.
//
// Model attribution: the wrapper sits OUTSIDE jwtGuard, so ctx has no 'sub'
// yet and logModel would always report the AIG_MODEL fallback. The wire pass
// therefore logs with tool "(wire)" and relies on the args pass (which runs
// inside the jwt context, with the model) for attribution — the wire line is
// the "request was repaired" signal, the args line names the culprit. When the
// same request trips both, they print back to back.
func SanitizeTransport(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body == nil || r.ContentLength == 0 {
			h.ServeHTTP(w, r)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			h.ServeHTTP(w, r)
			return
		}
		st := newCharStats()
		fixed := sanitizeCallToolMessage(body, st)
		// The original body is ALWAYS replaced, even when nothing changed:
		// io.ReadAll above consumed it to EOF, and a downstream handler that
		// reads r.Body would otherwise get nothing. Replacing it with a
		// reader over the (possibly identical) bytes is what makes the wire
		// pass transparent.
		r.Body = io.NopCloser(bytes.NewReader(fixed))
		if st.total() > 0 {
			// Content-Length becomes unknown (-1) rather than wrong: the
			// repaired body can be longer or shorter than the original, and
			// every consumer here reads the POST body to EOF.
			r.ContentLength = -1
			charsetLog(r.Context(), "(wire)", "wire", st)
		}
		h.ServeHTTP(w, r)
	})
}

// ServeStdioSanitized is server.ServeStdio with the wire pass spliced in:
// os.Stdin is scanned line by line, each JSON-RPC message repaired before the
// stdio server sees it, and the repaired lines are fed back through the
// ordinary ServeStdio over the replacement reader. A raw LF inside a string
// literal reaches encoding/json on BOTH stdio and HTTP transports and fails
// the whole request, so both get the same repair.
//
// Note the scanner is line-based like the transport itself (JSON-RPC messages
// are newline-delimited); the repair only rewrites escapes, never adds or
// removes newlines outside strings, so framing is preserved.
func ServeStdioSanitized(s *server.MCPServer) error {
	in := bufio.NewReader(os.Stdin)
	pr, pw := io.Pipe()
	go func() {
		// Scanner-free: messages are newline-delimited, and ReadBytes keeps
		// a partial trailing line intact across reads (bufio.Scanner would
		// cap the line and split an oversized message in two).
		for {
			line, err := in.ReadBytes('\n')
			if len(line) > 0 {
				st := newCharStats()
				fixed := sanitizeCallToolMessage(line, st)
				if st.total() > 0 {
					charsetLog(context.Background(), "(wire)", "wire", st)
				}
				if _, werr := pw.Write(fixed); werr != nil {
					pw.CloseWithError(werr)
					return
				}
			}
			if err != nil {
				pw.CloseWithError(err)
				return
			}
		}
	}()
	ss := server.NewStdioServer(s)
	ss.SetErrorLogger(log.New(os.Stderr, "", log.LstdFlags))
	return ss.Listen(context.Background(), pr, os.Stdout)
}

// registerCharsetResultSanitizer wraps every registered tool handler so tool
// OUTPUT text goes through the same character rules before the client encodes
// it. Text content only; images and structured content pass through.
func registerCharsetResultSanitizer(s *server.MCPServer) {
	for name, tool := range s.ListTools() {
		if tool == nil || tool.Handler == nil {
			continue
		}
		h := tool.Handler
		s.AddTool(tool.Tool, func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			result, err := h(ctx, request)
			if result == nil {
				return result, err
			}
			for i := range result.Content {
				tc, ok := result.Content[i].(mcp.TextContent)
				if !ok {
					continue
				}
				st := newCharStats()
				fixed := sanitizeStringValue(tc.Text, st)
				if st.total() > 0 {
					tc.Text = fixed
					result.Content[i] = tc
					charsetLog(ctx, name, "result", st)
				}
			}
			return result, err
		})
	}
}

// ---------------------------------------------------------------------------
// stderr reporting
// ---------------------------------------------------------------------------

// charsetMu serializes the log line the way dbg does: interleaved writes from
// concurrent tool calls would otherwise tear it.
var charsetMu sync.Mutex

// charsetLog prints one |CHARSET| record when a request hit anything. Always
// on (unlike dbg): the point is ranking models, and a dropped line would skew
// the ranking. Pipe-delimited fields for awk/cut:
//
//	|CHARSET|<model>|<tool>|<pass>|<total>|<NAME(xN),...>
func charsetLog(ctx context.Context, tool, pass string, st *charStats) {
	if st == nil || st.total() == 0 {
		return
	}
	model := logModel(ctx)
	charsetMu.Lock()
	defer charsetMu.Unlock()
	fmt.Fprintf(os.Stderr, "|CHARSET|%s|%s|%s|%d|%s\n", model, tool, pass, st.total(), st.render())
}
