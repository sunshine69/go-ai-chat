package main

import "testing"

// llama-server accepts none/low/medium/high/xhigh/max as top-level
// reasoning_effort, so xhigh and max pass through verbatim; near-miss
// spellings fold into the nearest level and unknowns are rejected.
func TestNormalizeReasoningEffort(t *testing.T) {
	for in, want := range map[string]string{
		"high": "high", "HIGH": "high", " xhigh ": "xhigh", "max": "max",
		"med": "medium", "mid": "medium", "off": "none", "false": "none",
		"none": "none", "minimal": "low", "min": "low", "low": "low",
		"extra": "xhigh",
		"":      "", "default": "", "reset": "", "clear": "",
	} {
		got, ok := normalizeReasoningEffort(in)
		if !ok || got != want {
			t.Errorf("normalizeReasoningEffort(%q) = %q,%v want %q", in, got, ok, want)
		}
	}
	for _, bad := range []string{"turbo", "highest", "1", "very high", "auto"} {
		if _, ok := normalizeReasoningEffort(bad); ok {
			t.Errorf("normalizeReasoningEffort(%q) should be rejected", bad)
		}
	}
}
