package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/disgoorg/snowflake/v2"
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
	// ChangeCounts: a tally's counts were replaced or reset.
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
// itself, which would wait forever. Reading, quiet changes and ApplySyncState are fine.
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

// AddCount counts a message another bot counted (spec section 13.4): one more for the user,
// whatever the cooldown, and their last counted time becomes the later of theirs and at. The
// message is remembered, and a message already remembered for the tally changes nothing. It
// reports whether it counted, or ErrNotFound if there is no such tally.
func (s *Store) AddCount(ctx context.Context, guildID snowflake.ID, tally string, userID snowflake.ID, at time.Time, messageID snowflake.ID) (bool, error) {
	counted := false
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		counted = false
		if err := tallyExists(ctx, tx, guildID, tally); err != nil {
			return err
		}
		seen, err := seenMessage(ctx, tx, guildID, SeenCount, tally, messageID)
		if err != nil || seen {
			return err
		}
		_, err = tx.ExecContext(ctx, `
			INSERT INTO tally_counts (guild_id, tally, user_id, count, last_at) VALUES (?, ?, ?, 1, ?)
			ON CONFLICT (guild_id, tally, user_id) DO UPDATE SET count = count + 1, last_at = MAX(last_at, excluded.last_at)`,
			int64(guildID), tally, int64(userID), at.UnixMilli())
		if err != nil {
			return err
		}
		counted = true
		return remember(ctx, tx, guildID, SeenCount, tally, messageID)
	})
	if err != nil {
		return false, fmt.Errorf("add count to tally %q: %w", tally, err)
	}
	return counted, nil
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

// Seen reports whether a message is remembered: counted for a tally (SeenCount, with the tally as
// scope) or applied as a sync message (SeenSync).
func (s *Store) Seen(ctx context.Context, guildID snowflake.ID, kind, scope string, messageID snowflake.ID) (bool, error) {
	seen, err := seenMessage(ctx, s.db, guildID, kind, scope, messageID)
	if err != nil {
		return false, fmt.Errorf("look up remembered message %s: %w", messageID, err)
	}
	return seen, nil
}

// Remember records a message as seen.
func (s *Store) Remember(ctx context.Context, guildID snowflake.ID, kind, scope string, messageID snowflake.ID) error {
	if err := remember(ctx, s.db, guildID, kind, scope, messageID); err != nil {
		return fmt.Errorf("remember message %s: %w", messageID, err)
	}
	return nil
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

// SyncVersionOf returns the version of the newest event applied for a thing, and whether there is
// one.
func (s *Store) SyncVersionOf(ctx context.Context, guildID snowflake.ID, thing string) (SyncVersion, bool, error) {
	var (
		message int64
		v       SyncVersion
	)
	err := s.db.QueryRowContext(ctx, "SELECT message_id, position FROM sync_versions WHERE guild_id = ? AND thing = ?",
		int64(guildID), thing).Scan(&message, &v.Position)
	if errors.Is(err, sql.ErrNoRows) {
		return SyncVersion{}, false, nil
	}
	if err != nil {
		return SyncVersion{}, false, fmt.Errorf("sync version of %s: %w", thing, err)
	}
	v.Message = snowflake.ID(message)
	return v, true, nil
}

// SetSyncVersion records the version of the newest event applied for a thing.
func (s *Store) SetSyncVersion(ctx context.Context, guildID snowflake.ID, thing string, v SyncVersion) error {
	return setSyncVersion(ctx, s.db, guildID, thing, v)
}

func setSyncVersion(ctx context.Context, db execer, guildID snowflake.ID, thing string, v SyncVersion) error {
	_, err := db.ExecContext(ctx, `
		INSERT INTO sync_versions (guild_id, thing, message_id, position) VALUES (?, ?, ?, ?)
		ON CONFLICT (guild_id, thing) DO UPDATE SET message_id = excluded.message_id, position = excluded.position`,
		int64(guildID), thing, int64(v.Message), v.Position)
	if err != nil {
		return fmt.Errorf("set sync version of %s: %w", thing, err)
	}
	return nil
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

// ApplySyncState applies a peer's snapshot and its version together, and forgets the messages in
// forget, so their events count again. It doesn't tell the listener, and roster dossiers aren't
// part of a snapshot.
func (s *Store) ApplySyncState(ctx context.Context, guildID snowflake.ID, v SyncVersion, settings func(*Settings, *[]Tally) error, data DataImport, forget []SeenMessage) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		var pauseChanged bool
		if err := importSettings(ctx, tx, guildID, settings, &pauseChanged); err != nil {
			return err
		}
		if _, _, err := importData(ctx, tx, guildID, data); err != nil {
			return err
		}
		for _, m := range forget {
			_, err := tx.ExecContext(ctx, "DELETE FROM sync_seen WHERE guild_id = ? AND kind = ? AND scope = ? AND message_id = ?",
				int64(guildID), m.Kind, m.Scope, int64(m.Message))
			if err != nil {
				return fmt.Errorf("forget message %s: %w", m.Message, err)
			}
		}
		return setSyncVersion(ctx, tx, guildID, SyncFloor, v)
	})
}
