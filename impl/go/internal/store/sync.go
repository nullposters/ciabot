package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/disgoorg/snowflake/v2"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// Sync with other bots in a shared server (spec section 13). The store's part is telling a
// listener what changed, so it can be sent, and remembering what was already applied.

// ChangeKind is what a change to a server's records touched.
type ChangeKind string

const (
	// ChangeSettings: the settings or the tallies changed.
	ChangeSettings ChangeKind = "settings"
	// ChangePause: the pause changed.
	ChangePause ChangeKind = "pause"
	// ChangeCount: a message counted for a tally.
	ChangeCount ChangeKind = "count"
	// ChangeCounts: a tally's counts were replaced or reset, or deleted with the tally. The last
	// tells apart a tally made again under its old name, which starts at zero, from one that
	// was only edited.
	ChangeCounts ChangeKind = "counts"
	// ChangeRecord: a message was recorded in a dossier (enlist.go).
	ChangeRecord ChangeKind = "record"
	// ChangeDossier: a person's dossier was opened, replaced or deleted.
	ChangeDossier ChangeKind = "dossier"
	// ChangeRaads: a person's RAADS-R score was saved or deleted.
	ChangeRaads ChangeKind = "raads"
)

// Change is one change to a server's records.
type Change struct {
	Kind ChangeKind
	// Tally is set for ChangeCount and ChangeCounts.
	Tally string
	// User, Message and At are set for ChangeCount: who was counted, for which message, sent when.
	// User is also whose dossier or score it is, for ChangeDossier and ChangeRaads.
	User    snowflake.ID
	Message snowflake.ID
	At      time.Time
	// Record is set for ChangeRecord.
	Record *EnlistRecord
	// Days is set for ChangeDossier when the file's days changed too: replaced, or deleted with it.
	Days bool
}

// SyncFloor is the thing a state event sets (spec section 13.5): its version is older than nothing
// applied after it.
const SyncFloor = "*"

// Kinds of remembered messages.
const (
	// SeenCount is a message counted for a tally; the scope is the tally's name.
	SeenCount = "count"
	// SeenRecord is a message recorded in a dossier (RecordEnlisted); the scope is empty.
	SeenRecord = "record"
	// SeenSync is an applied sync message; the scope is empty.
	SeenSync = "sync"
)

// SetListener makes fn hear every change to a server's records from now on, after it is saved.
// fn is called from whichever goroutine made the change, so it must not block. Nil stops it.
func (s *Store) SetListener(fn func(guildID snowflake.ID, c Change)) {
	if fn == nil {
		s.listener.Store(nil)
		return
	}
	s.listener.Store(&fn)
}

// changing marks a change under way, until the returned function is called. Every method that tells
// the listener holds it from before it saves until the listener heard, so Still never runs in
// between. A method holding it must not call another that does. Quiet changes don't need it.
func (s *Store) changing(ctx context.Context) (done func()) {
	if ctx.Value(quietKey{}) != nil {
		return func() {}
	}
	s.gate.RLock()
	return s.gate.RUnlock
}

// Still runs fn while no change the listener hears is under way: the listener has heard every
// change saved so far, and hears of no other until fn returns. fn must not make such a change
// itself, which would wait forever. Reading, quiet changes and ApplySync are fine.
func (s *Store) Still(fn func() error) error {
	s.gate.Lock()
	defer s.gate.Unlock()
	return fn()
}

type quietKey struct{}

// Quiet returns a context whose changes the listener doesn't hear: for applying changes that came
// from another bot, which must not be sent back (spec section 13.3).
func Quiet(ctx context.Context) context.Context {
	return context.WithValue(ctx, quietKey{}, true)
}

func (s *Store) notify(ctx context.Context, guildID snowflake.ID, changes ...Change) {
	fn := s.listener.Load()
	if fn == nil || ctx.Value(quietKey{}) != nil {
		return
	}
	for _, c := range changes {
		(*fn)(guildID, c)
	}
}

// settingsChanges are the changes that turn the settings before into after: the pause, and
// everything else, each only if it differs.
func settingsChanges(before, after Settings) []Change {
	var out []Change
	if before.PausedForever != after.PausedForever || !before.PausedUntil.Equal(after.PausedUntil) {
		out = append(out, Change{Kind: ChangePause})
	}
	before.PausedForever, before.PausedUntil = false, time.Time{}
	after.PausedForever, after.PausedUntil = false, time.Time{}
	if !sameJSON(before, after) {
		out = append(out, Change{Kind: ChangeSettings})
	}
	return out
}

type rowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func seenMessage(ctx context.Context, db rowQuerier, guildID snowflake.ID, kind, scope string, messageID snowflake.ID) (bool, error) {
	var one int
	err := db.QueryRowContext(ctx, "SELECT 1 FROM sync_seen WHERE guild_id = ? AND kind = ? AND scope = ? AND message_id = ?",
		int64(guildID), kind, scope, int64(messageID)).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func remember(ctx context.Context, db execer, guildID snowflake.ID, kind, scope string, messageID snowflake.ID) error {
	_, err := db.ExecContext(ctx, "INSERT OR IGNORE INTO sync_seen (guild_id, kind, scope, message_id) VALUES (?, ?, ?, ?)",
		int64(guildID), kind, scope, int64(messageID))
	return err
}

// ForgetSeen deletes the remembered messages with an ID below before, in every server.
func (s *Store) ForgetSeen(ctx context.Context, before snowflake.ID) error {
	if _, err := s.db.ExecContext(ctx, "DELETE FROM sync_seen WHERE message_id < ?", int64(before)); err != nil {
		return fmt.Errorf("forget remembered messages: %w", err)
	}
	return nil
}

// SyncVersion is the version of an event (spec section 13.4): its sync message's ID, then its
// position in the message. A higher version is newer.
type SyncVersion struct {
	Message  snowflake.ID
	Position int
}

// After reports whether v is newer than o.
func (v SyncVersion) After(o SyncVersion) bool {
	return v.Message > o.Message || (v.Message == o.Message && v.Position > o.Position)
}

// SyncCursor returns the newest sync message applied in the server, and whether there is one.
func (s *Store) SyncCursor(ctx context.Context, guildID snowflake.ID) (snowflake.ID, bool, error) {
	var id int64
	err := s.db.QueryRowContext(ctx, "SELECT message_id FROM sync_cursor WHERE guild_id = ?", int64(guildID)).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("sync cursor: %w", err)
	}
	return snowflake.ID(id), true, nil
}

// SetSyncCursor moves the server's sync cursor forward to messageID. It never moves back.
func (s *Store) SetSyncCursor(ctx context.Context, guildID, messageID snowflake.ID) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO sync_cursor (guild_id, message_id) VALUES (?, ?)
		ON CONFLICT (guild_id) DO UPDATE SET message_id = MAX(message_id, excluded.message_id)`,
		int64(guildID), int64(messageID))
	if err != nil {
		return fmt.Errorf("set sync cursor: %w", err)
	}
	return nil
}

// SeenMessage is a remembered message: its kind, its scope (see the kinds) and its ID.
type SeenMessage struct {
	Kind, Scope string
	Message     snowflake.ID
}

// SyncHolders are what counts and records of a server go in: its tallies, and the people with a
// dossier file.
type SyncHolders struct {
	Tallies map[string]bool
	Files   map[snowflake.ID]bool
	// SetUp is whether EnsureGuild ran for the server. If not, it adds DefaultTallies when it does.
	SetUp bool
}

// SyncHolders returns every server's holders. A server nothing is kept for isn't in the map.
func (s *Store) SyncHolders(ctx context.Context) (map[snowflake.ID]SyncHolders, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT guild_id, '', 0 FROM guild_settings
		UNION ALL SELECT guild_id, name, 0 FROM tallies
		UNION ALL SELECT guild_id, '', user_id FROM enlist_files`)
	if err != nil {
		return nil, fmt.Errorf("list tallies and files: %w", err)
	}
	defer rows.Close()
	out := map[snowflake.ID]SyncHolders{}
	for rows.Next() {
		var guild, user int64
		var tally string
		if err := rows.Scan(&guild, &tally, &user); err != nil {
			return nil, fmt.Errorf("list tallies and files: %w", err)
		}
		h, ok := out[snowflake.ID(guild)]
		if !ok {
			h = SyncHolders{Tallies: map[string]bool{}, Files: map[snowflake.ID]bool{}}
		}
		switch {
		case user != 0:
			h.Files[snowflake.ID(user)] = true
		case tally != "":
			h.Tallies[tally] = true
		default:
			h.SetUp = true
		}
		out[snowflake.ID(guild)] = h
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list tallies and files: %w", err)
	}
	return out, nil
}

// BadValue reports whether a change failed because of a value that can't be stored, which no other
// try will change, rather than because of the database.
func BadValue(err error) bool {
	var marshal *json.MarshalerError
	var unsupported *json.UnsupportedValueError
	if errors.As(err, &marshal) || errors.As(err, &unsupported) {
		return true
	}
	var db *sqlite.Error
	if !errors.As(err, &db) {
		return false
	}
	switch db.Code() & 0xff { // the rest says which constraint
	case sqlite3.SQLITE_CONSTRAINT, sqlite3.SQLITE_MISMATCH, sqlite3.SQLITE_TOOBIG, sqlite3.SQLITE_RANGE:
		return true
	}
	return false
}

// ApplySync runs fn in one transaction: a sync message applies whole, with this bot's own unread
// changes put back on top, or not at all. The listener hears nothing of it, so what came from
// another bot is never sent back (spec section 13.3). Roster dossiers aren't part of sync.
func (s *Store) ApplySync(ctx context.Context, guildID snowflake.ID, fn func(*SyncTx) error) error {
	return s.inTx(ctx, func(tx *sql.Tx) error { return fn(&SyncTx{ctx: ctx, tx: tx, guild: guildID}) })
}

// SyncTx is what applying a sync message does to one server's records. It is only good inside
// ApplySync.
type SyncTx struct {
	ctx   context.Context
	tx    *sql.Tx
	guild snowflake.ID
}

// Try runs fn, and undoes what it changed if it fails, leaving the rest of the transaction.
func (t *SyncTx) Try(fn func() error) error {
	if _, err := t.tx.ExecContext(t.ctx, "SAVEPOINT sync_step"); err != nil {
		return err
	}
	err := fn()
	if err != nil {
		if _, undo := t.tx.ExecContext(t.ctx, "ROLLBACK TO sync_step"); undo != nil {
			return errors.Join(fmt.Errorf("undo: %w", undo), errors.New(err.Error()))
		}
	}
	if _, release := t.tx.ExecContext(t.ctx, "RELEASE sync_step"); release != nil {
		return release
	}
	return err
}

// Seen reports whether a message is remembered.
func (t *SyncTx) Seen(m SeenMessage) (bool, error) {
	return seenMessage(t.ctx, t.tx, t.guild, m.Kind, m.Scope, m.Message)
}

// Remember records a message as seen.
func (t *SyncTx) Remember(m SeenMessage) error {
	return remember(t.ctx, t.tx, t.guild, m.Kind, m.Scope, m.Message)
}

// Forget undoes Remember, so the message can add up again.
func (t *SyncTx) Forget(m SeenMessage) error {
	_, err := t.tx.ExecContext(t.ctx, "DELETE FROM sync_seen WHERE guild_id = ? AND kind = ? AND scope = ? AND message_id = ?",
		int64(t.guild), m.Kind, m.Scope, int64(m.Message))
	if err != nil {
		return fmt.Errorf("forget message %s: %w", m.Message, err)
	}
	return nil
}

// Version returns the version of the newest event applied for a thing, and whether there is one.
func (t *SyncTx) Version(thing string) (v SyncVersion, known bool, err error) {
	var message int64
	err = t.tx.QueryRowContext(t.ctx, "SELECT message_id, position FROM sync_versions WHERE guild_id = ? AND thing = ?",
		int64(t.guild), thing).Scan(&message, &v.Position)
	if errors.Is(err, sql.ErrNoRows) {
		return SyncVersion{}, false, nil
	}
	if err != nil {
		return SyncVersion{}, false, fmt.Errorf("sync version of %s: %w", thing, err)
	}
	v.Message = snowflake.ID(message)
	return v, true, nil
}

// SetVersion records the version of the newest event applied for a thing.
func (t *SyncTx) SetVersion(thing string, v SyncVersion) error {
	_, err := t.tx.ExecContext(t.ctx, `
		INSERT INTO sync_versions (guild_id, thing, message_id, position) VALUES (?, ?, ?, ?)
		ON CONFLICT (guild_id, thing) DO UPDATE SET message_id = excluded.message_id, position = excluded.position`,
		int64(t.guild), thing, int64(v.Message), v.Position)
	if err != nil {
		return fmt.Errorf("set sync version of %s: %w", thing, err)
	}
	return nil
}

// AddCount counts a message (spec section 13.4): one more for the user, whatever the cooldown, and
// their last counted time becomes the later of theirs and at. The message is remembered, and one
// already remembered for the tally changes nothing. It reports whether it counted, or ErrNotFound
// if there is no such tally.
func (t *SyncTx) AddCount(tally string, userID snowflake.ID, at time.Time, messageID snowflake.ID) (bool, error) {
	if err := tallyExists(t.ctx, t.tx, t.guild, tally); err != nil {
		return false, fmt.Errorf("add count to tally %q: %w", tally, err)
	}
	m := SeenMessage{Kind: SeenCount, Scope: tally, Message: messageID}
	if seen, err := t.Seen(m); err != nil || seen {
		return false, err
	}
	_, err := t.tx.ExecContext(t.ctx, `
		INSERT INTO tally_counts (guild_id, tally, user_id, count, last_at) VALUES (?, ?, ?, 1, ?)
		ON CONFLICT (guild_id, tally, user_id) DO UPDATE SET count = count + 1, last_at = MAX(last_at, excluded.last_at)`,
		int64(t.guild), tally, int64(userID), at.UnixMilli())
	if err != nil {
		return false, fmt.Errorf("add count to tally %q: %w", tally, err)
	}
	return true, t.Remember(m)
}

// Record is RecordEnlisted, but ErrNotFound for someone without a file.
func (t *SyncTx) Record(r EnlistRecord, now time.Time) (bool, error) {
	return recordEnlisted(t.ctx, t.tx, t.guild, r, now)
}

// SetFile is SetEnlistFile.
func (t *SyncTx) SetFile(f EnlistFile) error { return setEnlistFile(t.ctx, t.tx, t.guild, f) }

// DeleteFile deletes a person's file, if they have one.
func (t *SyncTx) DeleteFile(userID snowflake.ID) error {
	_, err := t.tx.ExecContext(t.ctx, "DELETE FROM enlist_files WHERE guild_id = ? AND user_id = ?", int64(t.guild), int64(userID))
	return err
}

// SetRaads saves a person's score.
func (t *SyncTx) SetRaads(userID snowflake.ID, score int) error {
	return putRaads(t.ctx, t.tx, t.guild, []RaadsScore{{UserID: userID, Score: score}})
}

// DeleteRaads deletes a person's score, if they have one.
func (t *SyncTx) DeleteRaads(userID snowflake.ID) error {
	_, err := t.tx.ExecContext(t.ctx, "DELETE FROM raads_scores WHERE guild_id = ? AND user_id = ?", int64(t.guild), int64(userID))
	return err
}

// Tallies are the server's tallies, ordered by name.
func (t *SyncTx) Tallies() ([]Tally, error) { return listTallies(t.ctx, t.tx, t.guild) }

// ImportSettings is Store.ImportSettings. Undo it with Try if it fails.
func (t *SyncTx) ImportSettings(fn func(*Settings, *[]Tally) error) error {
	_, err := importSettings(t.ctx, t.tx, t.guild, fn)
	return err
}

// ImportData is Store.ImportData. Undo it with Try if it fails.
func (t *SyncTx) ImportData(d DataImport) error {
	_, _, err := importData(t.ctx, t.tx, t.guild, d)
	return err
}
