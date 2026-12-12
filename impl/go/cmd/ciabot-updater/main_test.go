package main

import (
	"os"
	"path/filepath"
	"testing"
)

// The placeholder is written to a temp file rather than read from deploy/minisign.pub, so
// this test stays hermetic once the maintainer commits the real key (with a real key,
// run would go on to the GitHub API).
func TestRunRefusesThePlaceholderKey(t *testing.T) {
	placeholder := filepath.Join(t.TempDir(), "minisign.pub")
	text := "untrusted comment: PLACEHOLDER - not a key\nPLACEHOLDER-REPLACE-ME\n"
	if err := os.WriteFile(placeholder, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}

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
