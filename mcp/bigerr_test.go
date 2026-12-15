package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	mcp "github.com/mark3labs/mcp-go/mcp"
)

// withLoopbackAllowed temporarily permits loopback URLs so httptest servers can
// be exercised through the real tool handlers (which run the network firewall).
func withLoopbackAllowed(t *testing.T) {
	t.Helper()
	saved := saveNet()
	t.Cleanup(func() { restoreNet(saved) })
	// httptest binds 127.0.0.1, which the firewall rejects as a numeric
	// loopback literal BEFORE any allow rule is consulted — but 'localhost'
	// passes the structural check, so tests dial that spelling and add an
	// explicit allow rule for it (tests run without ALLOWED_URL_ADD).
	netPolicy.AllowLoopbackHosts = true
	allowRules = append(allowRules, URLRule{Pattern: `^https?://localhost(:\d+)?(/.*)?$`, Label: "test-httptest"})
}

// TestHttpRequestErrorBodySpilledToFile: a non-2xx response with a body larger
// than MAX_OUPUT_SIZE must never be inlined whole — the head goes inline and
// the full body is spilled to a temp file.
func TestHttpRequestErrorBodySpilledToFile(t *testing.T) {
	withLoopbackAllowed(t)
	big := strings.Repeat("E", 3*MAX_OUPUT_SIZE)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprint(w, big)
	}))
	defer srv.Close()

	tm := &BaseToolManager{}
	req := mcp.CallToolRequest{}
	req.Params.Name = "http_request"
	req.Params.Arguments = map[string]interface{}{"method": "GET", "url": loopbackOf(srv.URL)}
	res, err := tm.httpRequest(context.Background(), req)
	if err != nil {
		t.Fatalf("unexpected handler error: %v", err)
	}
	text := ""
	if len(res.Content) > 0 {
		text = fmt.Sprint(res.Content[0])
	}
	if len(text) > MAX_OUPUT_SIZE*2 {
		t.Fatalf("error result too big inline: %d bytes", len(text))
	}
	if !strings.Contains(text, "Full body saved to file") {
		t.Fatalf("expected file-spill message, got: %.200s", text)
	}
}

// loopbackOf rewrites an httptest URL's 127.0.0.1 host to 'localhost' so the
// firewall accepts it (AllowLoopbackHosts=true), since numeric loopback
// literals are denied before allow rules are consulted.
func loopbackOf(rawURL string) string {
	return strings.Replace(rawURL, "127.0.0.1", "localhost", 1)
}

// TestHttpRequestSuccessBodySpilledToFile: the success path (pre-existing
// behaviour) must keep working — big body -> file, path returned inline.
func TestHttpRequestSuccessBodySpilledToFile(t *testing.T) {
	withLoopbackAllowed(t)
	big := strings.Repeat("S", 2*MAX_OUPUT_SIZE)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, big)
	}))
	defer srv.Close()

	tm := &BaseToolManager{}
	req := mcp.CallToolRequest{}
	req.Params.Name = "http_request"
	req.Params.Arguments = map[string]interface{}{"method": "GET", "url": loopbackOf(srv.URL)}
	res, err := tm.httpRequest(context.Background(), req)
	if err != nil {
		t.Fatalf("unexpected handler error: %v", err)
	}
	text := ""
	if len(res.Content) > 0 {
		text = fmt.Sprint(res.Content[0])
	}
	if !strings.Contains(text, "Document saved to file") {
		t.Fatalf("expected saved-to-file message, got: %.200s", text)
	}
}