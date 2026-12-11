// godoc.go
//
// Registers three MCP tools that fetch Go documentation from pkg.go.dev,
// reusing the PlaywrightProxy already wired up in playwright.go.
//
//   fetch_godoc_package  – overview, functions, types, constants for a package
//   fetch_godoc_symbol   – a single exported symbol (func / type / method)
//   search_godoc         – full-text search across pkg.go.dev
//
// Large results (> resultSizeThreshold bytes) are written to a temp file and
// the file path is returned instead, so the AI can use the text_* tools
// (text_toc, text_grep, text_section, text_lines, …) to extract only what it needs.
//
// NOTE: this file calls PlaywrightProxy.CallTool directly (bypassing the
// dynamic tool registry in playwright.go) because these are internal helper
// calls, not tools exposed to the model. That means the two "ref"-based
// interaction schemas playwright.go now discovers dynamically don't protect
// this file — the browser_navigate/browser_evaluate contracts here are
// hardcoded on purpose. Since playwright.go pins playwrightMCPVersion, the
// contract assumed below (browser_evaluate takes a "code" string that is an
// async (page) => {...} function, not a raw DOM script) is stable until that
// version is deliberately bumped and this file is re-checked against it.

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"
	mcp "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

const (
	pkgBase = "https://pkg.go.dev"

	// resultSizeThreshold is the byte length above which a result is written to
	// a temp file rather than returned inline.  ~8 KB keeps small lookups fast
	// while offloading large package docs.
	resultSizeThreshold = 8 * 1024
)

// ── result helpers ────────────────────────────────────────────────────────────

// maybeOffload returns the content as an inline tool result if it is small
// enough, otherwise saves it to a temp markdown file and returns the path
// together with guidance on which text_* tools to use next.
func maybeOffload(content, hint string) (*mcp.CallToolResult, error) {
	if len(content) <= resultSizeThreshold {
		return mcp.NewToolResultText(content), nil
	}

	f, err := os.CreateTemp("", "godoc-*.md")
	if err != nil {
		// Fallback: return inline even if it is large.
		return mcp.NewToolResultText(content), nil
	}
	defer f.Close()

	if _, err := f.WriteString(content); err != nil {
		return mcp.NewToolResultText(content), nil
	}

	msg := fmt.Sprintf(
		"Result is large (%d bytes) and has been saved to:\n\n%s\n\n"+
			"Suggested next steps:\n"+
			"  • text_wc      - check total size\n"+
			"  • text_toc     - list all sections (headings) in the doc\n"+
			"  • text_section - extract a specific section by heading name\n"+
			"  • text_grep    - search for a symbol or keyword\n"+
			"  • text_lines   - read a specific line range\n",
		len(content), f.Name(),
	)
	if hint != "" {
		msg += "\nHint: " + hint + "\n"
	}
	return mcp.NewToolResultText(msg), nil
}

func toolErr(format string, a ...any) *mcp.CallToolResult {
	return mcp.NewToolResultError(fmt.Sprintf(format, a...))
}

// ── registration ──────────────────────────────────────────────────────────────

// registerGoDocTools adds the three godoc tools to the MCP server.
// It reuses pw (from playwright.go) for all network requests so the
// browser session is shared and JS-rendered content is handled automatically.
func registerGoDocTools(s *server.MCPServer, pw *PlaywrightProxy) {

	// ── fetch_godoc_package ──────────────────────────────────────────────────

	s.AddTool(
		mcp.NewTool("fetch_godoc_package",
			mcp.WithDescription(
				"Fetch Go package documentation from pkg.go.dev. "+
					"Returns an overview, exported functions, types, constants and variables. "+
					"If the result is large it is saved to a temp file and the path is returned "+
					"so you can use text_toc / text_section / text_grep to extract what you need.",
			),
			mcp.WithString("package_path",
				mcp.Required(),
				mcp.Description(`Import path, e.g. "encoding/json" or "github.com/gin-gonic/gin"`),
			),
			mcp.WithString("version",
				mcp.Description(`Module version tag, e.g. "v1.9.1". Omit for latest.`),
			),
			mcp.WithString("section",
				mcp.Description(`Which section to return: "overview", "functions", "types", "constants", "variables", or "all" (default).`),
			),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			pkgPath := req.GetString("package_path", "")
			version := req.GetString("version", "")
			section := req.GetString("section", "all")
			if pkgPath == "" {
				return toolErr("package_path is required"), nil
			}
			result, err := fetchGoDocPackage(ctx, pw, pkgPath, version, section)
			if err != nil {
				return toolErr("%v", err), nil
			}
			hint := fmt.Sprintf("use text_section with heading names like \"Functions\" or \"Types\" to drill into %s", pkgPath)
			return maybeOffload(result, hint)
		},
	)

	// ── fetch_godoc_symbol ───────────────────────────────────────────────────

	s.AddTool(
		mcp.NewTool("fetch_godoc_symbol",
			mcp.WithDescription(
				"Fetch documentation for a specific exported Go symbol "+
					"(function, type, method, or constant) from pkg.go.dev. "+
					"If the result is large it is saved to a temp file and the path is returned.",
			),
			mcp.WithString("package_path",
				mcp.Required(),
				mcp.Description(`Import path of the package, e.g. "net/http"`),
			),
			mcp.WithString("symbol",
				mcp.Required(),
				mcp.Description(`Exported symbol name, e.g. "Marshal" or "Client.Do"`),
			),
			mcp.WithString("version",
				mcp.Description(`Module version tag, e.g. "v1.9.1". Omit for latest.`),
			),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			pkgPath := req.GetString("package_path", "")
			symbol := req.GetString("symbol", "")
			version := req.GetString("version", "")
			// When no symbol is given, callers sometimes fold it into the import
			// path ("net/http.Client.Do"). Split it out rather than requesting a
			// URL that cannot exist. Only then — a dotted import path like
			// "github.com/x/y.v2" must stay intact when both args are supplied.
			if symbol == "" {
				if path, ver, sym := parseSymbolURL(pkgPath); sym != "" {
					pkgPath, symbol = path, sym
					if version == "" {
						version = ver
					}
				}
			}
			if pkgPath == "" || symbol == "" {
				return toolErr("package_path and symbol are required"), nil
			}
			result, err := fetchGoDocSymbol(ctx, pw, pkgPath, symbol, version)
			if err != nil {
				return toolErr("%v", err), nil
			}
			return maybeOffload(result, "")
		},
	)

	// ── search_godoc ─────────────────────────────────────────────────────────

	s.AddTool(
		mcp.NewTool("search_godoc",
			mcp.WithDescription(
				"Search pkg.go.dev for Go packages matching a query. "+
					"Returns package paths and synopses. "+
					"If the result is large it is saved to a temp file and the path is returned "+
					"so you can use text_grep to filter by keyword.",
			),
			mcp.WithString("query",
				mcp.Required(),
				mcp.Description(`Search keywords, e.g. "http router middleware"`),
			),
			mcp.WithNumber("limit",
				mcp.Description("Maximum number of results to return (default 10, max 25)."),
			),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			query := req.GetString("query", "")
			if query == "" {
				return toolErr("query is required"), nil
			}
			limit := req.GetInt("limit", 10)
			if limit <= 0 {
				limit = 10
			}
			if limit > 25 {
				limit = 25
			}
			result, err := searchGoDocs(ctx, pw, query, limit)
			if err != nil {
				return toolErr("%v", err), nil
			}
			hint := fmt.Sprintf("use text_grep with pattern %q to filter results by keyword", query)
			return maybeOffload(result, hint)
		},
	)
}

// ── URL helper ────────────────────────────────────────────────────────────────

// searchURL builds a pkg.go.dev package-search URL. The query is form-encoded
// (spaces to "+", metacharacters percent-escaped) so that text like "c++" or
// "redis/v9" stays literal query text instead of leaking in as extra URL
// parameters.
func searchURL(query string) string {
	return fmt.Sprintf("%s/search?q=%s&m=package", pkgBase, url.QueryEscape(query))
}

// parseSymbolURL splits a "pkg.go.dev/<path>@<version>#<symbol>" URL back into
// its parts.
//
// Import paths contain dots ("github.com/gin-gonic/gin") and versions contain
// dots ("go1.23.4"), so a dot is only a symbol boundary when it follows the
// last '/' (or the '@') and the segment after it starts with a letter. That
// keeps "github.com/..." intact, keeps "net/http@go1.23.4" a pure version, and
// still resolves "net/http.Client.Do" and "gin.Engine.ServeHTTP".
func parseSymbolURL(path string) (importPath, version, symbol string) {
	importPath = path
	if idx := strings.Index(path, "#"); idx != -1 {
		symbol = strings.Trim(path[idx+1:], ".")
		path = path[:idx]
	}

	if idx := strings.Index(path, "@"); idx != -1 {
		rest := path[idx+1:]
		if dot := symbolBoundary(rest, 0); dot != -1 {
			version, symbol = rest[:dot], strings.Trim(rest[dot+1:], ".")
		} else {
			version = rest
		}
		path = path[:idx]
	} else {
		if dot := symbolBoundary(path, strings.LastIndexByte(path, '/')); dot != -1 {
			symbol = strings.Trim(path[dot+1:], ".")
			path = path[:dot]
		}
	}

	// "net/http." is a trailing dot, not a symbol.
	path = strings.TrimSuffix(path, ".")
	if symbol == "" {
		return path, version, ""
	}
	return path, version, symbol
}

// symbolBoundary returns the index of the dot that starts a symbol in s, or -1.
// after is the index of the last '/' that must precede the dot; pass -1 when
// there is no path prefix to protect (a version string).
func symbolBoundary(s string, after int) int {
	for i := after + 1; i < len(s); i++ {
		if s[i] != '.' {
			continue
		}
		if i+1 >= len(s) {
			return -1
		}
		if c := s[i+1]; (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			return i
		}
	}
	return -1
}

func pkgURL(path, version string) string {
	if version != "" {
		return fmt.Sprintf("%s/%s@%s", pkgBase, path, version)
	}
	return fmt.Sprintf("%s/%s", pkgBase, path)
}

// ── Playwright convenience wrappers ───────────────────────────────────────────

func navigate(pw *PlaywrightProxy, url string) error {
	// url is composed from the tool's pkgPath / version arguments, so a crafted
	// package path can shape it. pkg.go.dev's base keeps the host pinned, but the
	// firewall is cheap and the browser's sockets bypass our HTTP transport, so
	// gate the target here too: one policy, every path to the network.
	if err := checkTransportURL(url); err != nil {
		return fmt.Errorf("navigate blocked: %v", err)
	}
	_, err := pw.CallTool("browser_navigate", map[string]any{"url": url})
	return err
}

// evaluate runs a DOM-context script (an IIFE like "(function(){ ... })()")
// on the current page and returns its result as a string.
//
// browser_evaluate's actual parameter name and calling convention have
// changed across @playwright/mcp releases (seen as a raw DOM "script" in
// some versions, and as a Playwright-side "async (page) => {...}" function
// under other param names in others). Rather than hardcode a guess, this
// asks the running server what it actually wants via
// PlaywrightProxy.evaluateSchema() and adapts:
//   - if the tool expects a page-function, we wrap the IIFE in
//     `async (page) => page.evaluate(() => (...))` so page.evaluate runs it
//     in DOM context;
//   - otherwise we pass the IIFE through unwrapped.
func evaluate(pw *PlaywrightProxy, domScript string) (string, error) {
	paramName, wrapInPageFn, err := pw.evaluateSchema()
	if err != nil {
		return "", fmt.Errorf("resolve browser_evaluate schema: %w", err)
	}

	code := domScript
	if wrapInPageFn {
		code = fmt.Sprintf(
			"async (page) => { return await page.evaluate(() => (%s)); }",
			domScript,
		)
	}

	result, err := pw.CallTool("browser_evaluate", map[string]any{paramName: code})
	if err != nil {
		return "", fmt.Errorf(
			"browser_evaluate call failed (resolved param=%q wrapInPageFn=%v): %w\nfull schema: %s",
			paramName, wrapInPageFn, err, pw.evalSchemaDebug(),
		)
	}
	return extractEvalResult(result), nil
}

// extractEvalResult strips the markdown envelope browser_evaluate wraps its
// return value in — typically a "### Result" heading followed by the value,
// sometimes inside a ``` code fence, and often followed by further headings
// (e.g. "### New console messages") that are NOT part of the value and must
// not be included — leaving just the raw value text (which
// unwrapPlaywrightString then further unquotes if needed).
func extractEvalResult(raw string) string {
	raw = strings.TrimSpace(raw)

	if idx := strings.LastIndex(raw, "### Result"); idx != -1 {
		rest := raw[idx+len("### Result"):]
		// Cut off at the next heading, if any — everything from there on
		// belongs to a different section, not the result value.
		if next := strings.Index(rest, "\n### "); next != -1 {
			rest = rest[:next]
		}
		raw = strings.TrimSpace(rest)
	}

	if strings.HasPrefix(raw, "```") {
		if nl := strings.IndexByte(raw, '\n'); nl != -1 {
			raw = raw[nl+1:]
		}
		raw = strings.TrimSpace(raw)
		raw = strings.TrimSuffix(raw, "```")
		raw = strings.TrimSpace(raw)
	}

	return raw
}

// ── fetchGoDocPackage ─────────────────────────────────────────────────────────

// docItem is one declaration extracted from a package page.
type docItem struct {
	Name string `json:"name"`
	Sig  string `json:"sig"`
	Body string `json:"body"`
}

type pkgDocResult struct {
	ImportPath string    `json:"importPath"`
	Missing    bool      `json:"missing"`
	Overview   string    `json:"overview"`
	Functions  []docItem `json:"functions"`
	Types      []docItem `json:"types"`
	Constants  []docItem `json:"constants"`
	Variables  []docItem `json:"variables"`
}

func fetchGoDocPackage(_ context.Context, pw *PlaywrightProxy, pkgPath, version, section string) (string, error) {
	url := pkgURL(pkgPath, version)
	if err := navigate(pw, url); err != nil {
		return "", fmt.Errorf("navigate to %s: %w", url, err)
	}

	// Single JS call; returns a proper JSON object so we can use encoding/json.
	//
	// pkg.go.dev markup (verified against a live /net/http page): the four
	// sections are <section class="Documentation-overview|functions|types|
	// constants">, and the items inside them are divs named
	// Documentation-function / Documentation-type / Documentation-typeMethod /
	// Documentation-typeFunc / Documentation-typeConstant /
	// Documentation-typeVariable. There is NO bare ".Documentation-method" or
	// ".Documentation-constant" class, which is why the constants section used
	// to come back empty.
	//
	// Each item is emitted as a markdown heading so text_toc/text_section can
	// navigate the (often 100 KB+) dump; innerText alone flattened every name
	// into one blob.
	const script = `
(function() {
  function heading(el) {
    var h = el.querySelector('h2, h3, h4');
    if (!h) return '';
    var id = h.id || el.id || '';
    if (!id) {
      var link = h.querySelector('a[href^="#"]');
      if (link) id = link.getAttribute('href').slice(1);
    }
    return id;
  }
		// Returns {name, sig, body} per item; Go renders the markdown fence,
		// so the JS never embeds backticks (illegal inside a Go raw string).
		function items(containerSel, itemSel) {
			var out = [];
			Array.from(document.querySelectorAll(containerSel + ' ' + itemSel)).forEach(function(el) {
				var pre = el.querySelector('pre');
				var sig = pre ? pre.innerText.trim() : '';
				var body = Array.from(el.querySelectorAll('p'))
							 .map(function(p) { return p.innerText.trim(); })
							 .filter(Boolean)
							 .join('\n\n');
				if (!sig && !body) return;
				out.push({ name: heading(el), sig: sig, body: body });
			});
			return out;
		}
  // The canonical import path lives on the "copy path" button, not the repo
  // link (which points at the VCS URL).
  var cp = document.querySelector('.UnitHeader-titleHeading.js-stickyHeader .go-Clipboard, .go-Clipboard[data-to-copy]');
  var importPath = cp ? cp.getAttribute('data-to-copy') : '';
  var missing = /No documentation|not found|no such package/i.test(
    (document.querySelector('.go-Main-message') || document.body).innerText
  ) && !document.querySelector('.Documentation-content');
  return JSON.stringify({
    importPath: importPath || '',
    missing:    missing,
    overview:   (document.querySelector('.Documentation-overview') || {}).innerText || '',
    functions:  items('.Documentation-functions', '.Documentation-function'),
    types:      items('.Documentation-types',
                      '.Documentation-type, .Documentation-typeMethod, .Documentation-typeFunc, .Documentation-typeConstant, .Documentation-typeVariable'),
    constants:  items('.Documentation-constants', '.Documentation-declaration'),
    variables:  items('.Documentation-variables', '.Documentation-declaration'),
  });
})()`

	raw, err := evaluate(pw, script)
	if err != nil {
		return "", fmt.Errorf("evaluate: %w", err)
	}
	raw = unwrapPlaywrightString(raw)

	var doc pkgDocResult
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		return "", fmt.Errorf("parse doc JSON: %w (raw: %.200s)", err, raw)
	}

	return renderPackageDoc(doc, pkgPath, section, url)
}

// renderPackageDoc lays out a scraped package page as markdown.
//
// An empty result is returned as an error rather than a "No X documentation
// found" string: callers (and the agent reading the tool output) treat a
// returned dump as success, so a false negative here reads as "the package has
// no constants" instead of "the scrape found nothing".
func renderPackageDoc(doc pkgDocResult, pkgPath, section, url string) (string, error) {
	if doc.Missing || (doc.Overview == "" && len(doc.Functions) == 0 &&
		len(doc.Types) == 0 && len(doc.Constants) == 0 && len(doc.Variables) == 0) {
		return "", fmt.Errorf("no documentation found for %q at %s", pkgPath, url)
	}
	if doc.ImportPath == "" {
		doc.ImportPath = pkgPath
	}

	header := fmt.Sprintf("# %s\n\nimport %q\n\nSource: %s", pkgPath, doc.ImportPath, url)

	var parts []string
	if section == "overview" || section == "all" {
		ov := stripHeaderNoise(doc.Overview)
		if ov != "" {
			parts = append(parts, header+"\n\n"+ov)
		} else {
			parts = append(parts, header)
		}
	}
	for _, s := range []struct {
		name  string
		items []docItem
	}{
		{"Functions", doc.Functions},
		{"Types", doc.Types},
		{"Constants", doc.Constants},
		{"Variables", doc.Variables},
	} {
		if section != "all" && section != strings.ToLower(s.name) {
			continue
		}
		// A requested section that is present in the page but yielded no items
		// must still be reported, otherwise "constants" is indistinguishable
		// from "not fetched".
		if len(s.items) == 0 {
			if section == strings.ToLower(s.name) {
				parts = append(parts, fmt.Sprintf("## %s\n\nNo %s found in %s.", s.name, strings.ToLower(s.name), pkgPath))
			}
			continue
		}
		parts = append(parts, fmt.Sprintf("## %s\n\n%s", s.name, renderDocItems(s.items)))
	}

	if len(parts) == 0 {
		return "", fmt.Errorf("unknown section %q (want overview, functions, types, constants or all)", section)
	}
	return strings.Join(parts, "\n\n---\n\n"), nil
}

// stripHeaderNoise removes the chrome pkg.go.dev renders inside
// .Documentation-overview: the repeated unit header ("net/http" followed by an
// `import "net/http"` line) and the "Details" sidebar (valid go.mod, expanded
// imports, module info), which is navigation rather than documentation.
func stripHeaderNoise(s string) string {
	s = strings.TrimSpace(s)

	// The Details block is a sidebar; everything after it is not prose.
	for _, marker := range []string{"\nDetails\n", "\nDetails \n"} {
		if i := strings.Index(s, marker); i >= 0 {
			s = strings.TrimSpace(s[:i])
			break
		}
	}

	// pkg.go.dev renders the unit header inside the overview section: the import
	// path as a heading, then an `import "path"` line. Both are chrome — we emit
	// our own header — so the block is dropped when present.
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		if strings.HasPrefix(strings.TrimSpace(l), "import \"") {
			// Drop lines 0..i (the heading copy and the import line).
			lines = lines[i+1:]
			break
		}
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

// renderDocItems turns the extracted declarations into markdown: a heading per
// symbol (so text_toc / text_section can navigate a 100 KB+ dump) with the
// signature in a go fence and the doc prose underneath.
func renderDocItems(items []docItem) string {
	var b strings.Builder
	for _, it := range items {
		if it.Name != "" {
			fmt.Fprintf(&b, "### %s\n\n", it.Name)
		}
		if it.Sig != "" {
			fmt.Fprintf(&b, "```go\n%s\n```\n\n", it.Sig)
		}
		if it.Body != "" {
			b.WriteString(it.Body)
			b.WriteString("\n\n")
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// ── fetchGoDocSymbol ──────────────────────────────────────────────────────────

type symbolResult struct {
	Found bool   `json:"found"`
	Sig   string `json:"sig"`
	Body  string `json:"body"`
}

func fetchGoDocSymbol(_ context.Context, pw *PlaywrightProxy, pkgPath, symbol, version string) (string, error) {
	url := pkgURL(pkgPath, version) + "#" + symbol
	if err := navigate(pw, url); err != nil {
		return "", fmt.Errorf("navigate to %s: %w", url, err)
	}

	script := fmt.Sprintf(`
(function() {
  var anchor = document.getElementById(%q);
  if (!anchor) return JSON.stringify({found: false, sig: '', body: ''});
  // Methods and type-level constants/variables/functions are rendered as
  // Documentation-typeMethod / -typeFunc / -typeConstant / -typeVariable, and
  // package constants and variables live inside a shared
  // Documentation-declaration block, so those have to be considered too.
  var section = anchor.closest(
    '.Documentation-function, .Documentation-type, .Documentation-typeMethod, ' +
    '.Documentation-typeFunc, .Documentation-typeConstant, .Documentation-typeVariable, ' +
    '.Documentation-declaration'
  );
  if (!section) return JSON.stringify({found: false, sig: '', body: ''});
  var sig;
  if (anchor.tagName !== 'H2' && anchor.tagName !== 'H3' && anchor.tagName !== 'H4') {
    // Fields, package constants and variables are inline <span> anchors inside
    // a shared declaration <pre>; only their own line is relevant.
    sig = anchor.innerText.trim();
  } else {
    var pre = section.querySelector('pre');
    sig = pre ? pre.innerText.trim() : '';
  }
  var body = Array.from(section.querySelectorAll('p'))
               .map(function(p){ return p.innerText.trim(); })
               .filter(Boolean)
               .join('\n\n');
  return JSON.stringify({found: true, sig: sig, body: body});
})()`, symbol)

	raw, err := evaluate(pw, script)
	if err != nil {
		return "", fmt.Errorf("evaluate: %w", err)
	}
	raw = unwrapPlaywrightString(raw)

	var sym symbolResult
	if err := json.Unmarshal([]byte(raw), &sym); err != nil {
		return "", fmt.Errorf("parse symbol JSON: %w (raw: %.200s)", err, raw)
	}
	// A missing anchor is an error, not a successful dump: a returned string
	// reads to the caller as documentation, which hides the typo or the removed
	// symbol.
	if !sym.Found {
		return "", fmt.Errorf("symbol %q not found in %s (no such anchor at %s)", symbol, pkgPath, url)
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "# %s.%s\n\nSource: %s\n\n", pkgPath, symbol, url)
	if sym.Sig != "" {
		fmt.Fprintf(&sb, "```go\n%s\n```\n\n", sym.Sig)
	}
	if sym.Body != "" {
		sb.WriteString(sym.Body)
	}
	return sb.String(), nil
}

// ── searchGoDocs ──────────────────────────────────────────────────────────────

type searchEntry struct {
	Name     string `json:"name"`
	Path     string `json:"path"`
	Synopsis string `json:"synopsis"`
}

// godocHTTPClient fetches pkg.go.dev pages through the same firewall as every
// other outbound request in this process.
var godocHTTPClient = guardedClientWithTimeout(30 * time.Second)

// fetchSearchPage retrieves a pkg.go.dev search page with plain HTTP instead of
// driving a browser: the search page is fully server-rendered, and the browser
// round-trip was both slower and (see git history) the source of a selector
// mismatch that made every query return zero results.
func fetchSearchPage(ctx context.Context, pageURL string) (*goquery.Document, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, pageURL, nil)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}

	resp, err := godocHTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch %s: %w", pageURL, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 500))
		return nil, fmt.Errorf("unexpected status %d fetching %s: %s", resp.StatusCode, pageURL, string(body))
	}

	// pkg.go.dev pages can be large; cap the raw HTML so a pathological page
	// can't blow up memory.
	doc, err := goquery.NewDocumentFromReader(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, fmt.Errorf("parse search HTML from %s: %w", pageURL, err)
	}
	return doc, nil
}

func searchGoDocs(ctx context.Context, _ *PlaywrightProxy, query string, limit int) (string, error) {
	if limit <= 0 {
		limit = 10
	}

	pageURL := searchURL(query)
	doc, err := fetchSearchPage(ctx, pageURL)
	if err != nil {
		return "", err
	}

	// pkg.go.dev caps a search page at 25 snippets, so hitting the requested
	// limit means there may be more results we could not fetch.
	return renderSearchResults(query, parseSearchHTML(doc, limit), limit), nil
}

// parseSearchHTML pulls the snippets out of a pkg.go.dev search page.
//
// pkg.go.dev renders one <div class="SearchSnippet"> per hit. The title lives
// in .SearchSnippet-headerContainer (an <h2><a href="/path">), and the blurb in
// .SearchSnippet-synopsis. The old code looked for ".SearchSnippet-header", a
// class that does not exist in this markup — which is why every query came back
// empty. Kept pure so it can be tested against a saved page.
func parseSearchHTML(doc *goquery.Document, limit int) []searchEntry {
	var entries []searchEntry
	doc.Find(".SearchSnippet").Each(func(i int, s *goquery.Selection) {
		if len(entries) >= limit {
			return
		}

		link := s.Find(".SearchSnippet-headerContainer a").First()
		href, ok := link.Attr("href")
		if !ok {
			// Fall back to any anchor in the snippet header.
			link = s.Find("h2 a").First()
			href, ok = link.Attr("href")
		}
		if !ok {
			return
		}

		// "?m=package" and ranking metadata are not part of the import path;
		// an "@v1.2.3" suffix is, so it is kept.
		path := strings.TrimPrefix(href, "/")
		if idx := strings.Index(path, "?"); idx != -1 {
			path = path[:idx]
		}

		// The anchor's text also contains the "(import path)" chip rendered by
		// .SearchSnippet-header-path; drop it so the name is just the package
		// name.
		link.Find(".SearchSnippet-header-path").Remove()
		name := strings.TrimSpace(link.Text())
		if name == "" {
			name = path
		}

		synopsis := strings.TrimSpace(s.Find(".SearchSnippet-synopsis").First().Text())

		entries = append(entries, searchEntry{
			Name:     strings.ReplaceAll(name, "\n", " "),
			Path:     path,
			Synopsis: synopsis,
		})
	})

	return entries
}

func renderSearchResults(query string, entries []searchEntry, limit int) string {
	var lines []string
	for _, e := range entries {
		if e.Name == "" && e.Path == "" {
			continue
		}
		line := fmt.Sprintf("- **%s** (`%s`)", e.Name, e.Path)
		if e.Synopsis != "" {
			line += "\n  " + e.Synopsis
		}
		lines = append(lines, line)
	}

	if len(lines) == 0 {
		return fmt.Sprintf("No results found for %q.", query)
	}

	out := fmt.Sprintf("# Search results for %q\n\n%s", query, strings.Join(lines, "\n\n"))
	if len(lines) == limit {
		out += fmt.Sprintf("\n\n(Truncated at %d results — raise `limit` for more.)", limit)
	}
	return out
}

// ── unwrapPlaywrightString ────────────────────────────────────────────────────

// unwrapPlaywrightString removes the extra layer of JSON string-quoting that
// some MCP/Playwright bridges add when returning a JS value that is itself a
// JSON string.  It handles two common forms:
//
//	"{ ... }"   – outer double-quotes + inner escaped quotes
//	{ ... }     – already a bare JSON object (no unwrapping needed)
func unwrapPlaywrightString(s string) string {
	s = strings.TrimSpace(s)
	// If the value starts with a double-quote it is a JSON-encoded string;
	// unmarshal it once to get the actual JSON object text.
	if strings.HasPrefix(s, `"`) {
		var inner string
		if err := json.Unmarshal([]byte(s), &inner); err == nil {
			return inner
		}
	}
	return s
}
