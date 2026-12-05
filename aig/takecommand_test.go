package main

import (
	"os"
	"testing"
)

// TestTakeCommandInMain verifies that a "/mcp <spec>" pair on the command line
// is stripped and returned, so "-h mcp /mcp <spec>" works alongside takeFlag.
func TestTakeCommandInMain(t *testing.T) {
	os.Args = []string{"aig", "-h", "mcp", "/mcp", "http://x/y"}
	v := takeCommand("mcp")
	if v != "http://x/y" {
		t.Fatalf("got %q, want %q", v, "http://x/y")
	}
	if len(os.Args) != 3 {
		t.Fatalf("os.Args not stripped correctly: %v", os.Args)
	}
}
