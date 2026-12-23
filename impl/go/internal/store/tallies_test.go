package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/disgoorg/snowflake/v2"
)

var t0 = time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

func dotnet() Tally {
	return Tally{
		Name:     "dotnet",
		Words:    []Word{{Text: ".net"}, {Text: "dotnet"}},
		Reaction: "<:dotnet:123456789012345678>",
		Header:   "Here's the kings of Microsoft",
	}
}

func TestDefaultTallies(t *testing.T) {
	want := []Tally{{
		Name:     "js",
		Words:    []Word{{Text: "js", Mode: MatchSubstring}},
		Reaction: "\U0001F1E7\U0001F1E6\U0001F1E9", // regional indicators B, A, D
		Header:   "Biggest JS enjoyers",
		SkipURLs: true,
	}}
	got := DefaultTallies()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("DefaultTallies() = %+v, want %+v", got, want)
	}
	for _, tl := range got {
		if err := tl.Validate(); err != nil {
			t.Errorf("default tally %q doesn't validate: %v", tl.Name, err)
		}
	}
}

func TestTallyValidate(t *testing.T) {
	tests := []struct {
		name    string
		edit    func(*Tally)
		wantErr string
	}{
		{"valid", func(*Tally) {}, ""},
		{"cooldown", func(tl *Tally) { tl.Cooldown = time.Hour }, ""},
		{"no header", func(tl *Tally) { tl.Header = "" }, ""},
		{"upper-case name", func(tl *Tally) { tl.Name = "DotNet" }, "must be 1-32 lower-case"},
		{"empty name", func(tl *Tally) { tl.Name = "" }, "must be 1-32 lower-case"},
		{"name with space", func(tl *Tally) { tl.Name = "dot net" }, "must be 1-32 lower-case"},
		{"name too long", func(tl *Tally) { tl.Name = strings.Repeat("a", 33) }, "must be 1-32 lower-case"},
		{"no words", func(tl *Tally) { tl.Words = nil }, "at least one word"},
		{"duplicate word", func(tl *Tally) { tl.Words = []Word{{Text: "net"}, {Text: "NET"}} }, "listed twice"},
		{"bad mode", func(tl *Tally) { tl.Words = []Word{{Text: "x", Mode: "glob"}} }, "unknown match mode"},
		{"no reaction", func(tl *Tally) { tl.Reaction = " " }, "needs a reaction"},
		{"reaction too long", func(tl *Tally) { tl.Reaction = strings.Repeat("x", MaxReactionLen+1) }, "reaction is longer"},
		{"header too long", func(tl *Tally) { tl.Header = strings.Repeat("x", MaxTallyHeader+1) }, "header is longer"},
		{"negative cooldown", func(tl *Tally) { tl.Cooldown = -time.Second }, "can't be negative"},
		{"cooldown too long", func(tl *Tally) { tl.Cooldown = MaxTallyCooldown + time.Second }, "cooldown is longer"},
		{"fractional cooldown", func(tl *Tally) { tl.Cooldown = 1500 * time.Millisecond }, "whole seconds"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tl := dotnet()
			tt.edit(&tl)
			err := tl.Validate()
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("Validate() = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Validate() = %v, want error containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestTallyCRUD(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()

	want := dotnet()
	want.Cooldown = 90 * time.Second
	if err := s.CreateTally(ctx, guild, want); err != nil {
		t.Fatal(err)
	}
	got, err := s.Tally(ctx, guild, "dotnet")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Tally() = %+v, want %+v", got, want)
	}

	// Duplicate name in the same guild.
	if err := s.CreateTally(ctx, guild, dotnet()); !errors.Is(err, ErrExists) {
		t.Errorf("second CreateTally err = %v, want ErrExists", err)
	}
	// Same name in another guild is fine.
	if err := s.CreateTally(ctx, guild+1, dotnet()); err != nil {
		t.Errorf("CreateTally in another guild: %v", err)
	}

	updated := want
	updated.Words = []Word{{Text: "csharp"}, {Text: "c#", Mode: MatchSubstring}}
	updated.Reaction = "🟣"
	updated.Header = "New header"
	updated.Cooldown = 0
	updated.SkipURLs = true
	if err := s.UpdateTally(ctx, guild, updated); err != nil {
		t.Fatal(err)
	}
	got, err = s.Tally(ctx, guild, "dotnet")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, updated) {
		t.Errorf("after update Tally() = %+v, want %+v", got, updated)
	}
	other, err := s.Tally(ctx, guild+1, "dotnet")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(other, dotnet()) {
		t.Errorf("update leaked into another guild: %+v", other)
	}

	if err := s.DeleteTally(ctx, guild, "dotnet"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Tally(ctx, guild, "dotnet"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Tally after delete err = %v, want ErrNotFound", err)
	}
}

func TestTallyNotFound(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()
	checks := map[string]error{
		"Tally":       func() error { _, err := s.Tally(ctx, guild, "nope"); return err }(),
		"UpdateTally": s.UpdateTally(ctx, guild, Tally{Name: "nope", Words: []Word{{Text: "x"}}, Reaction: "x"}),
		"DeleteTally": s.DeleteTally(ctx, guild, "nope"),
		"ResetTally":  s.ResetTally(ctx, guild, "nope"),
		"Increment":   func() error { _, _, err := s.Increment(ctx, guild, "nope", 1, t0, 0); return err }(),
		"Leaderboard": func() error { _, err := s.Leaderboard(ctx, guild, "nope", 10); return err }(),
	}
	for name, err := range checks {
		if !errors.Is(err, ErrNotFound) {
			t.Errorf("%s err = %v, want ErrNotFound", name, err)
		}
	}
}

func TestCreateTallyRejectsInvalid(t *testing.T) {
	s := openTemp(t)
	bad := dotnet()
	bad.Name = "Bad Name"
	if err := s.CreateTally(context.Background(), guild, bad); err == nil {
		t.Fatal("CreateTally accepted an invalid tally")
	}
	if err := s.UpdateTally(context.Background(), guild, bad); err == nil {
		t.Fatal("UpdateTally accepted an invalid tally")
	}
}

func TestTalliesListedByName(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()

	empty, err := s.Tallies(ctx, guild)
	if err != nil {
		t.Fatal(err)
	}
	if empty == nil || len(empty) != 0 {
		t.Errorf("Tallies() with none = %#v, want empty non-nil slice", empty)
	}

	for _, name := range []string{"zig", "dotnet", "go"} {
		tl := dotnet()
		tl.Name = name
		if err := s.CreateTally(ctx, guild, tl); err != nil {
			t.Fatal(err)
		}
	}
	tl := dotnet()
	tl.Name = "rust"
	if err := s.CreateTally(ctx, guild+1, tl); err != nil {
		t.Fatal(err)
	}

	got, err := s.Tallies(ctx, guild)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tl := range got {
		names = append(names, tl.Name)
	}
	if !reflect.DeepEqual(names, []string{"dotnet", "go", "zig"}) {
		t.Errorf("tally names = %v, want [dotnet go zig]", names)
	}
}

func TestIncrementCountsOncePerCall(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()
	if err := s.CreateTally(ctx, guild, dotnet()); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 3; i++ {
		n, counted, err := s.Increment(ctx, guild, "dotnet", 42, t0.Add(time.Duration(i)*time.Second), 0)
		if err != nil {
			t.Fatal(err)
		}
		if !counted || n != i {
			t.Errorf("call %d: Increment = (%d, %v), want (%d, true)", i, n, counted, i)
		}
	}
	n, _, err := s.Increment(ctx, guild, "dotnet", 43, t0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("other user's count = %d, want 1", n)
	}
}

func TestIncrementCooldown(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()
	tl := dotnet()
	tl.Cooldown = time.Minute
	if err := s.CreateTally(ctx, guild, tl); err != nil {
		t.Fatal(err)
	}

	steps := []struct {
		at          time.Time
		wantCount   int
		wantCounted bool
	}{
		{t0, 1, true},
		{t0.Add(30 * time.Second), 1, false},  // inside the cooldown
		{t0.Add(59 * time.Second), 1, false},  // still inside
		{t0.Add(60 * time.Second), 2, true},   // cooldown over, measured from the last counted message
		{t0.Add(100 * time.Second), 2, false}, // 40s after the last counted one
	}
	for i, st := range steps {
		n, counted, err := s.Increment(ctx, guild, "dotnet", 42, st.at, 0)
		if err != nil {
			t.Fatal(err)
		}
		if n != st.wantCount || counted != st.wantCounted {
			t.Errorf("step %d: Increment = (%d, %v), want (%d, %v)", i, n, counted, st.wantCount, st.wantCounted)
		}
	}

	// The cooldown is per user.
	n, counted, err := s.Increment(ctx, guild, "dotnet", 43, t0.Add(time.Second), 0)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 || !counted {
		t.Errorf("other user: Increment = (%d, %v), want (1, true)", n, counted)
	}
}

func TestLeaderboard(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()
	if err := s.CreateTally(ctx, guild, dotnet()); err != nil {
		t.Fatal(err)
	}
	other := dotnet()
	other.Name = "go"
	if err := s.CreateTally(ctx, guild, other); err != nil {
		t.Fatal(err)
	}

	inc := func(tally string, user snowflake.ID, times int, at time.Time) {
		t.Helper()
		for range times {
			if _, _, err := s.Increment(ctx, guild, tally, user, at, 0); err != nil {
				t.Fatal(err)
			}
		}
	}
	inc("dotnet", 10, 2, t0.Add(5*time.Second))
	inc("dotnet", 20, 5, t0)
	inc("dotnet", 30, 2, t0.Add(1*time.Second)) // ties with 10, got there first
	inc("dotnet", 40, 1, t0)
	inc("go", 50, 9, t0) // different tally

	got, err := s.Leaderboard(ctx, guild, "dotnet", 3)
	if err != nil {
		t.Fatal(err)
	}
	want := []LeaderboardEntry{{UserID: 20, Count: 5}, {UserID: 30, Count: 2}, {UserID: 10, Count: 2}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Leaderboard(3) = %+v, want %+v", got, want)
	}

	all, err := s.Leaderboard(ctx, guild, "dotnet", 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 4 {
		t.Errorf("Leaderboard(100) has %d entries, want 4", len(all))
	}

	none, err := s.Leaderboard(ctx, guild, "dotnet", 0)
	if err != nil {
		t.Fatal(err)
	}
	if none == nil || len(none) != 0 {
		t.Errorf("Leaderboard(0) = %#v, want empty non-nil slice", none)
	}
}

func TestLeaderboardTieOnTimeUsesUserID(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()
	if err := s.CreateTally(ctx, guild, dotnet()); err != nil {
		t.Fatal(err)
	}
	for _, u := range []snowflake.ID{9, 3, 7} {
		if _, _, err := s.Increment(ctx, guild, "dotnet", u, t0, 0); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.Leaderboard(ctx, guild, "dotnet", 10)
	if err != nil {
		t.Fatal(err)
	}
	want := []LeaderboardEntry{{3, 1}, {7, 1}, {9, 1}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Leaderboard = %+v, want %+v", got, want)
	}
}

func TestResetTallyKeepsConfig(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()
	if err := s.CreateTally(ctx, guild, dotnet()); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Increment(ctx, guild, "dotnet", 42, t0, 0); err != nil {
		t.Fatal(err)
	}
	if err := s.ResetTally(ctx, guild, "dotnet"); err != nil {
		t.Fatal(err)
	}
	board, err := s.Leaderboard(ctx, guild, "dotnet", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(board) != 0 {
		t.Errorf("leaderboard after reset = %+v, want empty", board)
	}
	got, err := s.Tally(ctx, guild, "dotnet")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, dotnet()) {
		t.Errorf("tally config changed by reset: %+v", got)
	}
	n, _, err := s.Increment(ctx, guild, "dotnet", 42, t0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("count after reset + 1 = %d, want 1", n)
	}
}

func TestDeleteTallyRemovesCounts(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()
	if err := s.CreateTally(ctx, guild, dotnet()); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Increment(ctx, guild, "dotnet", 42, t0, 0); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteTally(ctx, guild, "dotnet"); err != nil {
		t.Fatal(err)
	}
	// Recreating the tally must not bring old counts back.
	if err := s.CreateTally(ctx, guild, dotnet()); err != nil {
		t.Fatal(err)
	}
	var rows int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM tally_counts").Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Errorf("%d count rows survived the delete", rows)
	}
}

func TestUpdateTallyKeepsCounts(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()
	if err := s.CreateTally(ctx, guild, dotnet()); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Increment(ctx, guild, "dotnet", 42, t0, 0); err != nil {
		t.Fatal(err)
	}
	tl := dotnet()
	tl.Header = "changed"
	if err := s.UpdateTally(ctx, guild, tl); err != nil {
		t.Fatal(err)
	}
	board, err := s.Leaderboard(ctx, guild, "dotnet", 10)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(board, []LeaderboardEntry{{42, 1}}) {
		t.Errorf("leaderboard after update = %+v", board)
	}
}

func TestCreateTallyCap(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()
	for i := range MaxTallies {
		tl := dotnet()
		tl.Name = fmt.Sprintf("t%d", i)
		if err := s.CreateTally(ctx, guild, tl); err != nil {
			t.Fatalf("tally %d: %v", i, err)
		}
	}
	if err := s.CreateTally(ctx, guild, dotnet()); !errors.Is(err, ErrTooManyTallies) {
		t.Fatalf("err = %v, want ErrTooManyTallies", err)
	}
	// The cap is per server.
	if err := s.CreateTally(ctx, guild+1, dotnet()); err != nil {
		t.Fatalf("other guild: %v", err)
	}
}

func TestModifyTally(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()
	if err := s.CreateTally(ctx, guild, dotnet()); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Increment(ctx, guild, "dotnet", 7, t0, 0); err != nil {
		t.Fatal(err)
	}

	t.Run("saves the change and keeps counts", func(t *testing.T) {
		got, err := s.ModifyTally(ctx, guild, "dotnet", func(tl *Tally) error {
			tl.Words = append(tl.Words, Word{Text: "c#"})
			tl.Name = "renamed" // ignored: names can't change
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		want := dotnet()
		want.Words = append(want.Words, Word{Text: "c#"})
		if !reflect.DeepEqual(got, want) {
			t.Errorf("ModifyTally() = %+v, want %+v", got, want)
		}
		if stored, _ := s.Tally(ctx, guild, "dotnet"); !reflect.DeepEqual(stored, want) {
			t.Errorf("stored %+v, want %+v", stored, want)
		}
		if _, err := s.Tally(ctx, guild, "renamed"); !errors.Is(err, ErrNotFound) {
			t.Errorf("tally was renamed: %v", err)
		}
		board, _ := s.Leaderboard(ctx, guild, "dotnet", 10)
		if !reflect.DeepEqual(board, []LeaderboardEntry{{UserID: 7, Count: 1}}) {
			t.Errorf("leaderboard = %v, want the count kept", board)
		}
	})
	t.Run("fn error saves nothing", func(t *testing.T) {
		before, _ := s.Tally(ctx, guild, "dotnet")
		boom := errors.New("boom")
		_, err := s.ModifyTally(ctx, guild, "dotnet", func(tl *Tally) error {
			tl.Header = "changed"
			return boom
		})
		if !errors.Is(err, boom) {
			t.Errorf("err = %v, want boom", err)
		}
		if after, _ := s.Tally(ctx, guild, "dotnet"); !reflect.DeepEqual(before, after) {
			t.Errorf("tally changed: %+v", after)
		}
	})
	t.Run("invalid result saves nothing", func(t *testing.T) {
		_, err := s.ModifyTally(ctx, guild, "dotnet", func(tl *Tally) error {
			tl.Words = nil
			return nil
		})
		if err == nil || !strings.Contains(err.Error(), "at least one word") {
			t.Errorf("err = %v, want a validation error", err)
		}
		if after, _ := s.Tally(ctx, guild, "dotnet"); len(after.Words) != 3 {
			t.Errorf("words = %v, want unchanged", after.Words)
		}
	})
	t.Run("missing tally", func(t *testing.T) {
		_, err := s.ModifyTally(ctx, guild, "nope", func(*Tally) error { return nil })
		if !errors.Is(err, ErrNotFound) {
			t.Errorf("err = %v, want ErrNotFound", err)
		}
	})
}

func TestIncrementCooldownCountsFractions(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()
	tl := dotnet()
	tl.Cooldown = 2 * time.Second
	if err := s.CreateTally(ctx, guild, tl); err != nil {
		t.Fatal(err)
	}
	first := t0.Add(900 * time.Millisecond)
	for _, st := range []struct {
		after time.Duration
		want  bool
	}{{0, true}, {1100 * time.Millisecond, false}, {1999 * time.Millisecond, false}, {2 * time.Second, true}} {
		_, counted, err := s.Increment(ctx, guild, "dotnet", 42, first.Add(st.after), 0)
		if err != nil {
			t.Fatal(err)
		}
		if counted != st.want {
			t.Errorf("%v after the first: counted = %v, want %v", st.after, counted, st.want)
		}
	}
	// Data files and sync keep whole seconds.
	if got, err := s.TallyCounts(ctx, guild, "dotnet"); err != nil || len(got) != 1 || !got[0].Last.Equal(t0.Add(2*time.Second)) {
		t.Errorf("counts = %+v, %v; want the last at %v", got, err, t0.Add(2*time.Second))
	}
}

// A count from another bot sets the time the cooldown runs from, fractions included.
func TestCooldownAfterAnotherBotsCount(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()
	tl := dotnet()
	tl.Cooldown = 2 * time.Second
	if err := s.CreateTally(ctx, guild, tl); err != nil {
		t.Fatal(err)
	}
	at := t0.Add(900 * time.Millisecond)
	if err := s.ApplySync(ctx, guild, func(tx *SyncTx) error {
		_, err := tx.AddCount("dotnet", 42, at, 1)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, counted, err := s.Increment(ctx, guild, "dotnet", 42, at.Add(1500*time.Millisecond), 2); err != nil || counted {
		t.Errorf("1.5s later: counted = %v (%v)", counted, err)
	}
	if _, counted, err := s.Increment(ctx, guild, "dotnet", 42, at.Add(2*time.Second), 3); err != nil || !counted {
		t.Errorf("2s later: counted = %v (%v)", counted, err)
	}
}

// An older message handled late doesn't move the last counted time back.
func TestIncrementKeepsTheLatestTime(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()
	if err := s.CreateTally(ctx, guild, dotnet()); err != nil {
		t.Fatal(err)
	}
	for _, at := range []time.Time{t0.Add(time.Hour), t0} {
		if _, _, err := s.Increment(ctx, guild, "dotnet", 42, at, 0); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.TallyCounts(ctx, guild, "dotnet")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Count != 2 || !got[0].Last.Equal(t0.Add(time.Hour)) {
		t.Errorf("counts = %+v, want 2 at %v", got, t0.Add(time.Hour))
	}
}

// Times stored in seconds become milliseconds, and cached webhooks are looked up again.
func TestMillisMigrationOnExistingDatabase(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "test.db")
	ms, err := migrations()
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range ms[:5] {
		if _, err := db.ExecContext(ctx, m.sql); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(ctx, `PRAGMA user_version = 5;
		INSERT INTO tallies (guild_id, name, words, reaction) VALUES (1, 'cats', '[{"text":"cat"}]', '🐈');
		INSERT INTO tally_counts (guild_id, tally, user_id, count, last_at) VALUES (1, 'cats', 7, 3, 1700000000);
		INSERT INTO webhooks (channel_id, webhook_id, token) VALUES (2, 3, 'token');`); err != nil {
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
	if got, err := s.TallyCounts(ctx, 1, "cats"); err != nil || len(got) != 1 || got[0].Count != 3 || got[0].Last.Unix() != 1700000000 {
		t.Errorf("counts after migrating = %+v, %v", got, err)
	}
	if w, err := s.Webhook(ctx, 2); !errors.Is(err, ErrNotFound) {
		t.Errorf("cached webhook after migrating = %v, %v; want none", w, err)
	}
}
