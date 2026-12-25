package main

import (
	"context"
	"strings"
	"testing"
)

// TestForceTrimContextLandsUnderHalfMaxWindow verifies the backend-overflow
// recovery path: when the endpoint rejects the request as over its context,
// trimContext(..., forceBackendOverflowTrim()) shrinks the window
// deterministically to at most MAX_CONTEXT_TOKENS/2, with NO model round-trip
// (no endpoint is reachable in this test — a summarize sub-call would hang or
// fail).
func TestForceTrimContextLandsUnderHalfMaxWindow(t *testing.T) {
	const maxCtx = 2000
	cfg := Config{
		MaxContextTokens: maxCtx,
		ContextLimit:     80000, // budget far above the overflow; must be ignored
		OffloadContext:    true, // even with offload armed, the forced path must NOT summarize
		Model:            "some-model",
		BaseURL:          "http://127.0.0.1:1", // unreachable — proves no AI call is made
	}

	// A history far over the target: system head + a long middle + a live turn.
	msgs := []Message{
		msg("system", "you are a helpful assistant", ""),
		msg("user", "first question", ""),
		msg("assistant", big(6000), ""),
		msg("user", "second question", ""),
		msg("assistant", big(6000), ""),
		msg("user", "third question", ""),
		msg("assistant", big(6000), ""),
		msg("user", "the live question", ""),
		msg("assistant", big(2000), ""),
	}
	before := contextSize(msgs)
	if before <= maxCtx/2 {
		t.Fatalf("test setup: history %d should exceed target %d", before, maxCtx/2)
	}

	trimmed := trimContext(context.Background(), cfg, msgs, forceBackendOverflowTrim())
	after := contextSize(trimmed)

	if after > maxCtx/2 {
		t.Fatalf("forced trim did not reach target: got %d, want <= %d", after, maxCtx/2)
	}
	if after >= before {
		t.Fatalf("forced trim made no progress: %d -> %d", before, after)
	}
	// The system head must survive verbatim.
	if len(trimmed) == 0 || trimmed[0].Role != "system" {
		t.Fatalf("system head dropped by forced trim: %+v", trimmed)
	}
	// The newest user question (the live exchange) must survive.
	found := false
	for _, m := range trimmed {
		if m.Role == "user" && strings.Contains(textOf(m), "the live question") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("live question lost by forced trim: %+v", trimmed)
	}
}

// TestForceTrimContextIgnoresOffloadBranch verifies that with offload armed,
// the forced path does NOT dispatch into the offload/summarize routine (which
// would try to reach the full endpoint). We point the model at an unreachable
// URL: if the offload sub-call ran, the test would either hang on a timeout or
// produce the offload "Context offloaded" rebuild. Instead it must return a
// plain deterministic trim quickly.
func TestForceTrimContextIgnoresOffloadBranch(t *testing.T) {
	cfg := Config{
		MaxContextTokens: 2000,
		ContextLimit:     1000,
		OffloadContext:    true,
		Model:            "some-model",
		BaseURL:          "http://127.0.0.1:1",
	}
	msgs := []Message{
		msg("system", "sys", ""),
		msg("user", big(4000), ""),
		msg("assistant", big(4000), ""),
		msg("user", big(4000), ""),
		msg("assistant", big(4000), ""),
	}
	trimmed := trimContext(context.Background(), cfg, msgs, forceBackendOverflowTrim())
	if got := contextSize(trimmed); got > 1000 {
		t.Fatalf("forced trim over target: %d > 1000", got)
	}
}

// TestForceTrimContextNoBudgetNoMaxCtx verifies the fallback: with neither
// MaxContextTokens nor a reachable target, the forced trim still shrinks the
// window (aiming at ~60% of the current size) rather than doing nothing.
func TestForceTrimContextNoBudgetNoMaxCtx(t *testing.T) {
	cfg := Config{Model: "m", BaseURL: "http://127.0.0.1:1"}
	msgs := []Message{
		msg("system", "sys", ""),
		msg("user", big(4000), ""),
		msg("assistant", big(4000), ""),
		msg("user", big(4000), ""),
		msg("assistant", big(4000), ""),
	}
	before := contextSize(msgs)
	trimmed := trimContext(context.Background(), cfg, msgs, forceBackendOverflowTrim())
	after := contextSize(trimmed)
	if after >= before {
		t.Fatalf("forced trim made no progress without budget/maxctx: %d -> %d", before, after)
	}
}