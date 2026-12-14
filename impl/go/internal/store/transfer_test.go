package store

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/disgoorg/snowflake/v2"
)

func TestImportSettingsReplacesTallies(t *testing.T) {
	ctx := context.Background()
	s := openTemp(t)
	if _, err := s.EnsureGuild(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateTally(ctx, 1, dotnet()); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"js", "dotnet"} {
		if _, _, err := s.Increment(ctx, 1, name, 7, t0, 0); err != nil {
			t.Fatal(err)
		}
	}
	js := DefaultTallies()[0]
	js.Header = "New header"
	cats := Tally{Name: "cats", Words: []Word{{Text: "cat"}}, Reaction: "🐈"}
	err := s.ImportSettings(ctx, 1, func(st *Settings, tallies *[]Tally) error {
		if len(*tallies) != 2 {
			t.Errorf("fn got %d tallies, want 2", len(*tallies))
		}
		st.BaseChance = 42
		*tallies = []Tally{js, cats}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.Tallies(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, []Tally{cats, js}) {
		t.Errorf("tallies = %+v", got)
	}
	if counts, err := s.TallyCounts(ctx, 1, "js"); err != nil || len(counts) != 1 {
		t.Errorf("js counts = %v, %v; want kept", counts, err)
	}
	// Deleting dotnet deleted its counts: a new tally of that name starts from zero.
	if err := s.CreateTally(ctx, 1, dotnet()); err != nil {
		t.Fatal(err)
	}
	if counts, err := s.TallyCounts(ctx, 1, "dotnet"); err != nil || len(counts) != 0 {
		t.Errorf("dotnet counts = %v, %v; want none", counts, err)
	}
	if st, _ := s.Settings(ctx, 1); st.BaseChance != 42 {
		t.Errorf("base chance = %d, want 42", st.BaseChance)
	}
}

func TestImportSettingsSavesNothingOnError(t *testing.T) {
	ctx := context.Background()
	s := openTemp(t)
	if _, err := s.EnsureGuild(ctx, 1); err != nil {
		t.Fatal(err)
	}
	tooMany := make([]Tally, MaxTallies+1)
	for i := range tooMany {
		tooMany[i] = Tally{Name: string(rune('a'+i%26)) + string(rune('a'+i/26)), Words: []Word{{Text: "x"}}, Reaction: "🎉"}
	}
	for name, fn := range map[string]func(*Settings, *[]Tally) error{
		"fn fails":       func(st *Settings, _ *[]Tally) error { st.BaseChance = 1; return errors.New("no") },
		"bad settings":   func(st *Settings, _ *[]Tally) error { st.MaxChance = 101; return nil },
		"bad tally":      func(st *Settings, ts *[]Tally) error { st.BaseChance = 1; *ts = []Tally{{Name: "x"}}; return nil },
		"too many":       func(_ *Settings, ts *[]Tally) error { *ts = tooMany; return nil },
		"duplicate name": func(_ *Settings, ts *[]Tally) error { *ts = append(*ts, (*ts)[0]); return nil },
	} {
		t.Run(name, func(t *testing.T) {
			if err := s.ImportSettings(ctx, 1, fn); err == nil {
				t.Fatal("no error")
			}
			st, _ := s.Settings(ctx, 1)
			tallies, _ := s.Tallies(ctx, 1)
			if !reflect.DeepEqual(st, DefaultSettings()) || !reflect.DeepEqual(tallies, DefaultTallies()) {
				t.Errorf("something was saved: %+v %+v", st, tallies)
			}
		})
	}
}

func TestImportData(t *testing.T) {
	ctx := context.Background()
	s := openTemp(t)
	if _, err := s.EnsureGuild(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Increment(ctx, 1, "js", 9, t0, 0); err != nil {
		t.Fatal(err)
	}
	last := time.Unix(t0.Unix()-60, 0)
	counts := []TallyCount{{UserID: 5, Count: 3, Last: last}, {UserID: 2, Count: 1, Last: last}}
	skipped, err := s.ImportData(ctx, 1, DataImport{
		Pause:  &Pause{Forever: true},
		Counts: map[string][]TallyCount{"js": counts, "nope": nil},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(skipped, []string{"nope"}) {
		t.Errorf("skipped = %q", skipped)
	}
	got, err := s.TallyCounts(ctx, 1, "js")
	if err != nil {
		t.Fatal(err)
	}
	want := []TallyCount{counts[1], counts[0]}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("counts = %+v, want %+v", got, want)
	}
	if st, _ := s.Settings(ctx, 1); !st.PausedForever {
		t.Error("not paused")
	}
	board, err := s.Leaderboard(ctx, 1, "js", 5)
	if err != nil || len(board) != 2 || board[0] != (LeaderboardEntry{UserID: snowflake.ID(5), Count: 3}) {
		t.Errorf("leaderboard = %v, %v", board, err)
	}
	// Without a pause, the pause stays.
	if _, err := s.ImportData(ctx, 1, DataImport{}); err != nil {
		t.Fatal(err)
	}
	if st, _ := s.Settings(ctx, 1); !st.PausedForever {
		t.Error("a file without a pause ended it")
	}
	if _, err := s.TallyCounts(ctx, 1, "nope"); !errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
}
