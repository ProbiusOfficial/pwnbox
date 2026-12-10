package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadLastLogLines(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vm.log")
	var b strings.Builder
	for i := 0; i < 80; i++ {
		fmt.Fprintf(&b, "line-%02d\n", i)
	}
	if err := os.WriteFile(path, []byte(b.String()), 0644); err != nil {
		t.Fatal(err)
	}

	lines, err := readLastLogLines(path, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) != 50 {
		t.Fatalf("len(lines) = %d, want 50", len(lines))
	}
	if lines[0] != "line-30" || lines[49] != "line-79" {
		t.Fatalf("tail range = %q ... %q", lines[0], lines[49])
	}
}
