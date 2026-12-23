package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestFullPath(t *testing.T) {
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(dir, "viessmann_events.db")
	for _, in := range []string{"./viessmann_events.db", "viessmann_events.db", want} {
		if got := fullPath(in); got != want {
			t.Errorf("fullPath(%q) = %q, want %q", in, got, want)
		}
	}
	if got := fullPath(""); got != "" {
		t.Errorf("empty path became %q", got)
	}
}
