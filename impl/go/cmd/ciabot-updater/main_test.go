package main

import (
	"path/filepath"
	"testing"
)

func TestRunRefusesThePlaceholderKey(t *testing.T) {
	placeholder := filepath.Join("..", "..", "deploy", "minisign.pub")

	got := run([]string{"-pubkey", placeholder, "-state-dir", t.TempDir()})

	if got != 2 {
		t.Fatalf("run = %d, want 2", got)
	}
}

func TestRunNeedsAStateDirectory(t *testing.T) {
	t.Setenv("STATE_DIRECTORY", "")

	if got := run([]string{"-pubkey", filepath.Join(t.TempDir(), "none")}); got != 2 {
		t.Fatalf("run = %d, want 2", got)
	}
}

func TestRunRefusesAMissingKey(t *testing.T) {
	got := run([]string{"-pubkey", filepath.Join(t.TempDir(), "none"), "-state-dir", t.TempDir()})

	if got != 2 {
		t.Fatalf("run = %d, want 2", got)
	}
}
