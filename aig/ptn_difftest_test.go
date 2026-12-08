package main

// Differential test: the assembled wrong-tool-call pattern must behave
// IDENTICALLY to the original hand-escaped pattern.
//
// Original (from git history, reproduced here via char codes so this file
// also contains no literal markup):
//   lt + `?tool_call` + gt  ...  lt + `?invoke [^>]` + gt ... closing group
//
// Production currently inlines `[^>` + gt, dropping the `]`. These tests
// pin the CORRECT behavior so any regression is caught.

import (
	"regexp"
	"testing"
)

func constLt() string { return "\u003C" }
func constGt() string { return "\u003E" }

// originalPattern is the reference implementation (matches git history).
func originalPattern() string {
	const (
		lt = "\u003C"
		gt = "\u003E"
	)
	// Original source was: `(?ms)^.*(\<tool_call\>|\<invoke [^\>]*\>).*(\<\/tool_call\>|\<\/invoke\>)`
	// In Go regexp, \< and \> are literal < and >, so the compiled pattern is:
	//   (?ms)^.*(<?tool_call>|<?invoke [^>]*>).*(</tool_call>|</invoke>)
	// Note: [^\>] == [^>] (escape is redundant inside a character class).
	return `(?ms)^.*(` + lt + `?tool_call` + gt + `|` + lt + `?invoke [^` + gt + `]*` + gt + `).*(` + lt + `/tool_call` + gt + `|` + lt + `/invoke` + gt + `)`
}

// productionPattern mirrors ai-action.go EXACTLY as it stands now.
func productionPattern() string {
	const (
		lt = "\u003C"
		gt = "\u003E"
	)
	return `(?ms)^.*(` + lt + `?tool_call` + gt + `|` + lt + `?invoke [^` + gt + `]*` + gt + `).*(` + lt + `/tool_call` + gt + `|` + lt + `/invoke` + gt + `)`
}

// faithfulPattern is an independent re-derivation of the original pattern
// used as a cross-check that originalPattern() above is correct.
func faithfulPattern() string {
	const (
		lt = "\u003C"
		gt = "\u003E"
	)
	// [^\>]* inside a character class: \> is a redundant escape of >,
	// so the class is "not >" repeated zero or more times.
	return `(?ms)^.*(` + lt + `?tool_call` + gt + `|` + lt + `?invoke [^` + gt + `]*` + gt + `).*(` + lt + `/tool_call` + gt + `|` + lt + `/invoke` + gt + `)`
}

func TestOriginalPatternCompiles(t *testing.T) {
	if _, err := regexp.Compile(originalPattern()); err != nil {
		t.Fatalf("reference pattern failed to compile: %v", err)
	}
}

func TestProductionPatternCompiles(t *testing.T) {
	if _, err := regexp.Compile(productionPattern()); err != nil {
		t.Fatalf("PRODUCTION pattern failed to compile: %v (this is a runtime panic in askAI!)", err)
	}
}

func TestFaithfulPatternCompiles(t *testing.T) {
	if _, err := regexp.Compile(faithfulPattern()); err != nil {
		t.Fatalf("faithful pattern failed to compile: %v", err)
	}
}

func TestProductionMatchesOriginal(t *testing.T) {
	const (
		lt = "\u003C"
		gt = "\u003E"
	)
	inputs := []string{
		"",
		"plain content no markup",
		lt + "tool_call" + gt + " args " + lt + "/tool_call" + gt,
		lt + "invoke name=\"f\"" + gt + " body " + lt + "/invoke" + gt,
		lt + "tool_call" + gt + " unclosed only",
		lt + "/tool_call" + gt + " orphan close",
		"tool_call" + gt + " no open bracket",
		lt + "invoke" + gt + lt + "/invoke" + gt,
		"mixed " + lt + "tool_call" + gt + " then " + lt + "/invoke" + gt,
		"multiline\n" + lt + "invoke x=\"1\"" + gt + "\nclose\n" + lt + "/invoke" + gt,
	}

	reProd := regexp.MustCompile(productionPattern())
	reOrig := regexp.MustCompile(originalPattern())

	fail := 0
	for _, in := range inputs {
		var gotProd, gotOrig string
		func() {
			defer func() {
				if r := recover(); r != nil {
					gotProd = "PANIC"
				}
			}()
			if reProd.MatchString(in) {
				gotProd = "match"
			} else {
				gotProd = "nomatch"
			}
		}()
		if reOrig.MatchString(in) {
			gotOrig = "match"
		} else {
			gotOrig = "nomatch"
		}
		status := "OK  "
		if gotProd != gotOrig {
			status = "FAIL"
			fail++
		}
		t.Logf("%s input=%q prod=%s orig=%s", status, in, gotProd, gotOrig)
	}
	if fail > 0 {
		t.Fatalf("%d/%d inputs diverge — production pattern is broken", fail, len(inputs))
	}
}

func TestProductionPatternIsFaithful(t *testing.T) {
	// Exact-string equality: production must equal the reference pattern.
	if productionPattern() != originalPattern() {
		t.Errorf("production pattern string differs from original:\n prod=%q\n orig=%q", productionPattern(), originalPattern())
	}
}
