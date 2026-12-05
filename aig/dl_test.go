package main

import "testing"

func TestAllowedToolsFilter(t *testing.T) {

	tools := []mcpTool{{Name: "exec_cmd"}, {Name: "read_file"}, {Name: "gmail"}, {Name: "browser_navigate"}}
	got := parseAndFilterToolsAllowed(tools, "exec_, read_file")
	if len(got) != 2 {
		t.Fatalf("want 2, got %d: %+v", len(got), got)
	}
	for _, tl := range got {
		if tl.Name != "exec_cmd" && tl.Name != "read_file" {
			t.Errorf("unexpected tool kept: %s", tl.Name)
		}
	}
}
