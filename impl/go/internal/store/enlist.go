package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/disgoorg/snowflake/v2"
)

// The files of the spec's opt-in dossiers (spec section 10), in the enlist_* tables. Roster
// dossiers (dossiers.go) are a different feature with tables of their own.

// EnlistWindowDays is how many days a file covers, today included. Older ones are deleted.
const EnlistWindowDays = 90

// EnlistTotals are what a day's messages, or one message, add up to (spec section 10.2). The JSON
// is what data files and sync events write.
type EnlistTotals struct {
	Messages   int                  `json:"messages"`
	Scored     int                  `json:"scored"`
	Redactions int                  `json:"redactions"`
	Hours      [24]int              `json:"hours"`
	Interests  map[string]int       `json:"interests"`
	Channels   map[snowflake.ID]int `json:"channels"`
	Replies    map[snowflake.ID]int `json:"replies"`
}

// Add adds o to t.
func (t *EnlistTotals) Add(o EnlistTotals) {
	t.Messages += o.Messages
	t.Scored += o.Scored
	t.Redactions += o.Redactions
	for i, n := range o.Hours {
		t.Hours[i] += n
	}
	t.Interests = addCounts(t.Interests, o.Interests)
	t.Channels = addCounts(t.Channels, o.Channels)
	t.Replies = addCounts(t.Replies, o.Replies)
}

// addCounts returns a new map, never nil, so totals are written with {} and not null.
func addCounts[K comparable](a, b map[K]int) map[K]int {
	out := make(map[K]int, len(a)+len(b))
	maps.Copy(out, a)
	for k, n := range b {
		out[k] += n
	}
	return out
}

// EnlistFile is one person's file in a server.
type EnlistFile struct {
	User snowflake.ID
	// Enlisted is when they enlisted, to the second.
	Enlisted time.Time
	// Days are their totals by day (EnlistDay).
	Days map[int64]EnlistTotals
}

// EnlistDay is the day a time falls on: whole days since the Unix epoch, in UTC.
func EnlistDay(t time.Time) int64 { return dossierDay(t) }

// firstEnlistDay is the first day of the window at now.
func firstEnlistDay(now time.Time) int64 { return EnlistDay(now) - EnlistWindowDays + 1 }

// DropOldDays deletes the days before the window at now from f.
func (f EnlistFile) DropOldDays(now time.Time) {
	maps.DeleteFunc(f.Days, func(day int64, _ EnlistTotals) bool { return day < firstEnlistDay(now) })
}

// Totals sums the file over the window at now.
func (f EnlistFile) Totals(now time.Time) EnlistTotals {
	var sum EnlistTotals
	for day, t := range f.Days {
		if day >= firstEnlistDay(now) && day <= EnlistDay(now) {
			sum.Add(t)
		}
	}
	return sum
}

// Enlist opens a file for a person, enlisted at at. It reports false, changing nothing, if they
// have one.
func (s *Store) Enlist(ctx context.Context, guildID, userID snowflake.ID, at time.Time) (bool, error) {
	defer s.changing(ctx)()
	opened, err := dossierChanged(s.db.ExecContext(ctx, `
		INSERT OR IGNORE INTO enlist_files (guild_id, user_id, enlisted_at) VALUES (?, ?, ?)`,
		int64(guildID), int64(userID), at.Unix()))
	if err != nil {
		return false, fmt.Errorf("enlist: %w", err)
	}
	if opened {
		s.notify(ctx, guildID, Change{Kind: ChangeDossier, User: userID})
	}
	return opened, nil
}

// DeleteEnlistFile deletes a person's file with everything in it. It reports whether they had one.
func (s *Store) DeleteEnlistFile(ctx context.Context, guildID, userID snowflake.ID) (bool, error) {
	defer s.changing(ctx)()
	deleted, err := dossierChanged(s.db.ExecContext(ctx,
		"DELETE FROM enlist_files WHERE guild_id = ? AND user_id = ?", int64(guildID), int64(userID)))
	if err != nil {
		return false, fmt.Errorf("delete dossier: %w", err)
	}
	if deleted {
		s.notify(ctx, guildID, Change{Kind: ChangeDossier, User: userID, Days: true})
	}
	return deleted, nil
}

// SetEnlistFile enlists a person at the file's time, whether they were enlisted or not. Their days
// become exactly the file's; with nil Days, the days they have stay.
func (s *Store) SetEnlistFile(ctx context.Context, guildID snowflake.ID, f EnlistFile) error {
	defer s.changing(ctx)()
	err := s.inTx(ctx, func(tx *sql.Tx) error { return setEnlistFile(ctx, tx, guildID, f) })
	if err != nil {
		return fmt.Errorf("set dossier: %w", err)
	}
	s.notify(ctx, guildID, Change{Kind: ChangeDossier, User: f.User, Days: f.Days != nil})
	return nil
}

func setEnlistFile(ctx context.Context, tx *sql.Tx, guildID snowflake.ID, f EnlistFile) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO enlist_files (guild_id, user_id, enlisted_at) VALUES (?, ?, ?)
		ON CONFLICT (guild_id, user_id) DO UPDATE SET enlisted_at = excluded.enlisted_at`,
		int64(guildID), int64(f.User), f.Enlisted.Unix())
	if err != nil || f.Days == nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "DELETE FROM enlist_days WHERE guild_id = ? AND user_id = ?", int64(guildID), int64(f.User))
	if err != nil {
		return err
	}
	for day, totals := range f.Days {
		if err := writeEnlistDay(ctx, tx, guildID, f.User, day, totals); err != nil {
			return err
		}
	}
	return nil
}

// importEnlistFiles sets each person's file, and with exact deletes everyone else's.
func importEnlistFiles(ctx context.Context, tx *sql.Tx, guildID snowflake.ID, files []EnlistFile, exact bool) error {
	if exact {
		if _, err := tx.ExecContext(ctx, "DELETE FROM enlist_files WHERE guild_id = ?", int64(guildID)); err != nil {
			return err
		}
	}
	for _, f := range files {
		if err := setEnlistFile(ctx, tx, guildID, f); err != nil {
			return err
		}
	}
	return nil
}

// EnlistRecord is what one message adds to its author's file.
type EnlistRecord struct {
	User    snowflake.ID
	Message snowflake.ID
	Day     int64
	Totals  EnlistTotals
}

// RecordEnlisted adds a message to its author's file, once: the message is remembered, and one
// already remembered adds nothing, whichever bot recorded it (spec section 13.4). Nor does a
// message from someone without a file, or of a day outside the window at now. It reports whether
// it was recorded.
func (s *Store) RecordEnlisted(ctx context.Context, guildID snowflake.ID, r EnlistRecord, now time.Time) (bool, error) {
	defer s.changing(ctx)()
	recorded := false
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		var err error
		recorded, err = recordEnlisted(ctx, tx, guildID, r, now)
		return err
	})
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("record message in dossier: %w", err)
	}
	if recorded {
		s.notify(ctx, guildID, Change{Kind: ChangeRecord, Record: &r})
	}
	return recorded, nil
}

// recordEnlisted is RecordEnlisted in tx, but ErrNotFound for someone without a file.
func recordEnlisted(ctx context.Context, tx *sql.Tx, guildID snowflake.ID, r EnlistRecord, now time.Time) (bool, error) {
	// A day of tomorrow is a message from around midnight, seen by a clock that runs behind.
	if r.Day < firstEnlistDay(now) || r.Day > EnlistDay(now)+1 {
		return false, nil
	}
	if enlisted, err := hasEnlistFile(ctx, tx, guildID, r.User); err != nil {
		return false, err
	} else if !enlisted {
		return false, ErrNotFound
	}
	if seen, err := seenMessage(ctx, tx, guildID, SeenRecord, "", r.Message); err != nil || seen {
		return false, err
	}
	var totals EnlistTotals
	var raw string
	err := tx.QueryRowContext(ctx, "SELECT totals FROM enlist_days WHERE guild_id = ? AND user_id = ? AND day = ?",
		int64(guildID), int64(r.User), r.Day).Scan(&raw)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return false, err
	default:
		if err := json.Unmarshal([]byte(raw), &totals); err != nil {
			return false, err
		}
	}
	totals.Add(r.Totals)
	if err := writeEnlistDay(ctx, tx, guildID, r.User, r.Day, totals); err != nil {
		return false, err
	}
	return true, remember(ctx, tx, guildID, SeenRecord, "", r.Message)
}

func writeEnlistDay(ctx context.Context, tx *sql.Tx, guildID, userID snowflake.ID, day int64, totals EnlistTotals) error {
	totals.Add(EnlistTotals{}) // no nil maps
	raw, err := json.Marshal(totals)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO enlist_days (guild_id, user_id, day, totals) VALUES (?, ?, ?, ?)
		ON CONFLICT (guild_id, user_id, day) DO UPDATE SET totals = excluded.totals`,
		int64(guildID), int64(userID), day, string(raw))
	return err
}

func hasEnlistFile(ctx context.Context, db rowQuerier, guildID, userID snowflake.ID) (bool, error) {
	var one int
	err := db.QueryRowContext(ctx, "SELECT 1 FROM enlist_files WHERE guild_id = ? AND user_id = ?",
		int64(guildID), int64(userID)).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// Enlisted reports whether a person has a file in the server.
func (s *Store) Enlisted(ctx context.Context, guildID, userID snowflake.ID) (bool, error) {
	enlisted, err := hasEnlistFile(ctx, s.db, guildID, userID)
	if err != nil {
		return false, fmt.Errorf("look up dossier: %w", err)
	}
	return enlisted, nil
}

// EnlistedCount is how many people have a file in the server.
func (s *Store) EnlistedCount(ctx context.Context, guildID snowflake.ID) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM enlist_files WHERE guild_id = ?", int64(guildID)).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("count dossiers: %w", err)
	}
	return n, nil
}

// EnlistFile returns a person's file, or ErrNotFound.
func (s *Store) EnlistFile(ctx context.Context, guildID, userID snowflake.ID) (EnlistFile, error) {
	files, err := enlistFiles(ctx, s.db, "f.guild_id = ? AND f.user_id = ?", int64(guildID), int64(userID))
	if err != nil {
		return EnlistFile{}, err
	}
	if len(files) == 0 {
		return EnlistFile{}, fmt.Errorf("dossier: %w", ErrNotFound)
	}
	return files[0], nil
}

// EnlistFiles returns every file in the server, by user ID.
func (s *Store) EnlistFiles(ctx context.Context, guildID snowflake.ID) ([]EnlistFile, error) {
	return enlistFilesOf(ctx, s.db, guildID)
}

func enlistFilesOf(ctx context.Context, db querier, guildID snowflake.ID) ([]EnlistFile, error) {
	files, err := enlistFiles(ctx, db, "f.guild_id = ?", int64(guildID))
	slices.SortFunc(files, func(a, b EnlistFile) int {
		if a.User < b.User {
			return -1
		}
		return 1
	})
	return files, err
}

func enlistFiles(ctx context.Context, db querier, where string, args ...any) ([]EnlistFile, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT f.user_id, f.enlisted_at, d.day, d.totals
		FROM enlist_files f LEFT JOIN enlist_days d ON d.guild_id = f.guild_id AND d.user_id = f.user_id
		WHERE `+where+` ORDER BY f.user_id, d.day`, args...)
	if err != nil {
		return nil, fmt.Errorf("read dossiers: %w", err)
	}
	defer rows.Close()
	var out []EnlistFile
	for rows.Next() {
		var (
			user, at int64
			day      sql.NullInt64
			raw      sql.NullString
		)
		if err := rows.Scan(&user, &at, &day, &raw); err != nil {
			return nil, fmt.Errorf("read dossiers: %w", err)
		}
		if len(out) == 0 || out[len(out)-1].User != snowflake.ID(user) {
			out = append(out, EnlistFile{User: snowflake.ID(user), Enlisted: time.Unix(at, 0), Days: map[int64]EnlistTotals{}})
		}
		if !day.Valid {
			continue
		}
		var totals EnlistTotals
		if err := json.Unmarshal([]byte(raw.String), &totals); err != nil {
			return nil, fmt.Errorf("read dossiers: day %d: %w", day.Int64, err)
		}
		out[len(out)-1].Days[day.Int64] = totals
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read dossiers: %w", err)
	}
	return out, nil
}

// PruneEnlistDays deletes the days before the window at now, in every server.
func (s *Store) PruneEnlistDays(ctx context.Context, now time.Time) error {
	if _, err := s.db.ExecContext(ctx, "DELETE FROM enlist_days WHERE day < ?", firstEnlistDay(now)); err != nil {
		return fmt.Errorf("prune dossiers: %w", err)
	}
	return nil
}

// TopTally returns the tally a person has the highest count in, the name first in byte order on a
// tie, or ErrNotFound if they have no count.
func (s *Store) TopTally(ctx context.Context, guildID, userID snowflake.ID) (name string, count int, err error) {
	err = s.db.QueryRowContext(ctx, `
		SELECT tally, count FROM tally_counts WHERE guild_id = ? AND user_id = ? AND count > 0
		ORDER BY count DESC, tally LIMIT 1`, int64(guildID), int64(userID)).Scan(&name, &count)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	if err != nil {
		return "", 0, fmt.Errorf("top tally: %w", err)
	}
	return name, count, nil
}
