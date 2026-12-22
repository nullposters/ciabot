package store

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// openTemp opens a fresh database in a temp dir and closes it when the test ends.
func openTemp(t *testing.T) *Store {
	t.Helper()
	s, err := Open(context.Background(), filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestOpenCreatesSchema(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()

	var version int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		t.Fatal(err)
	}
	ms, err := migrations()
	if err != nil {
		t.Fatal(err)
	}
	if version != len(ms) {
		t.Errorf("user_version = %d, want %d", version, len(ms))
	}

	rows, err := s.db.QueryContext(ctx, "SELECT name FROM sqlite_master WHERE type = 'table' ORDER BY name")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var tables []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, n)
	}
	want := []string{"dossier_days", "dossier_guilds", "dossier_members", "dossier_receipts", "enlist_days", "enlist_files", "guild_settings", "raads_scores", "sync_cursor", "sync_seen", "sync_versions", "tallies", "tally_counts", "webhooks"}
	if !slices.Equal(tables, want) {
		t.Errorf("tables = %v, want %v", tables, want)
	}

	var fk int
	if err := s.db.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&fk); err != nil {
		t.Fatal(err)
	}
	if fk != 1 {
		t.Error("foreign_keys is off; tally deletes won't cascade")
	}
}

func TestReopenKeepsDataAndSkipsApplied(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "test.db")

	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.PutWebhook(ctx, Webhook{ChannelID: 1, ID: 2, Token: "tok"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	s, err = Open(ctx, path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer s.Close()
	got, err := s.Webhook(ctx, 1)
	if err != nil {
		t.Fatalf("Webhook after reopen: %v", err)
	}
	if got != (Webhook{ChannelID: 1, ID: 2, Token: "tok"}) {
		t.Errorf("Webhook after reopen = %+v", got)
	}
}

func TestOpenRejectsNewerSchema(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "test.db")
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, "PRAGMA user_version = 999"); err != nil {
		t.Fatal(err)
	}
	s.Close()

	if s, err := Open(ctx, path); err == nil {
		s.Close()
		t.Fatal("Open accepted a database from a newer build")
	}
}

func TestOpenBadPath(t *testing.T) {
	// A directory that doesn't exist: SQLite won't create parent directories.
	path := filepath.Join(t.TempDir(), "missing", "dir", "test.db")
	if s, err := Open(context.Background(), path); err == nil {
		s.Close()
		t.Fatal("Open succeeded on a path whose directory doesn't exist")
	}
}

func TestOpenPathWithURICharacters(t *testing.T) {
	// '#' and '%' would end or corrupt the path in a SQLite URI if not escaped.
	// ('?' isn't allowed in Windows file names, so it isn't tested here.)
	dir := filepath.Join(t.TempDir(), "a#b%20c")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "test#1.db")
	s, err := Open(context.Background(), path)
	if err != nil {
		t.Fatalf("Open(%q): %v", path, err)
	}
	s.Close()
	if _, err := os.Stat(path); err != nil {
		t.Errorf("database not created at the given path: %v", err)
	}
}

func TestURIPath(t *testing.T) {
	if got, want := uriPath("a?b#c%d"), "a%3Fb%23c%25d"; got != want {
		t.Errorf("uriPath = %q, want %q", got, want)
	}
}
