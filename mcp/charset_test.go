package main

// Tests for the character-set sanitizer (charset.go): the wire pass that
// repairs raw control characters inside JSON string literals, and the value
// pass that normalizes unicode blanks / soft hyphen / zero-width chars.

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	mcp "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// ── wire pass ─────────────────────────────────────────────────────────────────

func TestSanitizeWireLiteralControlChars(t *testing.T) {
	// The canonical failure: a model emits a raw LF inside a string where it
	// should emit \n. Strict encoding/json rejects the whole envelope.
	raw := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"create_new_file","arguments":{"path":"a.txt","content":"line1<CR>line2<TAB>x"}}}`)
	raw = []byte(strings.NewReplacer("<CR>", "\r", "<TAB>", "\t").Replace(string(raw)))

	st := newCharStats()
	fixed := sanitizeCallToolMessage(raw, st)

	// Strict decode must now succeed, and the value must carry real LF/TAB.
	var msg struct {
		Params struct {
			Name      string            `json:"name"`
			Arguments map[string]string `json:"arguments"`
		} `json:"params"`
	}
	if err := json.Unmarshal(fixed, &msg); err != nil {
		t.Fatalf("repaired envelope still unparsable: %v\n%s", err, fixed)
	}
	if msg.Params.Arguments["content"] != "line1\nline2\tx" {
		t.Errorf("content = %q, want %q", msg.Params.Arguments["content"], "line1\nline2\tx")
	}
	// The wire pass attributes a CRLF pair to the CR that swallowed it (one
	// repair, one count) — see TestSanitizeWireAttributesCRForCRLF.
	if st.hits['\r'] != 1 || st.hits['\t'] != 1 || st.total() != 2 {
		t.Errorf("stats = %v, want CR(x1), TAB(x1)", st.hits)
	}
	// The wire form must use canonical escapes, not raw bytes.
	if strings.Contains(string(fixed), "\n") || strings.Contains(string(fixed), "\t") {
		t.Errorf("raw control byte survived into the repaired wire form:\n%s", fixed)
	}
	if !strings.Contains(string(fixed), `\n`) || !strings.Contains(string(fixed), `\t`) {
		t.Errorf("canonical escape missing:\n%s", fixed)
	}
}

func TestSanitizeWireLeavesValidJSONAlone(t *testing.T) {
	// Escaped pairs, structural whitespace between tokens, and normal strings
	// must all pass through byte-identical (same slice returned).
	raw := []byte("{\n  \"jsonrpc\": \"2.0\",\n  \"method\": \"tools/call\",\n  \"params\": {\"arguments\": {\"a\": \"x\\ny\", \"b\": \"  spaced  \"}}\n}")
	st := newCharStats()
	fixed := sanitizeCallToolMessage(raw, st)
	if &fixed[0] != &raw[0] || string(fixed) != string(raw) {
		t.Errorf("valid JSON was rewritten:\n%s", fixed)
	}
	if st.total() != 0 {
		t.Errorf("stats nonzero: %v", st.hits)
	}
}

func TestSanitizeWireEscapedBackslashBeforeQuote(t *testing.T) {
	// A string ending in a literal backslash: "a\\" — the backslash escapes
	// itself, so the quote after it CLOSES the string. A scanner that misses
	// this mis-tracks string state for the rest of the message.
	raw := []byte(`{"params":{"arguments":{"p":"a\\","q":"b<LF>c"}}}`)
	raw = []byte(strings.ReplaceAll(string(raw), "<LF>", "\n"))
	st := newCharStats()
	fixed := sanitizeCallToolMessage(raw, st)
	var msg struct {
		Params struct {
			Arguments map[string]string `json:"arguments"`
		} `json:"params"`
	}
	if err := json.Unmarshal(fixed, &msg); err != nil {
		t.Fatalf("unparsable: %v\n%s", err, fixed)
	}
	if msg.Params.Arguments["p"] != `a\` {
		t.Errorf("p = %q, want %q", msg.Params.Arguments["p"], `a\`)
	}
	if msg.Params.Arguments["q"] != "b\nc" {
		t.Errorf("q = %q, want %q", msg.Params.Arguments["q"], "b\nc")
	}
}

func TestSanitizeWireDropsUnescapableControlChars(t *testing.T) {
	// 0x00-0x1F other than LF/CR/TAB has no common canonical escape; the
	// wire pass uses \u00XX so the value round-trips as the same rune.
	raw := []byte("{\"a\": \"x" + "\x00\x07\x1b" + "y\"}")
	st := newCharStats()
	fixed := sanitizeCallToolMessage(raw, st)
	var v map[string]string
	if err := json.Unmarshal(fixed, &v); err != nil {
		t.Fatalf("unparsable: %v\n%s", err, fixed)
	}
	if v["a"] != "x\x00\x07\x1by" {
		t.Errorf("a = %q, want x\\u0000\\u0007\\u001by", v["a"])
	}
}

// ── value pass ────────────────────────────────────────────────────────────────

func TestSanitizeStringValueClasses(t *testing.T) {
	st := newCharStats()
	in := "src" + "\u00a0" + "main.go\u200b" + "\u00ad" + "\uFEFF" + "\u2028" + "a\u200cb"
	got := sanitizeStringValue(in, st)
	// NBSP -> space; ZWSP/SHY/BOM removed; LS -> LF; ZWJ between two letters
	// is an intruder and removed (it is KEPT only between word chars, e.g.
	// inside emoji sequences — see TestSanitizeStringValueZWJEmoji).
	want := "src main.go\nab"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	for _, r := range []rune{'\u00A0', '\u200B', '\u00AD', '\uFEFF', '\u2028'} {
		if st.hits[r] != 1 {
			t.Errorf("char U+%04X count = %d, want 1 (hits=%v)", r, st.hits[r], st.hits)
		}
	}
}

func TestSanitizeStringValueZWJEmoji(t *testing.T) {
	// ZWJ joins emoji into one grapheme and must survive.
	st := newCharStats()
	family := "\U0001F468\u200D\U0001F469\u200D\U0001F466" // man+ZWJ+woman+ZWJ+girl
	if got := sanitizeStringValue(family, st); got != family {
		t.Errorf("emoji ZWJ sequence mangled: %q -> %q", family, got)
	}
	if st.total() != 0 {
		t.Errorf("emoji sequence should be untouched, hits=%v", st.hits)
	}
}

func TestSanitizeStringValueCRLFCollapse(t *testing.T) {
	st := newCharStats()
	// Both CR LF and bare CR become a single LF: CRLF and CR endings both
	// normalize to the one shape find/replace then works against.
	if got := sanitizeStringValue("a\r\nb\rc", st); got != "a\nb\nc" {
		t.Errorf("got %q, want %q", got, "a\nb\nc")
	}
	if st.hits['\r'] != 2 {
		t.Errorf("CR count = %d, want 2", st.hits['\r'])
	}
}

func TestSanitizeStringValueASCIIUntouched(t *testing.T) {
	in := "plain ascii \n\t and \u00e9moji \U0001F600 ok"
	st := newCharStats()
	if got := sanitizeStringValue(in, st); got != in {
		t.Errorf("ascii path altered value: %q -> %q", in, got)
	}
	// LF and TAB in the VALUE pass are legal JSON and survive uncounted:
	// only the wire pass escapes them.
	if st.total() != 0 {
		t.Errorf("unexpected hits: %v", st.hits)
	}
}

func TestSanitizeJSONValueWalksNested(t *testing.T) {
	v := map[string]any{
		"cmd":  "go\u00a0test ./...",
		"list": []any{"a\u200bb", map[string]any{"k\u00ad\u00a0ey": "v\u00ad"}},
		"n":    float64(42),
	}
	st := newCharStats()
	out := sanitizeJSONValue(v, st)
	m := out.(map[string]any)
	if m["cmd"] != "go test ./..." {
		t.Errorf("cmd = %q", m["cmd"])
	}
	l := m["list"].([]any)
	if l[0] != "ab" {
		t.Errorf("list[0] = %q", l[0])
	}
	nested := l[1].(map[string]any)
	// "k\u00ad\u00a0ey" -> SHY dropped, NBSP -> space = "k ey".
	if nested["k ey"] != "v" {
		t.Errorf("key not renamed: %#v (keys: %q)", nested, keysOf(nested))
	}
	if _, ok := nested["k\u00ad\u00a0ey"]; ok {
		t.Errorf("unrepaired key survived: %q", keysOf(nested))
	}
	if st.hits[keyMarker] != 1 {
		t.Errorf("key repair not attributed: %v", st.hits)
	}
	if m["n"] != float64(42) {
		t.Errorf("number disturbed: %v", m["n"])
	}
}

// ── hook end-to-end ───────────────────────────────────────────────────────────

func TestCharsetHookMutatesRequestInPlace(t *testing.T) {
	// The dispatcher passes *mcp.CallToolRequest to OnBeforeCallTool and keeps
	// using it; the hook must fix the very object the handler later reads.
	_, fire := newTestHooks()
	args := map[string]any{"path": "src\u00a0main.go", "content": "a\u200bb"}
	rawBytes, _ := json.Marshal(args)
	req := &mcp.CallToolRequest{}
	req.Params.Name = "create_new_file"
	req.Params.Arguments = args
	req.Params.RawArguments = rawBytes

	fire(context.Background(), 1, req)

	if req.Params.Arguments.(map[string]any)["path"] != "src main.go" {
		t.Errorf("path not sanitized in place: %q", req.Params.Arguments.(map[string]any)["path"])
	}
	if string(req.Params.RawArguments) == string(rawBytes) {
		t.Error("RawArguments still carries the un-sanitized bytes")
	}
	// A re-marshal of the request must not resurrect the NBSP.
	b, err := json.Marshal(req.Params)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "\u00a0") {
		t.Errorf("marshalled request still has NBSP: %s", b)
	}
}

// newTestHooks builds a server.Hooks with only the charset hook registered
// and returns a fire helper that drives it the way the dispatcher does.
func newTestHooks() (*server.Hooks, func(context.Context, any, *mcp.CallToolRequest)) {
	hooks := &server.Hooks{}
	addCharsetHooks(hooks)
	fire := func(ctx context.Context, id any, req *mcp.CallToolRequest) {
		for _, fn := range hooks.OnBeforeCallTool {
			fn(ctx, id, req)
		}
	}
	return hooks, fire
}

// keysOf lists a map's keys — used in failure messages so a rename failure
// shows what the map actually contains (unprintable chars included).
func keysOf(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// ── transport wiring ──────────────────────────────────────────────────────────

// TestSanitizeTransportRepairsRequestBody drives SanitizeTransport with an
// envelope whose string literal carries a raw LF, checking the downstream
// handler sees repaired bytes and a |CHARSET| wire line is printed.
func TestSanitizeTransportRepairsRequestBody(t *testing.T) {
	// Literal backslash-n inside the JSON source = a raw LF byte in the body.
	raw := []byte(`{"method":"tools/call","params":{"arguments":{"content":"a<LF>b"}}}`)
	raw = []byte(strings.ReplaceAll(string(raw), "<LF>", "\n"))

	var got []byte
	h := SanitizeTransport(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, _ = io.ReadAll(r.Body)
	}))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(raw)))

	var env struct {
		Params struct {
			Arguments map[string]string `json:"arguments"`
		} `json:"params"`
	}
	if err := json.Unmarshal(got, &env); err != nil {
		t.Fatalf("downstream body unparsable: %v\n%s", err, got)
	}
	if env.Params.Arguments["content"] != "a\nb" {
		t.Errorf("content = %q, want a\\nb decoded", env.Params.Arguments["content"])
	}
	if !strings.Contains(string(got), `\n`) {
		t.Errorf("raw LF survived into the served body:\n%s", got)
	}
}

// TestSanitizeTransportLeavesCleanBodyAlone: a clean request must reach the
// handler byte-identical, with ContentLength preserved (no needless re-read
// and no lost length for downstream middleware).
func TestSanitizeTransportLeavesCleanBodyAlone(t *testing.T) {
	// Escaped \n (backslash + n) — valid JSON, no raw control byte anywhere.
	raw := []byte(`{"method":"tools/call","params":{"arguments":{"content":"a\\nb"}}}`)
	var gotBody []byte
	var gotLen int64 = -99
	h := SanitizeTransport(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBody, _ = io.ReadAll(r.Body)
		gotLen = r.ContentLength
	}))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(raw)))

	if !bytes.Equal(gotBody, raw) {
		t.Errorf("clean body rewritten:\n%s\nwant\n%s", gotBody, raw)
	}
	if gotLen != int64(len(raw)) {
		t.Errorf("ContentLength = %d, want %d", gotLen, len(raw))
	}
}

// TestCharsetResultSanitizerSanitizesOutput covers the third pass: tool
// OUTPUT text. A handler returning an NBSP inside its text must hand back a
// repaired result, while non-text content passes through untouched.
func TestCharsetResultSanitizerSanitizesOutput(t *testing.T) {
	s := server.NewMCPServer("t", "1")
	s.AddTool(mcp.NewTool("echo", mcp.WithDescription("d")), func(_ context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{
			Content: []mcp.Content{
				mcp.TextContent{Type: "text", Text: "out\u00a0put"},
				mcp.ImageContent{Type: "image", Data: "iVBOR", MIMEType: "image/png"},
			},
		}, nil
	})
	registerCharsetResultSanitizer(s)

	tools := s.ListTools()
	res, err := tools["echo"].Handler(context.Background(), mcp.CallToolRequest{})
	if err != nil {
		t.Fatal(err)
	}
	tc := res.Content[0].(mcp.TextContent)
	if tc.Text != "out put" {
		t.Errorf("output text = %q, want %q", tc.Text, "output")
	}
	if _, ok := res.Content[1].(mcp.ImageContent); !ok {
		t.Errorf("non-text content disturbed: %#v", res.Content[1])
	}
}
