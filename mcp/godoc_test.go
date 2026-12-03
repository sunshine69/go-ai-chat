package main

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strings"
	"testing"

	"github.com/PuerkitoBio/goquery"
)

// Regression tests for the three Go documentation tools, written against the
// failures recorded in ../AI-Bench/go-tools-test.md:
//
//  1. search_godoc returned "No results found" for every query.
//  2. section:"constants" reported "No documentation found" (false negative).
//  3. package dumps had no per-symbol headings, so text_toc/text_section could
//     not navigate a 100 KB dump.
//  4. a bad import path returned a stub dump instead of an error.
//
// search_godoc fetches with plain HTTP, so it is tested against a saved page
// (testdata/godoc_search.html). The browser-backed tools are covered by
// assertions on the captured markup plus live tests gated on RUN_NETWORK_TESTS=1.

func fixtureDoc(t *testing.T, name string) *goquery.Document {
	t.Helper()
	raw, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(string(raw)))
	if err != nil {
		t.Fatalf("parse fixture %s: %v", name, err)
	}
	return doc
}

// ── search_godoc ──────────────────────────────────────────────────────────────

func TestParseSearchHTMLLiveMarkup(t *testing.T) {
	doc := fixtureDoc(t, "godoc_search.html")
	entries := parseSearchHTML(doc, 25)

	wantPaths := []string{
		"gorm.io/driver/sqlite",
		"modernc.org/sqlite",
		"github.com/glebarez/sqlite",
		"gorm.io/datatypes",
		"github.com/glebarez/go-sqlite",
		"github.com/uptrace/bun",
	}
	if len(entries) != len(wantPaths) {
		t.Fatalf("got %d entries, want %d", len(entries), len(wantPaths))
	}
	for i, e := range entries {
		if e.Path != wantPaths[i] {
			t.Errorf("entry %d: path = %q, want %q", i, e.Path, wantPaths[i])
		}
		if e.Name == "" {
			t.Errorf("entry %d: empty name (title extraction failed)", i)
		}
		// The "(import path)" chip is rendered inside the title anchor.
		if strings.Contains(e.Name, "(import path)") {
			t.Errorf("entry %d: name %q still carries the import-path suffix", i, e.Name)
		}
	}
	// Only some snippets carry a synopsis on pkg.go.dev; at least one must parse.
	withSynopsis := 0
	for _, e := range entries {
		if e.Synopsis != "" {
			withSynopsis++
		}
	}
	if withSynopsis == 0 {
		t.Error("synopsis not extracted from any snippet")
	}
	// Versioned search results keep the @version suffix: it is part of the path.
	if strings.Contains(entries[5].Path, "?") {
		t.Errorf("query string leaked into import path: %q", entries[5].Path)
	}
}

func TestParseSearchHTTMLimit(t *testing.T) {
	doc := fixtureDoc(t, "godoc_search.html")
	if got := parseSearchHTML(doc, 2); len(got) != 2 {
		t.Errorf("limit=2 returned %d entries", len(got))
	}
	if got := parseSearchHTML(doc, 0); len(got) != 0 {
		t.Errorf("limit=0 returned %d entries", len(got))
	}
	if got := parseSearchHTML(fixtureDoc(t, "godoc_search.html"), 100); len(got) != 6 {
		t.Errorf("limit above the page size returned %d entries", len(got))
	}
}

func TestParseSearchHTMLNoResults(t *testing.T) {
	empty, err := goquery.NewDocumentFromReader(strings.NewReader(`<html><body><div class="SearchResults"><p>No results found.</p></div></body></html>`))
	if err != nil {
		t.Fatal(err)
	}
	entries := parseSearchHTML(empty, 10)
	if len(entries) != 0 {
		t.Errorf("expected no entries, got %d", len(entries))
	}
	if got := renderSearchResults("json", entries, 10); !strings.Contains(got, "No results found") {
		t.Errorf("empty search rendered %q", got)
	}
}

func TestRenderSearchResults(t *testing.T) {
	entries := []searchEntry{
		{Name: "sqlite", Path: "modernc.org/sqlite", Synopsis: "Pure Go SQLite driver."},
		{Name: "", Path: "example.com/x", Synopsis: ""},
	}
	out := renderSearchResults("sqlite", entries, 2)
	if !strings.Contains(out, "- **sqlite** (`modernc.org/sqlite`)") {
		t.Errorf("missing entry line:\n%s", out)
	}
	if !strings.Contains(out, "Pure Go SQLite driver.") {
		t.Errorf("missing synopsis:\n%s", out)
	}
	// At the limit the tool must say the list was truncated.
	if !strings.Contains(out, "Truncated at 2") {
		t.Errorf("missing truncation note:\n%s", out)
	}
	if strings.Contains(out, "- **`") {
		t.Errorf("empty name rendered as an empty bold:\n%s", out)
	}
	if out2 := renderSearchResults("sqlite", entries[:1], 10); strings.Contains(out2, "Truncated") {
		t.Errorf("truncation note emitted below the limit:\n%s", out2)
	}
}

// ── fetch_godoc_package ───────────────────────────────────────────────────────

// The selectors the browser script relies on. If pkg.go.dev renames a class the
// live test catches it, but this assertion documents the contract cheaply and
// offline.
func TestPackagePageSelectorContract(t *testing.T) {
	doc := fixtureDoc(t, "godoc_pkg.html")

	checks := []struct {
		sel  string
		want int // minimum count
	}{
		{".Documentation-overview", 1},
		{".Documentation-functions .Documentation-function", 1},
		{".Documentation-types .Documentation-type", 1},
		{".Documentation-types .Documentation-typeMethod", 1},
		// Bug 2: constants live in .Documentation-declaration blocks, NOT in a
		// ".Documentation-constant" class (which never existed).
		{".Documentation-constants .Documentation-declaration", 1},
		{".Documentation-variables .Documentation-declaration", 1},
		{".go-Clipboard[data-to-copy]", 1},
	}
	for _, c := range checks {
		if n := doc.Find(c.sel).Length(); n < c.want {
			t.Errorf("%s: found %d, want >= %d", c.sel, n, c.want)
		}
	}

	if got := doc.Find(".go-Clipboard[data-to-copy]").First().AttrOr("data-to-copy", ""); got != "net/http" {
		t.Errorf("data-to-copy = %q, want %q", got, "net/http")
	}
}

func TestRenderDocItemsHeadings(t *testing.T) {
	items := []docItem{
		{Name: "Client", Sig: "type Client struct {\n\t...\n}", Body: "Client is an HTTP client."},
		{Name: "NewClient", Sig: "func NewClient(c *Transport) *Client", Body: "NewClient returns ..."},
		{Name: "MethodGet", Sig: "", Body: "Common HTTP methods."}, // constants block: no heading
	}
	out := renderDocItems(items)

	for _, name := range []string{"Client", "NewClient"} {
		if !strings.Contains(out, "### "+name+"\n") {
			t.Errorf("no heading for %q — text_section cannot find it:\n%s", name, firstLine(out))
		}
	}
	if strings.Count(out, "```go") != 2 {
		t.Errorf("expected 2 go fences, got %d", strings.Count(out, "```go"))
	}
	if strings.Contains(out, "```go\n\n```") {
		t.Error("empty code fence emitted")
	}
	if !strings.Contains(out, "Common HTTP methods.") {
		t.Error("body without signature dropped")
	}
	// The index helper lists every symbol so a caller can grep for names.
	if strings.Contains(out, "```\n") && !strings.Contains(out, "```go\n") {
		t.Error("non-go fence emitted")
	}
}

// Bug 4: pkg.go.dev answers an unknown import path with a "not found" page that
// has no documentation; that must be an error, not a stub dump.
func TestRenderPackageDocEmptyIsError(t *testing.T) {
	for _, doc := range []pkgDocResult{
		{ImportPath: "invalid", Missing: true},
		{ImportPath: "invalid"},
	} {
		if _, err := renderPackageDoc(doc, "invalid", "all", "https://pkg.go.dev/invalid"); err == nil {
			t.Errorf("doc %+v: expected an error, got a dump", doc)
		}
	}
}

func TestStripHeaderNoise(t *testing.T) {
	// /net/http renders the unit header ("net/http <srcdir>") inside the
	// overview section, followed by a Details block that is navigation, not docs.
	in := "net/http\n\nnet/http\n\nimport \"net/http\"\n\n\nPackage http implements HTTP client and server.\n\nDetails\n\nView documentation\n\nTest "
	got := stripHeaderNoise(in)
	if strings.Contains(got, "Details\n") {
		t.Errorf("Details block not trimmed:\n%s", got)
	}
	if strings.Count(got, "net/http\n\nimport") > 1 {
		t.Errorf("unit header duplicated:\n%s", got)
	}
	if !strings.Contains(got, "Package http implements HTTP client and server.") {
		t.Errorf("synopsis lost:\n%s", got)
	}
	if stripHeaderNoise("just a synopsis") != "just a synopsis" {
		t.Error("plain synopsis was modified")
	}
}

// The package script is embedded in a Go raw string, so a backtick anywhere in
// it (e.g. a markdown fence) is a compile error. Guard against reintroducing one.
func TestGoDocScriptsHaveNoBackticks(t *testing.T) {
	src, err := os.ReadFile("godoc.go")
	if err != nil {
		t.Fatal(err)
	}
	// Parse the file and inspect only raw string literals (the embedded JS), so
	// backticks appearing inside comments or quoted strings are not misread.
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "godoc.go", src, 0)
	if err != nil {
		t.Fatalf("parse godoc.go: %v", err)
	}
	ast.Inspect(file, func(n ast.Node) bool {
		lit, ok := n.(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING || !strings.HasPrefix(lit.Value, "`") {
			return true
		}
		if strings.Contains(lit.Value, "```") {
			t.Errorf("markdown fence inside a Go raw string literal at %s: %.60s...",
				fset.Position(lit.Pos()), lit.Value)
		}
		return true
	})
}

// ── fetch_godoc_symbol ────────────────────────────────────────────────────────

func TestSymbolPageSelectorContract(t *testing.T) {
	doc := fixtureDoc(t, "godoc_symbol.html")
	// goquery has no bare-id CSS selector, so match on the attribute; the page
	// script uses document.getElementById, which is a real id lookup.
	anchor := doc.Find(`[id="Client.Do"]`)
	if anchor.Length() != 1 {
		t.Fatalf(`[id="Client.Do"]: found %d, want 1`, anchor.Length())
	}
	block := anchor.Closest(".Documentation-typeMethod")
	if block.Length() != 1 {
		t.Fatalf("closest .Documentation-typeMethod of #Client.Do: found %d, want 1", block.Length())
	}
	// The signature is inside the block's own .Documentation-declaration <pre>,
	// and its anchors make innerText splice to the real Go signature.
	sig := block.Find(".Documentation-declaration pre").First().Text()
	if !strings.Contains(sig, "func (c *Client) Do(req *Request) (*Response, error)") {
		t.Errorf("signature text = %q", sig)
	}
	if strings.Contains(sig, "CloseIdleConnections") {
		t.Error("sibling method leaked into the method block")
	}
	if !strings.Contains(block.Text(), "Do sends an HTTP request") {
		t.Error("doc prose not inside the method block")
	}
}

func TestParseSymbolURL(t *testing.T) {
	tests := []struct {
		in       string
		wantPath string
		wantVer  string
		wantSym  string
	}{
		{"net/http", "net/http", "", ""},
		{"net/http@go1.23.4", "net/http", "go1.23.4", ""},
		{"net/http.Client.Do", "net/http", "", "Client.Do"},
		{"net/http@v1.2.3.Client.Do", "net/http", "v1.2.3", "Client.Do"},
		{"encoding/json.Marshal", "encoding/json", "", "Marshal"},
		{"github.com/gin-gonic/gin.Engine.ServeHTTP", "github.com/gin-gonic/gin", "", "Engine.ServeHTTP"},
		{"net/http.", "net/http", "", ""},
		{"", "", "", ""},
	}
	for _, tt := range tests {
		path, ver, sym := parseSymbolURL(tt.in)
		if path != tt.wantPath || ver != tt.wantVer || sym != tt.wantSym {
			t.Errorf("parseSymbolURL(%q) = (%q,%q,%q), want (%q,%q,%q)",
				tt.in, path, ver, sym, tt.wantPath, tt.wantVer, tt.wantSym)
		}
	}
}

func TestPkgURLAndEncodeQuery(t *testing.T) {
	if got := pkgURL("net/http", ""); got != "https://pkg.go.dev/net/http" {
		t.Errorf("pkgURL = %q", got)
	}
	if got := pkgURL("net/http", "v1.9.1"); got != "https://pkg.go.dev/net/http@v1.9.1" {
		t.Errorf("pkgURL with version = %q", got)
	}
	// The search query must be form-encoded: spaces become +, metacharacters
	// escape so they stay query text instead of extra URL parameters.
	for q, want := range map[string]string{
		"http router middleware": "https://pkg.go.dev/search?q=http+router+middleware&m=package",
		"c++":                    "https://pkg.go.dev/search?q=c%2B%2B&m=package",
		"a&b=c":                  "https://pkg.go.dev/search?q=a%26b%3Dc&m=package",
		"redis/v9":               "https://pkg.go.dev/search?q=redis%2Fv9&m=package",
	} {
		if got := searchURL(q); got != want {
			t.Errorf("searchURL(%q) = %q, want %q", q, got, want)
		}
	}
}

// ── live tests ────────────────────────────────────────────────────────────────

func TestLiveGoDocTools(t *testing.T) {
	if strings.TrimSpace(os.Getenv("RUN_NETWORK_TESTS")) == "" {
		t.Skip("live pkg.go.dev tests gated on RUN_NETWORK_TESTS=1")
	}
	ctx := context.Background()
	pw, err := NewPlaywrightProxy()
	if err != nil {
		t.Fatalf("playwright proxy: %v", err)
	}
	defer pw.Close()

	// Query #1 from the report: previously "No results found" for everything.
	for _, q := range []string{"sqlite", "chi router", "http router middleware", "json"} {
		got, err := searchGoDocs(ctx, pw, q, 10)
		if err != nil {
			t.Fatalf("search_godoc %q: %v", q, err)
		}
		if strings.Contains(got, "No results found") {
			t.Fatalf("search_godoc %q returned no results", q)
		}
		if !strings.Contains(got, "- **") {
			t.Fatalf("search_godoc %q produced no entries:\n%s", q, firstLine(got))
		}
	}

	// Bug 2: every section of a package must produce content, including constants.
	for _, section := range []string{"overview", "functions", "types", "constants", "all"} {
		got, err := fetchGoDocPackage(ctx, pw, "net/http", "", section)
		if err != nil {
			t.Fatalf("fetch_godoc_package section=%s: %v", section, err)
		}
		switch section {
		case "constants":
			if !strings.Contains(got, "## Constants") {
				t.Errorf("constants section missing:\n%s", firstLine(got))
			}
			if !strings.Contains(got, "MethodGet") {
				t.Errorf("constants content missing:\n%s", firstLine(got))
			}
		case "all":
			for _, want := range []string{"## Functions", "## Types", "## Constants", "## Variables", "### Client"} {
				if !strings.Contains(got, want) {
					t.Errorf("all section missing %q", want)
				}
			}
		}
	}

	// Bug 3: a dumped package must be navigable by heading.
	got, err := fetchGoDocPackage(ctx, pw, "encoding/json", "", "types")
	if err != nil {
		t.Fatalf("encoding/json types: %v", err)
	}
	if !strings.Contains(got, "### Marshal") && !strings.Contains(got, "### Decoder") {
		t.Errorf("no per-type headings:\n%s", firstLine(got))
	}

	// Version pinning.
	got, err = fetchGoDocPackage(ctx, pw, "github.com/gin-gonic/gin", "v1.9.1", "overview")
	if err != nil {
		t.Fatalf("versioned gin: %v", err)
	}
	if !strings.Contains(got, "gin-gonic/gin@v1.9.1") {
		t.Errorf("version not reflected in source line:\n%s", firstLine(got))
	}

	// Symbols: plain function and Type.Method.
	for _, s := range []struct{ pkg, sym, want string }{
		{"encoding/json", "Marshal", "func Marshal(v any) ([]byte, error)"},
		{"net/http", "Client.Do", "func (c *Client) Do(req *Request) (*Response, error)"},
		{"net/http", "MethodGet", "MethodGet     = \"GET\""},
	} {
		got, err := fetchGoDocSymbol(ctx, pw, s.pkg, s.sym, "")
		if err != nil {
			t.Fatalf("%s.%s: %v", s.pkg, s.sym, err)
		}
		if !strings.Contains(got, s.want) {
			t.Errorf("%s.%s missing %q:\n%s", s.pkg, s.sym, s.want, firstLine(got))
		}
	}

	// Bug 4: unknown package and unknown symbol must be errors.
	if _, err := fetchGoDocPackage(ctx, pw, "this/package/does-not-exist", "", "all"); err == nil {
		t.Error("unknown package returned a dump instead of an error")
	}
	if _, err := fetchGoDocSymbol(ctx, pw, "encoding/json", "NoSuchThing", ""); err == nil {
		t.Error("unknown symbol returned a dump instead of an error")
	}
}

// The godoc tools reach pkg.go.dev through browser_navigate + browser_evaluate,
// so they depend on @playwright/mcp's evaluate schema. That schema has changed
// across releases (see ../AI-Bench/browser-tools-test.md finding 2: 0.0.86 wants
// a single-expression page function), so assert the pinned version still
// resolves the way evaluate() expects rather than trusting the comment.
func TestLivePlaywrightEvaluateSchema(t *testing.T) {
	if strings.TrimSpace(os.Getenv("RUN_NETWORK_TESTS")) == "" {
		t.Skip("live @playwright/mcp test gated on RUN_NETWORK_TESTS=1")
	}
	pw, err := NewPlaywrightProxy()
	if err != nil {
		t.Fatalf("playwright proxy: %v", err)
	}
	defer pw.Close()

	tools, err := pw.ListTools()
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	byName := map[string]bool{}
	for _, tl := range tools {
		byName[tl.Name] = true
	}
	// What fetchGoDocPackage / fetchGoDocSymbol call, by name.
	for _, want := range []string{"browser_navigate", "browser_evaluate"} {
		if !byName[want] {
			t.Errorf("pinned @playwright/mcp@%s does not expose %s (%d tools)",
				playwrightMCPVersion, want, len(tools))
		}
	}

	param, wrap, err := pw.evaluateSchema()
	if err != nil {
		t.Fatalf("evaluateSchema: %v\nschema: %s", err, pw.evalSchemaDebug())
	}
	if param == "" {
		t.Error("evaluateSchema resolved an empty parameter name")
	}
	t.Logf("@playwright/mcp@%s: browser_evaluate param=%q wrapInPageFn=%v", playwrightMCPVersion, param, wrap)

	// And a real DOM scrape end to end, the way the package script runs.
	if err := navigate(pw, "https://pkg.go.dev/net/http"); err != nil {
		t.Fatalf("navigate: %v", err)
	}
	raw, err := evaluate(pw, `(function(){ var cp = document.querySelector('.go-Clipboard[data-to-copy]') || {getAttribute:function(){return ''}}; return JSON.stringify({p: cp.getAttribute('data-to-copy'), f: document.querySelectorAll('.Documentation-functions .Documentation-function').length}); })()`)
	if err != nil {
		t.Fatalf("evaluate on pkg.go.dev: %v", err)
	}
	raw = unwrapPlaywrightString(raw)
	if !strings.Contains(raw, "net/http") || !strings.Contains(raw, `"f":`) {
		t.Errorf("page scrape returned unexpected payload: %.200s", raw)
	}
}

func firstLine(s string) string {
	if i := strings.Index(s, "\n"); i >= 0 {
		return s[:i]
	}
	return s
}
