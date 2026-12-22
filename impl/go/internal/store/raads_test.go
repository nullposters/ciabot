package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/disgoorg/snowflake/v2"
)

func wantRaads(t *testing.T, s *Store, guild snowflake.ID, want ...RaadsScore) {
	t.Helper()
	got, err := s.RaadsScores(context.Background(), guild)
	if err != nil || !slices.Equal(got, want) {
		t.Errorf("scores in server %d = %v, %v; want %v", guild, got, err, want)
	}
}

func TestRaads(t *testing.T) {
	ctx := context.Background()
	s := openTemp(t)
	for _, r := range []struct {
		guild, user snowflake.ID
		score       int
	}{{1, 10, 80}, {1, 2, 80}, {1, 3, 0}, {1, 3, 90}, {2, 10, 5}} {
		if err := s.SetRaads(ctx, r.guild, r.user, r.score); err != nil {
			t.Fatal(err)
		}
	}
	for _, bad := range []int{-1, 241} {
		if err := s.SetRaads(ctx, 1, 10, bad); !errors.Is(err, ErrRaadsScore) {
			t.Errorf("SetRaads(%d) = %v, want ErrRaadsScore", bad, err)
		}
	}
	wantRaads(t, s, 1, RaadsScore{2, 80}, RaadsScore{3, 90}, RaadsScore{10, 80})
	board, err := s.RaadsLeaderboard(ctx, 1, 2)
	if want := []RaadsScore{{3, 90}, {2, 80}}; err != nil || !slices.Equal(board, want) {
		t.Errorf("leaderboard = %v, %v; want %v", board, err, want)
	}

	if err := s.DeleteRaads(ctx, 1, 10); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteRaads(ctx, 1, 10); !errors.Is(err, ErrNotFound) {
		t.Errorf("deleting again = %v, want ErrNotFound", err)
	}
	if _, err := s.Raads(ctx, 1, 10); !errors.Is(err, ErrNotFound) {
		t.Errorf("Raads after deleting = %v, want ErrNotFound", err)
	}
	if n, err := s.Raads(ctx, 2, 10); n != 5 || err != nil {
		t.Errorf("the other server's score = %d, %v", n, err)
	}
}

func TestReplaceRaads(t *testing.T) {
	ctx := context.Background()
	s := openTemp(t)
	for _, guild := range []snowflake.ID{1, 2} {
		if err := s.SetRaads(ctx, guild, 7, 50); err != nil {
			t.Fatal(err)
		}
	}
	// One bad score saves nothing and deletes nothing.
	if err := s.ReplaceRaads(ctx, 1, []RaadsScore{{8, 1}, {9, 241}}); !errors.Is(err, ErrRaadsScore) {
		t.Errorf("err = %v, want ErrRaadsScore", err)
	}
	wantRaads(t, s, 1, RaadsScore{7, 50})
	if err := s.ReplaceRaads(ctx, 1, []RaadsScore{{9, 240}, {8, 0}}); err != nil {
		t.Fatal(err)
	}
	wantRaads(t, s, 1, RaadsScore{8, 0}, RaadsScore{9, 240})
	if err := s.ReplaceRaads(ctx, 1, nil); err != nil {
		t.Fatal(err)
	}
	wantRaads(t, s, 1)
	wantRaads(t, s, 2, RaadsScore{7, 50})
}

func TestImportDataRaads(t *testing.T) {
	ctx := context.Background()
	s := openTemp(t)
	if err := s.ReplaceRaads(ctx, 1, []RaadsScore{{7, 50}, {8, 60}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ImportData(ctx, 1, DataImport{Raads: []RaadsScore{{8, 0}, {9, 70}}}); err != nil {
		t.Fatal(err)
	}
	// A bad score rolls back the rest of the import.
	if _, err := s.ImportData(ctx, 1, DataImport{Pause: &Pause{Forever: true}, Raads: []RaadsScore{{7, 1}, {8, -1}}}); !errors.Is(err, ErrRaadsScore) {
		t.Errorf("err = %v, want ErrRaadsScore", err)
	}
	if st, _ := s.Settings(ctx, 1); st.PausedForever {
		t.Error("a failed import paused the server")
	}
	// Another bot's push (Exact) doesn't carry scores here yet, so it must not delete them.
	if _, err := s.ImportData(ctx, 1, DataImport{Exact: true}); err != nil {
		t.Fatal(err)
	}
	wantRaads(t, s, 1, RaadsScore{7, 50}, RaadsScore{8, 0}, RaadsScore{9, 70})
}

// A database from before RAADS-R scores keeps what it has and gets the new table.
func TestRaadsMigrationOnExistingDatabase(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "test.db")
	ms, err := migrations()
	if err != nil {
		t.Fatal(err)
	}
	before := slices.IndexFunc(ms, func(m migration) bool { return strings.HasSuffix(m.name, "_raads.sql") })
	if before < 1 {
		t.Fatalf("the RAADS-R migration is at %d", before)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range ms[:before] {
		if _, err := db.ExecContext(ctx, m.sql); err != nil {
			t.Fatal(err)
		}
	}
	// PRAGMA takes no bound parameters.
	if _, err := db.ExecContext(ctx, "PRAGMA user_version = "+ms[before-1].name[:4]+`;
		INSERT INTO tallies (guild_id, name, words, reaction) VALUES (1, 'cats', '[{"text":"cat"}]', '🐈');
		INSERT INTO tally_counts (guild_id, tally, user_id, count, last_at) VALUES (1, 'cats', 7, 3, 1700000000);`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if counts, err := s.TallyCounts(ctx, 1, "cats"); err != nil || len(counts) != 1 || counts[0].Count != 3 {
		t.Errorf("counts after migrating = %+v, %v", counts, err)
	}
	wantRaads(t, s, 1)
	if err := s.SetRaads(ctx, 1, 7, 0); err != nil {
		t.Fatal(err)
	}
	wantRaads(t, s, 1, RaadsScore{7, 0})
}
