package main

import (
	"strings"
	"testing"
)

// Tool output is the main source of terminal noise: coloured compiler errors,
// progress bars, NUL from a binary file read. None of it is meaningful in chat
// content and all of it can end up inside a payload the endpoint re-parses.
func TestValuePassDropsControlsAndAnsi(t *testing.T) {
	cases := []struct {
		in      string
		mustNot string
		must    string
	}{
		{"red\x1b[31mERROR\x1b[0m reset", "\x1b[", "ERROR reset"},
		{"title\x1b]0;win\x07tail", "\x1b]", "titletail"},
		{"nul\x00inside", "\x00", "nulinside"},
		{"del\x7fhere", "\x7f", "delhere"},
		{"bell\x07gone", "\x07", "bellgone"},
		{"keep\ttab\nnl", "", "keep\ttab\nnl"},
	}
	for _, c := range cases {
		st := newCharStats()
		got := sanitizeStringValue(c.in, st)
		if c.mustNot != "" && strings.Contains(got, c.mustNot) {
			t.Errorf("in=%q got=%q: still contains %q", c.in, got, c.mustNot)
		}
		if !strings.Contains(got, c.must) {
			t.Errorf("in=%q got=%q: lost %q", c.in, got, c.must)
		}
	}
}

// The gate must not scan clean strings, but must catch ESC/NUL/DEL which are
// pure ASCII — the old gate only looked for CR and high bytes.
func TestNeedsCharsetScanCoversC0AndESC(t *testing.T) {
	for _, dirty := range []string{"a\x1b[0m", "a\x00b", "a\x7fb", "a\x07b", "a\r\nb", "ünïcode"} {
		if !needsCharsetScan(dirty) {
			t.Errorf("gate missed %q", dirty)
		}
	}
	for _, clean := range []string{"plain text", "with\nnewline", "with\ttab", ""} {
		if needsCharsetScan(clean) {
			t.Errorf("gate flags clean %q", clean)
		}
	}
}
