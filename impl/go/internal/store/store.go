// Package store keeps the bot's state in SQLite: per-server settings, tallies
// and their counts, and the webhook cache. It uses modernc.org/sqlite (pure Go),
// so the binary still builds with CGO_ENABLED=0.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/disgoorg/snowflake/v2"
	_ "modernc.org/sqlite" // registers the "sqlite" driver
)

// Errors returned by the store. Compare with errors.Is.
var (
	ErrNotFound = errors.New("not found")
	ErrExists   = errors.New("already exists")
)

// Store is the bot's database. It is safe for concurrent use.
type Store struct {
	db *sql.DB
	// listener hears changes to a server's records (SetListener); nil when nobody listens.
	listener atomic.Pointer[func(snowflake.ID, Change)]
	// gate is held shared from a change until the listener heard it, and alone by Still.
	gate sync.RWMutex
}

// Open opens (creating if needed) the database at path and applies any pending
// migrations.
func Open(ctx context.Context, path string) (*Store, error) {
	q := url.Values{}
	q.Add("_pragma", "foreign_keys(1)")
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "synchronous(NORMAL)")
	db, err := sql.Open("sqlite", "file:"+uriPath(path)+"?"+q.Encode())
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	// One connection: SQLite has a single writer anyway, and this keeps writes
	// from failing with SQLITE_BUSY under load. The bot's traffic is tiny.
	db.SetMaxOpenConns(1)

	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	if err := migrate(ctx, db); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate %s: %w", path, err)
	}
	return &Store{db: db}, nil
}

// uriPath escapes the characters that would end or corrupt the path part of a
// SQLite URI filename. SQLite decodes %XX escapes in URI paths.
func uriPath(path string) string {
	return strings.NewReplacer("%", "%25", "?", "%3F", "#", "%23").Replace(path)
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// inTx runs fn in a transaction, committing if it returns nil.
func (s *Store) inTx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}
