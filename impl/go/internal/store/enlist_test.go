package store

import (
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/disgoorg/snowflake/v2"
)

var enlistNow = time.Date(2026, 12, 12, 20, 0, 0, 0, time.UTC)

// oneMessage is a record of a message sent at at.
func oneMessage(user, message snowflake.ID, at time.Time) EnlistRecord {
	totals := EnlistTotals{Messages: 1, Channels: map[snowflake.ID]int{20: 1}}
	totals.Hours[at.UTC().Hour()] = 1
	return EnlistRecord{User: user, Message: message, Day: EnlistDay(at), Totals: totals}
}

func record(t *testing.T, s *Store, guild snowflake.ID, r EnlistRecord) bool {
	t.Helper()
	ok, err := s.RecordEnlisted(t.Context(), guild, r, enlistNow)
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

func readFile(t *testing.T, s *Store, guild, user snowflake.ID) EnlistFile {
	t.Helper()
	f, err := s.EnlistFile(t.Context(), guild, user)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func TestEnlistAndRecordOnce(t *testing.T) {
	ctx := t.Context()
	s := openTemp(t)
	if record(t, s, 1, oneMessage(10, 100, enlistNow)) {
		t.Error("recorded a person who hasn't enlisted")
	}
	for i, want := range []bool{true, false} {
		if opened, err := s.Enlist(ctx, 1, 10, enlistNow.Add(time.Duration(i)*time.Hour)); err != nil || opened != want {
			t.Fatalf("enlist %d = %t, %v, want %t", i, opened, err, want)
		}
	}

	r := oneMessage(10, 100, enlistNow)
	r.Totals.Scored, r.Totals.Redactions = 1, 1
	r.Totals.Interests = map[string]int{"pets": 1}
	r.Totals.Replies = map[snowflake.ID]int{11: 1}
	if !record(t, s, 1, r) || record(t, s, 1, r) {
		t.Error("a message counts exactly once")
	}
	if !record(t, s, 1, oneMessage(10, 101, enlistNow)) {
		t.Error("the second message wasn't recorded")
	}
	if record(t, s, 2, oneMessage(10, 102, enlistNow)) {
		t.Error("recorded in a server they didn't enlist in")
	}
	f := readFile(t, s, 1, 10)
	want := EnlistTotals{
		Messages: 2, Scored: 1, Redactions: 1, Interests: map[string]int{"pets": 1},
		Channels: map[snowflake.ID]int{20: 2}, Replies: map[snowflake.ID]int{11: 1},
	}
	want.Hours[20] = 2
	if got := f.Totals(enlistNow); !reflect.DeepEqual(got, want) {
		t.Errorf("totals = %+v, want %+v", got, want)
	}
	if !f.Enlisted.Equal(enlistNow) {
		t.Errorf("enlisted = %v, want the first time, %v", f.Enlisted, enlistNow)
	}

	// Forgetting deletes everything: enlisting again starts an empty file.
	for _, want := range []bool{true, false} {
		if deleted, err := s.DeleteEnlistFile(ctx, 1, 10); err != nil || deleted != want {
			t.Fatalf("delete = %t, %v, want %t", deleted, err, want)
		}
	}
	if _, err := s.EnlistFile(ctx, 1, 10); !errors.Is(err, ErrNotFound) {
		t.Errorf("deleted file: %v", err)
	}
	if _, err := s.Enlist(ctx, 1, 10, enlistNow); err != nil {
		t.Fatal(err)
	}
	if f := readFile(t, s, 1, 10); len(f.Days) != 0 {
		t.Errorf("days after enlisting again = %v", f.Days)
	}
}

func TestEnlistWindow(t *testing.T) {
	ctx := t.Context()
	s := openTemp(t)
	day := func(ago int) time.Time { return enlistNow.AddDate(0, 0, -ago) }
	if _, err := s.Enlist(ctx, 1, 10, day(200)); err != nil {
		t.Fatal(err)
	}
	if !record(t, s, 1, oneMessage(10, 100, day(89))) || record(t, s, 1, oneMessage(10, 101, day(90))) {
		t.Error("the window is today and the 89 days before it")
	}
	if !record(t, s, 1, oneMessage(10, 102, enlistNow)) {
		t.Error("today's message wasn't recorded")
	}
	tomorrow := enlistNow.AddDate(0, 0, 1)
	if n := readFile(t, s, 1, 10).Totals(tomorrow).Messages; n != 1 {
		t.Errorf("%d messages in tomorrow's window before pruning, want 1", n)
	}
	// Dossiers are off in this server (the default): old days go all the same.
	if err := s.PruneEnlistDays(ctx, tomorrow); err != nil {
		t.Fatal(err)
	}
	if f := readFile(t, s, 1, 10); len(f.Days) != 1 || f.Days[EnlistDay(enlistNow)].Messages != 1 {
		t.Errorf("days after pruning = %v, want only today's", f.Days)
	}
}

func TestSetAndReplaceEnlistFiles(t *testing.T) {
	ctx := t.Context()
	s := openTemp(t)
	today := EnlistDay(enlistNow)
	file := func(user snowflake.ID, messages int) EnlistFile {
		return EnlistFile{User: user, Enlisted: enlistNow, Days: map[int64]EnlistTotals{today: {Messages: messages}}}
	}
	for _, f := range []EnlistFile{file(10, 5), file(11, 6)} {
		if err := s.SetEnlistFile(ctx, 1, f); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SetEnlistFile(ctx, 2, file(10, 7)); err != nil {
		t.Fatal(err)
	}
	// Without days, only the time changes.
	if err := s.SetEnlistFile(ctx, 1, EnlistFile{User: 10, Enlisted: enlistNow.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	f := readFile(t, s, 1, 10)
	if f.Days[today].Messages != 5 || !f.Enlisted.Equal(enlistNow.Add(time.Hour)) {
		t.Errorf("file = %+v, want its days kept and the new time", f)
	}
	// With days, even none, they are replaced.
	if err := s.SetEnlistFile(ctx, 1, EnlistFile{User: 10, Enlisted: enlistNow, Days: map[int64]EnlistTotals{}}); err != nil {
		t.Fatal(err)
	}
	if f := readFile(t, s, 1, 10); len(f.Days) != 0 {
		t.Errorf("days = %v, want none", f.Days)
	}
	if _, err := s.ImportData(ctx, 1, DataImport{Files: []EnlistFile{file(12, 8)}, ExactFiles: true}); err != nil {
		t.Fatal(err)
	}
	files, err := s.EnlistFiles(ctx, 1)
	if err != nil || len(files) != 1 || files[0].User != 12 || files[0].Days[today].Messages != 8 {
		t.Errorf("files = %+v, %v, want only user 12's", files, err)
	}
	if n, err := s.EnlistedCount(ctx, 2); err != nil || n != 1 {
		t.Errorf("the other server has %d files, %v, want 1", n, err)
	}
}

// A database from before opt-in dossiers keeps its roster dossiers and settings.
func TestEnlistMigrationKeepsRosterData(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	ms, err := migrations()
	if err != nil {
		t.Fatal(err)
	}
	const enlistMigration = "0005_enlist_dossiers.sql"
	for _, m := range ms {
		if m.name == enlistMigration {
			break
		}
		if _, err := db.ExecContext(ctx, m.sql); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, "PRAGMA user_version = "+string(rune('0'+m.version))); err != nil {
			t.Fatal(err)
		}
	}
	old := &Store{db: db}
	cfg := DossierSettings{Channels: []snowflake.ID{20}, ShareChannel: 20}
	if _, err := old.ActivateDossiers(ctx, 1, cfg, []snowflake.ID{10}, enlistNow); err != nil {
		t.Fatal(err)
	}
	activity := DossierActivity{Guild: 1, User: 10, Channel: 20, Message: 100, Sent: enlistNow.Add(time.Second)}
	if _, err := old.RecordDossierActivity(ctx, activity); err != nil {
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
	check := func(when string) {
		t.Helper()
		got, err := s.ReadDossier(ctx, 1, 10, []snowflake.ID{20}, enlistNow)
		if err != nil || got.Messages != 1 {
			t.Errorf("%s: roster dossier = %+v, %v, want its 1 message", when, got, err)
		}
	}
	check("after the migration")
	if n, err := s.EnlistedCount(ctx, 1); err != nil || n != 0 {
		t.Errorf("%d people enlisted by the migration, %v", n, err)
	}
	// Neither feature touches the other's data.
	if _, err := s.Enlist(ctx, 1, 10, enlistNow); err != nil {
		t.Fatal(err)
	}
	if !record(t, s, 1, oneMessage(10, 100, enlistNow)) {
		t.Error("a message the roster recorded wasn't recorded for the enlisted person")
	}
	if err := s.PruneEnlistDays(ctx, enlistNow.AddDate(1, 0, 0)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DeleteEnlistFile(ctx, 1, 10); err != nil {
		t.Fatal(err)
	}
	check("after using opt-in dossiers")
}

func TestTopTally(t *testing.T) {
	ctx := t.Context()
	s := openTemp(t)
	if _, _, err := s.TopTally(ctx, 1, 10); !errors.Is(err, ErrNotFound) {
		t.Errorf("no counts: %v, want ErrNotFound", err)
	}
	err := s.ImportSettings(ctx, 1, func(_ *Settings, ts *[]Tally) error {
		*ts = nil
		for _, name := range []string{"b", "a", "c"} {
			*ts = append(*ts, Tally{Name: name, Words: []Word{{Text: name}}, Reaction: "👀"})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	counts := func(n int) []TallyCount { return []TallyCount{{UserID: 10, Count: n, Last: enlistNow}} }
	_, err = s.ImportData(ctx, 1, DataImport{Counts: map[string][]TallyCount{"a": counts(5), "b": counts(5), "c": counts(2)}})
	if err != nil {
		t.Fatal(err)
	}
	if name, n, err := s.TopTally(ctx, 1, 10); name != "a" || n != 5 || err != nil {
		t.Errorf("top tally = %q %d, %v, want a 5", name, n, err)
	}
}
