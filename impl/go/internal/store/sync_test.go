package store

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/disgoorg/snowflake/v2"
)

// heard collects the changes a store reports.
func heard(s *Store) *[]Change {
	var got []Change
	s.SetListener(func(_ snowflake.ID, c Change) { got = append(got, c) })
	return &got
}

func TestIncrementRemembersTheMessage(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()
	const guild = snowflake.ID(1)
	if err := s.CreateTally(ctx, guild, dotnet()); err != nil {
		t.Fatal(err)
	}
	got := heard(s)

	n, counted, err := s.Increment(ctx, guild, "dotnet", 42, t0, 500)
	if err != nil || !counted || n != 1 {
		t.Fatalf("first: count %d, counted %t, err %v", n, counted, err)
	}
	// The same message again, as when another bot's count event got here first.
	n, counted, err = s.Increment(ctx, guild, "dotnet", 42, t0, 500)
	if err != nil || counted || n != 1 {
		t.Errorf("again: count %d, counted %t, err %v; want 1, false", n, counted, err)
	}
	want := []Change{{Kind: ChangeCount, Tally: "dotnet", User: 42, Message: 500, At: t0}}
	if !reflect.DeepEqual(*got, want) {
		t.Errorf("heard %+v, want %+v", *got, want)
	}
}

func TestAddCount(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()
	const guild = snowflake.ID(1)
	tally := dotnet()
	tally.Cooldown = time.Hour
	if err := s.CreateTally(ctx, guild, tally); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Increment(ctx, guild, "dotnet", 42, t0, 500); err != nil {
		t.Fatal(err)
	}
	got := heard(s)

	add := func(tally string, at time.Time, message snowflake.ID) (counted bool, err error) {
		err = s.ApplySync(ctx, guild, func(tx *SyncTx) error {
			counted, err = tx.AddCount(tally, 42, at, message)
			return err
		})
		return counted, err
	}

	// Inside the cooldown, and earlier than the last count: it still adds, and the later time stays.
	counted, err := add("dotnet", t0.Add(-time.Minute), 501)
	if err != nil || !counted {
		t.Fatalf("counted %t, err %v", counted, err)
	}
	// A message this bot counted itself, and one already added, add nothing.
	for _, message := range []snowflake.ID{500, 501} {
		if counted, err := add("dotnet", t0, message); err != nil || counted {
			t.Errorf("message %d: counted %t, err %v; want false", message, counted, err)
		}
	}
	counts, err := s.TallyCounts(ctx, guild, "dotnet")
	if err != nil {
		t.Fatal(err)
	}
	if want := []TallyCount{{UserID: 42, Count: 2, Last: time.Unix(t0.Unix(), 0)}}; !reflect.DeepEqual(counts, want) {
		t.Errorf("counts = %+v, want %+v", counts, want)
	}
	if _, err := add("nope", t0, 502); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown tally: err = %v, want ErrNotFound", err)
	}
	if len(*got) != 0 {
		t.Errorf("counts from other bots were reported as changes: %+v", *got)
	}
}

func TestChangesAreReported(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()
	const guild = snowflake.ID(1)
	if _, err := s.EnsureGuild(ctx, guild); err != nil {
		t.Fatal(err)
	}
	got := heard(s)
	step := func(name string, want []Change, do func() error) {
		t.Helper()
		*got = nil
		if err := do(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !reflect.DeepEqual(*got, want) && (len(*got) > 0 || len(want) > 0) {
			t.Errorf("%s: heard %+v, want %+v", name, *got, want)
		}
	}
	settings, pause := []Change{{Kind: ChangeSettings}}, []Change{{Kind: ChangePause}}

	step("a setting", settings, func() error {
		_, err := s.UpdateSettings(ctx, guild, func(st *Settings) error { st.BaseChance = 30; return nil })
		return err
	})
	step("the pause", pause, func() error {
		_, err := s.UpdateSettings(ctx, guild, func(st *Settings) error { st.PausedForever = true; return nil })
		return err
	})
	step("nothing", nil, func() error {
		_, err := s.UpdateSettings(ctx, guild, func(*Settings) error { return nil })
		return err
	})
	step("a new tally", settings, func() error { return s.CreateTally(ctx, guild, dotnet()) })
	step("a changed tally", settings, func() error {
		_, err := s.ModifyTally(ctx, guild, "dotnet", func(t *Tally) error { t.Header = "x"; return nil })
		return err
	})
	step("a reset", []Change{{Kind: ChangeCounts, Tally: "dotnet"}}, func() error { return s.ResetTally(ctx, guild, "dotnet") })
	step("imported data", []Change{{Kind: ChangePause}, {Kind: ChangeCounts, Tally: "dotnet"}}, func() error {
		_, err := s.ImportData(ctx, guild, DataImport{Pause: &Pause{}, Counts: map[string][]TallyCount{"dotnet": nil, "nope": nil}})
		return err
	})
	// Its counts too: if a tally of the same name is made before this is sent, the others have to
	// hear that it starts at zero.
	gone := []Change{{Kind: ChangeSettings}, {Kind: ChangeCounts, Tally: "dotnet"}}
	step("a deleted tally", gone, func() error { return s.DeleteTally(ctx, guild, "dotnet") })
	step("imported settings", settings, func() error {
		return s.ImportSettings(ctx, guild, func(*Settings, *[]Tally) error { return nil })
	})
	step("a tally again", settings, func() error { return s.CreateTally(ctx, guild, dotnet()) })
	step("imported settings without the tally", gone, func() error {
		return s.ImportSettings(ctx, guild, func(_ *Settings, tallies *[]Tally) error {
			*tallies = slices.DeleteFunc(*tallies, func(t Tally) bool { return t.Name == "dotnet" })
			return nil
		})
	})
	step("a score", []Change{{Kind: ChangeRaads, User: 7}}, func() error { return s.SetRaads(ctx, guild, 7, 50) })
	step("a deleted score", []Change{{Kind: ChangeRaads, User: 7}}, func() error { return s.DeleteRaads(ctx, guild, 7) })
	step("no score to delete", nil, func() error {
		if err := s.DeleteRaads(ctx, guild, 7); !errors.Is(err, ErrNotFound) {
			t.Errorf("err = %v", err)
		}
		return nil
	})
	opened := Change{Kind: ChangeDossier, User: 7}
	for _, want := range [][]Change{{opened}, nil} { // the second time, they have a file
		step("enlisting", want, func() error { _, err := s.Enlist(ctx, guild, 7, enlistNow); return err })
	}
	record := EnlistRecord{User: 7, Message: 500, Day: EnlistDay(enlistNow), Totals: EnlistTotals{Messages: 1}}
	for _, want := range [][]Change{{{Kind: ChangeRecord, Record: &record}}, nil} { // once per message
		step("a recorded message", want, func() error { _, err := s.RecordEnlisted(ctx, guild, record, enlistNow); return err })
	}
	deleted := Change{Kind: ChangeDossier, User: 7, Days: true}
	for _, want := range [][]Change{{deleted}, nil} {
		step("a deleted dossier", want, func() error { _, err := s.DeleteEnlistFile(ctx, guild, 7); return err })
	}
	step("imported people", []Change{deleted, {Kind: ChangeRaads, User: 8}}, func() error {
		_, err := s.ImportData(ctx, guild, DataImport{Files: []EnlistFile{{User: 7, Enlisted: enlistNow}}, Raads: []RaadsScore{{8, 1}}})
		return err
	})
	step("a quiet change", nil, func() error {
		_, err := s.UpdateSettings(Quiet(ctx), guild, func(st *Settings) error { st.BaseChance = 40; return nil })
		return err
	})
	step("a failed change", nil, func() error {
		_, err := s.UpdateSettings(ctx, guild, func(st *Settings) error { st.BaseChance = 500; return nil })
		if err == nil {
			t.Error("invalid settings were saved")
		}
		return nil
	})
}

func TestNewServerDefaultsAreNotReported(t *testing.T) {
	// A bot that joins a synced server late must not overwrite the others with its defaults.
	s := openTemp(t)
	got := heard(s)
	if _, err := s.EnsureGuild(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	if len(*got) != 0 {
		t.Errorf("heard %+v, want nothing", *got)
	}
}

func TestImportDataExactClearsOtherTallies(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()
	const guild = snowflake.ID(1)
	other := dotnet()
	other.Name = "other"
	for _, tally := range []Tally{dotnet(), other} {
		if err := s.CreateTally(ctx, guild, tally); err != nil {
			t.Fatal(err)
		}
		if _, _, err := s.Increment(ctx, guild, tally.Name, 42, t0, 0); err != nil {
			t.Fatal(err)
		}
	}
	d := DataImport{Counts: map[string][]TallyCount{"dotnet": {{UserID: 7, Count: 3, Last: t0}}}, Exact: true}
	if _, err := s.ImportData(ctx, guild, d); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]int{"dotnet": 1, "other": 0} {
		counts, err := s.TallyCounts(ctx, guild, name)
		if err != nil || len(counts) != want {
			t.Errorf("%s: %d counts, err %v; want %d", name, len(counts), err, want)
		}
	}
}

func versionOf(t *testing.T, s *Store, guild snowflake.ID, thing string) (v SyncVersion, known bool) {
	t.Helper()
	err := s.ApplySync(t.Context(), guild, func(tx *SyncTx) (err error) {
		v, known, err = tx.Version(thing)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return v, known
}

func TestSyncVersionsAndCursor(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()
	const guild = snowflake.ID(1)

	v := SyncVersion{Message: 900, Position: 2}
	if got, ok := versionOf(t, s, guild, "pause"); ok {
		t.Fatalf("a version before any was set: %+v", got)
	}
	if err := s.ApplySync(ctx, guild, func(tx *SyncTx) error { return tx.SetVersion("pause", v) }); err != nil {
		t.Fatal(err)
	}
	if got, ok := versionOf(t, s, guild, "pause"); !ok || got != v {
		t.Errorf("version = %+v, known %t; want %+v", got, ok, v)
	}
	if _, ok := versionOf(t, s, guild+1, "pause"); ok {
		t.Error("another server has the version")
	}
	for _, c := range []struct {
		a, b SyncVersion
		want bool
	}{
		{SyncVersion{900, 3}, v, true},
		{SyncVersion{901, 0}, v, true},
		{v, v, false},
		{SyncVersion{900, 1}, v, false},
		{SyncVersion{899, 9}, v, false},
	} {
		if got := c.a.After(c.b); got != c.want {
			t.Errorf("%+v after %+v = %t, want %t", c.a, c.b, got, c.want)
		}
	}

	if _, ok, err := s.SyncCursor(ctx, guild); err != nil || ok {
		t.Fatalf("a cursor before any was set: ok %t, err %v", ok, err)
	}
	for _, id := range []snowflake.ID{50, 80, 60} { // it never moves back
		if err := s.SetSyncCursor(ctx, guild, id); err != nil {
			t.Fatal(err)
		}
	}
	if got, ok, err := s.SyncCursor(ctx, guild); err != nil || !ok || got != 80 {
		t.Errorf("cursor = %d, ok %t, err %v; want 80", got, ok, err)
	}
}

func TestForgetSeen(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()
	message := func(id snowflake.ID) SeenMessage { return SeenMessage{Kind: SeenSync, Message: id} }
	err := s.ApplySync(ctx, 1, func(tx *SyncTx) error { return errors.Join(tx.Remember(message(100)), tx.Remember(message(200))) })
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ForgetSeen(ctx, 200); err != nil {
		t.Fatal(err)
	}
	err = s.ApplySync(ctx, 1, func(tx *SyncTx) error {
		for id, want := range map[snowflake.ID]bool{100: false, 200: true} {
			if seen, err := tx.Seen(message(id)); err != nil || seen != want {
				t.Errorf("message %d: seen %t, err %v; want %t", id, seen, err, want)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestTallyKeepsItsTopic(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()
	const guild = snowflake.ID(1)
	// A topic alone is enough: another bot counts by it, this one keeps it.
	tally := Tally{Name: "cats", Reaction: "🐈", Topic: []string{"cats and kittens", "my cat"}, TopicThreshold: 50}
	if err := s.CreateTally(ctx, guild, tally); err != nil {
		t.Fatal(err)
	}
	got, err := s.Tally(ctx, guild, "cats")
	if err != nil {
		t.Fatal(err)
	}
	tally.Words = []Word{}
	if got.Words == nil {
		got.Words = []Word{}
	}
	if !reflect.DeepEqual(got, tally) {
		t.Errorf("tally = %+v, want %+v", got, tally)
	}
	for name, bad := range map[string]Tally{
		"neither words nor topic": {Name: "x", Reaction: "🐈"},
		"a blank example":         {Name: "x", Reaction: "🐈", Topic: []string{" "}},
		"a duplicate example":     {Name: "x", Reaction: "🐈", Topic: []string{"a", "a"}},
		"a threshold over 100":    {Name: "x", Reaction: "🐈", Topic: []string{"a"}, TopicThreshold: 101},
		"21 examples":             {Name: "x", Reaction: "🐈", Topic: make([]string, 21)},
	} {
		if err := bad.Validate(); err == nil {
			t.Errorf("%s: valid, want refused", name)
		}
	}
}

// A step that fails is undone, and what the transaction did besides stays; if the transaction
// fails, nothing does.
func TestApplySyncUndoes(t *testing.T) {
	s := openTemp(t)
	ctx := t.Context()
	const guild snowflake.ID = 1
	if err := s.CreateTally(ctx, guild, dotnet()); err != nil {
		t.Fatal(err)
	}
	before, err := s.Settings(ctx, guild)
	if err != nil {
		t.Fatal(err)
	}
	changes := heard(s)
	repeated := TallyCount{UserID: 1, Count: 2, Last: t0}
	boom := errors.New("boom")
	for _, end := range []error{nil, boom} {
		err := s.ApplySync(ctx, guild, func(tx *SyncTx) error {
			if err := tx.SetVersion("pause", SyncVersion{Message: 7}); err != nil {
				return err
			}
			err := tx.Try(func() error {
				if err := tx.ImportSettings(func(st *Settings, _ *[]Tally) error { st.BaseChance = 33; return nil }); err != nil {
					return err
				}
				return tx.ImportData(DataImport{Counts: map[string][]TallyCount{"dotnet": {repeated, repeated}}, Exact: true})
			})
			if err == nil {
				t.Error("invalid counts applied")
			}
			return end
		})
		if !errors.Is(err, end) {
			t.Fatalf("err = %v, want %v", err, end)
		}
		if got, err := s.Settings(ctx, guild); err != nil || !reflect.DeepEqual(got, before) {
			t.Errorf("settings changed: %+v, %v", got, err)
		}
		if _, known := versionOf(t, s, guild, "pause"); known != (end == nil) {
			t.Errorf("ended with %v: version known = %t", end, known)
		}
		if _, err := s.db.ExecContext(ctx, "DELETE FROM sync_versions"); err != nil {
			t.Fatal(err)
		}
	}
	if len(*changes) != 0 {
		t.Errorf("applying was reported as changes: %v", *changes)
	}
}

// Still never runs between a change being saved and the listener hearing of it.
func TestStillSeesOnlyChangesHeard(t *testing.T) {
	s, ctx := openTemp(t), context.Background()
	const guild = snowflake.ID(1)
	if err := s.CreateTally(ctx, guild, dotnet()); err != nil {
		t.Fatal(err)
	}
	var heard atomic.Int64
	s.SetListener(func(snowflake.ID, Change) { heard.Add(1) })
	const changes = 200
	var wg sync.WaitGroup
	wg.Go(func() {
		for i := range changes {
			if _, _, err := s.Increment(ctx, guild, "dotnet", 1, t0, snowflake.ID(i+1)); err != nil {
				t.Error(err)
			}
		}
	})
	for saved := 0; saved < changes && !t.Failed(); {
		err := s.Still(func() error {
			before := int(heard.Load())
			counts, err := s.TallyCounts(ctx, guild, "dotnet")
			if err != nil {
				return err
			}
			if len(counts) > 0 {
				saved = counts[0].Count
			}
			if after := int(heard.Load()); saved != before || after != before {
				t.Errorf("%d changes saved, but %d heard before and %d after", saved, before, after)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	wg.Wait()
}

// A read that fails halfway returns nothing: what it has so far would look complete.
func TestSyncHoldersFailsWhole(t *testing.T) {
	st, ctx := openTemp(t), t.Context()
	if _, err := st.EnsureGuild(ctx, 1); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		"DROP TABLE enlist_days",
		"DROP TABLE enlist_files",
		// An overflow, once the rows of the other tables are read.
		"CREATE VIEW enlist_files AS SELECT guild_id, abs(-9223372036854775807 - guild_id) AS user_id FROM guild_settings",
	} {
		if _, err := st.db.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if held, err := st.SyncHolders(ctx); err == nil || held != nil {
		t.Errorf("got %v and error %v, want only an error", held, err)
	}
}
