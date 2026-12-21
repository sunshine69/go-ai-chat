package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestResolveInlinePath(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"a1.go", "a2.go", "a3.txt", "b1.go"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0644); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("plain file still works", func(t *testing.T) {
		got, err := resolveInlinePath(filepath.Join(dir, "a1.go"))
		if err != nil || len(got) != 1 || got[0] != filepath.Join(dir, "a1.go") {
			t.Fatalf("got %v, err %v", got, err)
		}
	})

	t.Run("regex pattern expands matches sorted", func(t *testing.T) {
		got, err := resolveInlinePath(filepath.Join(dir, `a\d+\.go`))
		if err != nil {
			t.Fatal(err)
		}
		want := []string{filepath.Join(dir, "a1.go"), filepath.Join(dir, "a2.go")}
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("got %v, want %v", got, want)
		}
	})

	t.Run("no match errors", func(t *testing.T) {
		_, err := resolveInlinePath(filepath.Join(dir, `zzz\d+`))
		if err == nil {
			t.Fatal("expected error")
		}
	})

	t.Run("invalid path and regex errors", func(t *testing.T) {
		_, err := resolveInlinePath(filepath.Join(dir, "no[such", `a(bad`))
		if err == nil {
			t.Fatal("expected error")
		}
	})

	t.Run("limit is 10 with warning", func(t *testing.T) {
		big := t.TempDir()
		for i := 0; i < 15; i++ {
			name := filepath.Join(big, "f"+strings.Repeat("y", i)+".md")
			os.WriteFile(name, []byte("y"), 0644)
		}
		got, err := resolveInlinePath(filepath.Join(big, `.`))
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != inlineGlobLimit {
			t.Fatalf("expected %d files, got %d", inlineGlobLimit, len(got))
		}
	})
}
