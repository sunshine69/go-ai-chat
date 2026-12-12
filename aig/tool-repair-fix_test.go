package main

import (
	"strings"
	"testing"
)

// A tool result whose id was never delivered (backends that stream all
// deltas at index 0 without ids, or that drop the id delta) must still be
// paired with a synthetic id by the reactive repair — an empty tool_call_id
// is a hard endpoint rejection.
func TestRepairSynthesizesIDForExcessToolResults(t *testing.T) {
	msgs := []Message{
		{Role: "user", Content: "go"},
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "", Type: "function", Function: struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		}{Name: "read", Arguments: `{"p":"a"}`}}}},
		{Role: "tool", ToolCallID: "", Content: "result 1"},
		{Role: "tool", ToolCallID: "", Content: "result 2"}, // more results than calls
	}
	fixed := repairToolCallsForEndpoint(msgs)
	if fixed[2].ToolCallID == "" {
		t.Errorf("first tool result id not backfilled")
	}
	if fixed[3].ToolCallID == "" {
		t.Errorf("excess tool result still has empty id — endpoint would reject it")
	}
	if fixed[2].ToolCallID == fixed[3].ToolCallID {
		t.Errorf("synthetic ids must be unique, both are %q", fixed[2].ToolCallID)
	}
	// Idempotent: a second repair changes nothing.
	again := repairToolCallsForEndpoint(fixed)
	if again[3].ToolCallID != fixed[3].ToolCallID {
		t.Errorf("repair not idempotent: %q -> %q", fixed[3].ToolCallID, again[3].ToolCallID)
	}
}

// The same-index delta collapse bug: when a backend streams parallel tool
// calls all at index 0, the accumulator must NOT glue them into one call.
// nextFreeToolCallKey must return a key not already taken.
func TestNextFreeToolCallKey(t *testing.T) {
	accum := map[int]*ToolCall{
		0:    {},
		1:    {},
		1000: {},
		1001: {},
	}
	k := nextFreeToolCallKey(accum)
	if k == 0 || k == 1 || k == 1000 || k == 1001 {
		t.Errorf("nextFreeToolCallKey returned a taken key: %d", k)
	}
	if k < 1000 {
		t.Errorf("nextFreeToolCallKey should start above the fallback range (100+i), got %d", k)
	}
}

// The malformed tool call error must carry the concrete reason so the nudge
// can tell the model exactly what to fix.
func TestMalformedToolCallErrorCarriesReason(t *testing.T) {
	err := errMalformedToolCall("read: arguments are not valid JSON (unexpected end of JSON input)")
	if !strings.Contains(err.Error(), "unexpected end of JSON input") {
		t.Errorf("malformed error lost the reason: %v", err)
	}
}
