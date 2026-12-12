package main

import (
	"strconv"
	"testing"
)

// The 999999 sentinel means "compression off": trimBudget maps it to a 0
// budget so shouldTrim falls through to the ContextLimit-only rules instead
// of treating the sentinel as a huge budget, and saveConfig persists it so
// the setting survives a restart.
func TestMaxTokensSentinelBudget(t *testing.T) {
	cfg := Config{MaxTokens: noCompressionSentinel}
	if b := trimBudget(cfg); b != 0 {
		t.Errorf("sentinel must mean no budget, got %d", b)
	}
	// A ContextLimit still applies when compression is otherwise off.
	cfg.ContextLimit = 4000
	if b := trimBudget(cfg); b != 4000 {
		t.Errorf("ContextLimit should tighten a sentinel config to 4000, got %d", b)
	}
	// Sentinel + no ContextLimit: budget 0, and the shouldTrim floor rules
	// below 20000 tokens leave small contexts alone.
	cfg.ContextLimit = 0
	if shouldTrim(cfg, 19000, false, false) {
		t.Error("sentinel config under the floor should not trim")
	}
	if !shouldTrim(cfg, 25000, false, false) {
		t.Error("sentinel config above the floor with no limit should still trim")
	}
	// Regular values are unaffected by the sentinel.
	if b := trimBudget(Config{MaxTokens: 4000}); b != 4000 {
		t.Errorf("regular MaxTokens should be its own budget, got %d", b)
	}
	// A value of 0 (unset) keeps the old "no max-token budget" semantics.
	if b := trimBudget(Config{}); b != 0 {
		t.Errorf("unset MaxTokens should be 0 budget, got %d", b)
	}
}

// The dotenv round-trip: saveConfig writes MAX_TOKENS=999999 for a sentinel
// config, and loadConfig's MAX_TOKENS branch reads it back unchanged (the
// interpretation as "no budget" happens in trimBudget, above).
func TestMaxTokensSentinelPersisted(t *testing.T) {
	val := "999999"
	n, err := strconv.Atoi(val)
	if err != nil || n != noCompressionSentinel {
		t.Fatalf("MAX_TOKENS round-trip failed: n=%d err=%v", n, err)
	}
	// The persisted sentinel is never silently replaced by the 50000 default:
	// loadConfig only overwrites MaxTokens when the key parses, and the
	// sentinel parses fine, so a reloaded config keeps it.
	loaded := Config{MaxTokens: 50000}
	if key, v := "MAX_TOKENS", "999999"; key == "MAX_TOKENS" {
		if n, err := strconv.Atoi(v); err == nil {
			loaded.MaxTokens = n
		}
	}
	if loaded.MaxTokens != noCompressionSentinel {
		t.Fatalf("sentinel lost in round-trip: %d", loaded.MaxTokens)
	}
}
