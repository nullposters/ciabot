package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/disgoorg/snowflake/v2"
)

// ValidTallyName reports whether name is a valid tally name (spec section 5.1).
func ValidTallyName(name string) bool { return tallyName.MatchString(name) }

// TallyCount is one user's count for a tally.
type TallyCount struct {
	UserID snowflake.ID
	Count  int
	// Last is when their last counted message was, to the second.
	Last time.Time
}

// TallyCounts returns every count of a tally, ordered by user ID, or ErrNotFound.
func (s *Store) TallyCounts(ctx context.Context, guildID snowflake.ID, tally string) ([]TallyCount, error) {
	var out []TallyCount
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		if err := tallyExists(ctx, tx, guildID, tally); err != nil {
			return err
		}
		var err error
		out, err = tallyCounts(ctx, tx, guildID, tally)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("counts of tally %q: %w", tally, err)
	}
	return out, nil
}

func tallyCounts(ctx context.Context, tx *sql.Tx, guildID snowflake.ID, tally string) ([]TallyCount, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT user_id, count, last_at FROM tally_counts
		WHERE guild_id = ? AND tally = ? AND count > 0 ORDER BY user_id`, int64(guildID), tally)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []TallyCount{}
	for rows.Next() {
		var (
			id, last int64
			c        TallyCount
		)
		if err := rows.Scan(&id, &c.Count, &last); err != nil {
			return nil, err
		}
		c.UserID, c.Last = snowflake.ID(id), time.UnixMilli(last).Truncate(time.Second)
		out = append(out, c)
	}
	return out, rows.Err()
}

// ImportSettings loads the server's latest settings and tallies, lets fn change them and saves
// both, all in one transaction (spec section 2.3). fn may change the settings and replace the
// tally list; the server then has exactly the tallies in the list, matched by name: a tally that
// exists keeps its counts, a new one is created, and one not listed is deleted with its counts. If
// fn returns an error or anything doesn't validate, nothing is saved.
func (s *Store) ImportSettings(ctx context.Context, guildID snowflake.ID, fn func(st *Settings, tallies *[]Tally) error) error {
	defer s.changing(ctx)()
	var changes []Change
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		var err error
		changes, err = importSettings(ctx, tx, guildID, fn)
		return err
	})
	if err != nil {
		return err
	}
	s.notify(ctx, guildID, changes...)
	return nil
}

func importSettings(ctx context.Context, tx *sql.Tx, guildID snowflake.ID, fn func(*Settings, *[]Tally) error) ([]Change, error) {
	st, err := loadSettings(ctx, tx, guildID)
	if err != nil {
		return nil, err
	}
	tallies, err := listTallies(ctx, tx, guildID)
	if err != nil {
		return nil, err
	}
	old := make(map[string]bool, len(tallies))
	for _, t := range tallies {
		old[t.Name] = true
	}
	before := st
	if err := fn(&st, &tallies); err != nil {
		return nil, err
	}
	changes := []Change{{Kind: ChangeSettings}}
	if before.PausedForever != st.PausedForever || !before.PausedUntil.Equal(st.PausedUntil) {
		changes = append(changes, Change{Kind: ChangePause})
	}
	if len(tallies) > MaxTallies {
		return nil, ErrTooManyTallies
	}
	if err := saveSettings(ctx, tx, guildID, st, time.Now()); err != nil {
		return nil, err
	}
	keep := make(map[string]bool, len(tallies))
	for _, t := range tallies {
		if keep[t.Name] {
			return nil, fmt.Errorf("tally %q: %w", t.Name, ErrExists)
		}
		keep[t.Name] = true
		if old[t.Name] {
			err = updateTally(ctx, tx, guildID, t)
		} else {
			err = insertTally(ctx, tx, guildID, t)
		}
		if err != nil {
			return nil, fmt.Errorf("tally %q: %w", t.Name, err)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(old)) {
		if !keep[name] {
			if _, err := tx.ExecContext(ctx, "DELETE FROM tallies WHERE guild_id = ? AND name = ?", int64(guildID), name); err != nil {
				return nil, fmt.Errorf("delete tally %q: %w", name, err)
			}
			changes = append(changes, Change{Kind: ChangeCounts, Tally: name})
		}
	}
	return changes, nil
}

// Pause is a server's pause: until resumed (Forever), until a time, or none (zero).
type Pause struct {
	Until   time.Time
	Forever bool
}

// DataImport is what a data file changes (spec section 2.5).
type DataImport struct {
	// Pause, when set, replaces the pause.
	Pause *Pause
	// Counts replace the counts of each tally named, if the server has it. A tally it doesn't
	// have is skipped.
	Counts map[string][]TallyCount
	// Raads replace the RAADS-R score of each person in it.
	Raads []RaadsScore
	// Exact also clears the counts of every tally not in Counts, and the scores of everyone not in
	// Raads (spec section 13.5). It is for ApplySync: the listener isn't told whose scores and
	// files were cleared.
	Exact bool
	// Files replace the dossiers of the people in them, days included (enlist.go). ExactFiles also
	// deletes everyone else's; Exact alone leaves them.
	Files      []EnlistFile
	ExactFiles bool
}

// ServerData is what a server's settings and data files hold, all read at one moment.
type ServerData struct {
	Settings Settings
	Tallies  []Tally
	// Counts are each tally's counts, by tally name and ordered by user ID. Every tally has an entry.
	Counts map[string][]TallyCount
	Raads  []RaadsScore
	Files  []EnlistFile
}

// ServerData reads everything a server's settings and data files hold, in one transaction.
func (s *Store) ServerData(ctx context.Context, guildID snowflake.ID) (ServerData, error) {
	var out ServerData
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		var err error
		out, err = serverData(ctx, tx, guildID)
		return err
	})
	if err != nil {
		return ServerData{}, fmt.Errorf("read data of guild %s: %w", guildID, err)
	}
	return out, nil
}

func serverData(ctx context.Context, tx *sql.Tx, guildID snowflake.ID) (ServerData, error) {
	out := ServerData{Counts: map[string][]TallyCount{}}
	var err error
	if out.Settings, err = loadSettings(ctx, tx, guildID); err != nil {
		return ServerData{}, err
	}
	if out.Tallies, err = listTallies(ctx, tx, guildID); err != nil {
		return ServerData{}, err
	}
	for _, t := range out.Tallies {
		if out.Counts[t.Name], err = tallyCounts(ctx, tx, guildID, t.Name); err != nil {
			return ServerData{}, fmt.Errorf("counts of tally %q: %w", t.Name, err)
		}
	}
	if out.Raads, err = raadsScores(ctx, tx, guildID); err != nil {
		return ServerData{}, err
	}
	if out.Files, err = enlistFilesOf(ctx, tx, guildID); err != nil {
		return ServerData{}, err
	}
	return out, nil
}

// ImportData applies d to the server in one transaction. It returns the tallies in d.Counts that
// the server doesn't have, which are skipped.
func (s *Store) ImportData(ctx context.Context, guildID snowflake.ID, d DataImport) (skipped []string, err error) {
	return s.importData(ctx, guildID, d, nil)
}

// ImportDataOver is ImportData, giving before the server's data as it was just before d is applied,
// in the same transaction: what before sees is exactly what d replaces.
func (s *Store) ImportDataOver(ctx context.Context, guildID snowflake.ID, d DataImport, before func(ServerData)) error {
	_, err := s.importData(ctx, guildID, d, before)
	return err
}

func (s *Store) importData(ctx context.Context, guildID snowflake.ID, d DataImport, before func(ServerData)) (skipped []string, err error) {
	defer s.changing(ctx)()
	var changes []Change
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		if before != nil {
			cur, err := serverData(ctx, tx, guildID)
			if err != nil {
				return err
			}
			before(cur)
		}
		var applyErr error
		skipped, changes, applyErr = importData(ctx, tx, guildID, d)
		return applyErr
	})
	if err != nil {
		return nil, fmt.Errorf("import data for guild %s: %w", guildID, err)
	}
	s.notify(ctx, guildID, changes...)
	return skipped, nil
}

func importData(ctx context.Context, tx *sql.Tx, guildID snowflake.ID, d DataImport) (skipped []string, changes []Change, err error) {

	if d.Pause != nil {
		changes = append(changes, Change{Kind: ChangePause})
		st, err := loadSettings(ctx, tx, guildID)
		if err != nil {
			return nil, nil, err
		}
		st.PausedUntil, st.PausedForever = d.Pause.Until, d.Pause.Forever
		if err := saveSettings(ctx, tx, guildID, st, time.Now()); err != nil {
			return nil, nil, err
		}
	}
	if d.Exact {
		tallies, err := listTallies(ctx, tx, guildID)
		if err != nil {
			return nil, nil, err
		}
		for _, t := range tallies {
			if _, listed := d.Counts[t.Name]; listed {
				continue
			}
			if _, err := tx.ExecContext(ctx, "DELETE FROM tally_counts WHERE guild_id = ? AND tally = ?", int64(guildID), t.Name); err != nil {
				return nil, nil, err
			}
			changes = append(changes, Change{Kind: ChangeCounts, Tally: t.Name})
		}
	}
	for _, name := range slices.Sorted(maps.Keys(d.Counts)) {
		counts := d.Counts[name]
		switch err := tallyExists(ctx, tx, guildID, name); {
		case errors.Is(err, ErrNotFound):
			skipped = append(skipped, name)
			continue
		case err != nil:
			return nil, nil, err
		}
		changes = append(changes, Change{Kind: ChangeCounts, Tally: name})
		if _, err := tx.ExecContext(ctx, "DELETE FROM tally_counts WHERE guild_id = ? AND tally = ?", int64(guildID), name); err != nil {
			return nil, nil, err
		}
		for _, c := range counts {
			_, err := tx.ExecContext(ctx, `
					INSERT INTO tally_counts (guild_id, tally, user_id, count, last_at) VALUES (?, ?, ?, ?, ?)`,
				int64(guildID), name, int64(c.UserID), c.Count, c.Last.UnixMilli())
			if err != nil {
				return nil, nil, fmt.Errorf("tally %q: %w", name, err)
			}
		}
	}
	saveRaads := putRaads
	if d.Exact {
		saveRaads = replaceRaads
	}
	if err := saveRaads(ctx, tx, guildID, d.Raads); err != nil {
		return nil, nil, err
	}
	if err := importEnlistFiles(ctx, tx, guildID, d.Files, d.ExactFiles); err != nil {
		return nil, nil, fmt.Errorf("dossiers: %w", err)
	}
	for _, f := range d.Files {
		changes = append(changes, Change{Kind: ChangeDossier, User: f.User, Days: true})
	}
	for _, r := range d.Raads {
		changes = append(changes, Change{Kind: ChangeRaads, User: r.UserID})
	}
	return skipped, changes, nil
}
