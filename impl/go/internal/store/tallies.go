package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/disgoorg/snowflake/v2"
)

// Tally limits, in characters (runes) for text. MaxTallies is per server and
// enforced by CreateTally; the rest by Tally.Validate.
const (
	MaxTallies       = 25
	MaxTallyWords    = 50
	MaxReactionLen   = 100
	MaxTallyHeader   = 200
	MaxTallyCooldown = 7 * 24 * time.Hour
	MaxTopicExamples = 20
	MaxTopicExample  = 100
	// DefaultTopicThreshold is a topic's threshold when none is given.
	DefaultTopicThreshold = 35
)

// tallyName is what a tally may be called: short, lower-case, slash-command friendly.
var tallyName = regexp.MustCompile(`^[a-z0-9_-]{1,32}$`)

// Tally is a named counter: messages containing any of its words get its
// reaction, and their author's count for it goes up by one.
type Tally struct {
	// Name identifies the tally within its server. It can't be changed.
	Name string
	// Words trigger the tally (same match modes as trigger words).
	Words []Word
	// Reaction is one emoji (unicode, or a custom emoji as <:name:id>) or a
	// short word spelled in regional-indicator letters, e.g. "🇧🇦🇩".
	Reaction string
	// Header is shown above the leaderboard.
	Header string
	// Cooldown, when positive, is how long after a counted message the same
	// user's messages don't count again.
	Cooldown time.Duration
	// SkipURLs makes messages that contain a URL not count.
	SkipURLs bool
	// Topic is the tally's topic examples (spec section 5.1).
	Topic []string
	// TopicThreshold is how close a message must be to the topic, in percent. Zero means the
	// default.
	TopicThreshold int
}

// DefaultTallies returns the tallies a new server starts with: "js", the
// running joke where any mention of JS, even inside another word, gets BAD.
func DefaultTallies() []Tally {
	return []Tally{{
		Name:     "js",
		Words:    []Word{{Text: "js", Mode: MatchSubstring}},
		Reaction: "🇧🇦🇩",
		Header:   "Biggest JS enjoyers",
		SkipURLs: true,
	}}
}

// Validate reports every problem with t, joined.
func (t Tally) Validate() error {
	var errs []error
	if !tallyName.MatchString(t.Name) {
		errs = append(errs, fmt.Errorf("tally name %q must be 1-32 lower-case letters, digits, '-' or '_'", t.Name))
	}
	if len(t.Words) == 0 && len(t.Topic) == 0 {
		errs = append(errs, errors.New("a tally needs at least one word"))
	}
	errs = append(errs, validateWords(t.Words, MaxTallyWords)...)
	errs = append(errs, validateTopic(t.Topic)...)
	if t.TopicThreshold != 0 && (t.TopicThreshold < 1 || t.TopicThreshold > 100) {
		errs = append(errs, fmt.Errorf("topic threshold must be between 1 and 100, got %d", t.TopicThreshold))
	}
	if strings.TrimSpace(t.Reaction) == "" {
		errs = append(errs, errors.New("a tally needs a reaction"))
	} else if utf8.RuneCountInString(t.Reaction) > MaxReactionLen {
		errs = append(errs, fmt.Errorf("reaction is longer than %d characters", MaxReactionLen))
	}
	if utf8.RuneCountInString(t.Header) > MaxTallyHeader {
		errs = append(errs, fmt.Errorf("header is longer than %d characters", MaxTallyHeader))
	}
	if t.Cooldown < 0 {
		errs = append(errs, errors.New("cooldown can't be negative"))
	} else if t.Cooldown > MaxTallyCooldown {
		errs = append(errs, fmt.Errorf("cooldown is longer than %s", MaxTallyCooldown))
	} else if t.Cooldown%time.Second != 0 {
		errs = append(errs, errors.New("cooldown must be whole seconds"))
	}
	return errors.Join(errs...)
}

// validateTopic checks a tally's topic examples (spec section 5.1).
func validateTopic(topic []string) []error {
	var errs []error
	if len(topic) > MaxTopicExamples {
		errs = append(errs, fmt.Errorf("at most %d topic examples, got %d", MaxTopicExamples, len(topic)))
	}
	seen := make(map[string]bool, len(topic))
	for _, ex := range topic {
		switch {
		case strings.TrimSpace(ex) == "":
			errs = append(errs, errors.New("topic example is empty"))
		case strings.TrimSpace(ex) != ex:
			errs = append(errs, fmt.Errorf("topic example %q can't start or end with spaces", ex))
		case utf8.RuneCountInString(ex) > MaxTopicExample:
			errs = append(errs, fmt.Errorf("topic example %q is longer than %d characters", ex, MaxTopicExample))
		case seen[ex]:
			errs = append(errs, fmt.Errorf("topic example %q is listed twice", ex))
		}
		seen[ex] = true
	}
	return errs
}

// topicColumns are a tally's topic as stored: the examples as a JSON array, and the threshold.
func (t Tally) topicColumns() (string, int, error) {
	topic := t.Topic
	if topic == nil {
		topic = []string{}
	}
	raw, err := json.Marshal(topic)
	threshold := t.TopicThreshold
	if threshold == 0 {
		threshold = DefaultTopicThreshold
	}
	return string(raw), threshold, err
}

// LeaderboardEntry is one row of a tally's leaderboard.
type LeaderboardEntry struct {
	UserID snowflake.ID
	Count  int
}

// ErrTooManyTallies is returned by CreateTally when the server already has
// MaxTallies tallies.
var ErrTooManyTallies = fmt.Errorf("a server can have at most %d tallies", MaxTallies)

// CreateTally adds a tally to the server. It returns ErrExists if the server
// already has one with that name, or ErrTooManyTallies.
func (s *Store) CreateTally(ctx context.Context, guildID snowflake.ID, t Tally) error {
	defer s.changing(ctx)()
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM tallies WHERE guild_id = ?", int64(guildID)).Scan(&n); err != nil {
			return err
		}
		if n >= MaxTallies {
			return ErrTooManyTallies
		}
		return insertTally(ctx, tx, guildID, t)
	})
	if err != nil {
		return fmt.Errorf("create tally %q: %w", t.Name, err)
	}
	s.notify(ctx, guildID, Change{Kind: ChangeSettings})
	return nil
}

func insertTally(ctx context.Context, db execer, guildID snowflake.ID, t Tally) error {
	if err := t.Validate(); err != nil {
		return err
	}
	words, err := json.Marshal(t.Words)
	if err != nil {
		return err
	}
	topic, threshold, err := t.topicColumns()
	if err != nil {
		return err
	}
	res, err := db.ExecContext(ctx, `
		INSERT INTO tallies (guild_id, name, words, reaction, header, cooldown_s, skip_urls, topic, topic_threshold)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (guild_id, name) DO NOTHING`,
		int64(guildID), t.Name, string(words), t.Reaction, t.Header, int64(t.Cooldown/time.Second), t.SkipURLs, topic, threshold)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrExists
	}
	return nil
}

// UpdateTally replaces everything but the name of an existing tally. Counts are
// kept. It returns ErrNotFound if there is no such tally.
func (s *Store) UpdateTally(ctx context.Context, guildID snowflake.ID, t Tally) error {
	defer s.changing(ctx)()
	if err := updateTally(ctx, s.db, guildID, t); err != nil {
		return err
	}
	s.notify(ctx, guildID, Change{Kind: ChangeSettings})
	return nil
}

func updateTally(ctx context.Context, db execer, guildID snowflake.ID, t Tally) error {
	if err := t.Validate(); err != nil {
		return fmt.Errorf("update tally %q: %w", t.Name, err)
	}
	words, err := json.Marshal(t.Words)
	if err != nil {
		return err
	}
	topic, threshold, err := t.topicColumns()
	if err != nil {
		return err
	}
	res, err := db.ExecContext(ctx, `
		UPDATE tallies SET words = ?, reaction = ?, header = ?, cooldown_s = ?, skip_urls = ?, topic = ?, topic_threshold = ?
		WHERE guild_id = ? AND name = ?`,
		string(words), t.Reaction, t.Header, int64(t.Cooldown/time.Second), t.SkipURLs, topic, threshold, int64(guildID), t.Name)
	if err != nil {
		return fmt.Errorf("update tally %q: %w", t.Name, err)
	}
	return requireRow(res, "update tally %q", t.Name)
}

// ModifyTally loads a tally, lets fn change it and saves the result, all in one
// transaction, so two concurrent edits can't overwrite each other. The name
// can't change: whatever fn does to it is ignored. If fn returns an error or
// the result doesn't validate, nothing is saved and that error is returned. It
// returns the saved tally, or ErrNotFound if there is no such tally.
func (s *Store) ModifyTally(ctx context.Context, guildID snowflake.ID, name string, fn func(*Tally) error) (Tally, error) {
	defer s.changing(ctx)()
	var t Tally
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		row := tx.QueryRowContext(ctx, `
			SELECT name, words, reaction, header, cooldown_s, skip_urls, topic, topic_threshold
			FROM tallies WHERE guild_id = ? AND name = ?`, int64(guildID), name)
		var err error
		t, err = scanTally(row)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("tally %q: %w", name, ErrNotFound)
		}
		if err != nil {
			return fmt.Errorf("tally %q: %w", name, err)
		}
		if err := fn(&t); err != nil {
			return err
		}
		t.Name = name
		return updateTally(ctx, tx, guildID, t)
	})
	if err != nil {
		return Tally{}, err
	}
	s.notify(ctx, guildID, Change{Kind: ChangeSettings})
	return t, nil
}

// Tally returns one tally, or ErrNotFound.
func (s *Store) Tally(ctx context.Context, guildID snowflake.ID, name string) (Tally, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT name, words, reaction, header, cooldown_s, skip_urls, topic, topic_threshold
		FROM tallies WHERE guild_id = ? AND name = ?`, int64(guildID), name)
	t, err := scanTally(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Tally{}, fmt.Errorf("tally %q: %w", name, ErrNotFound)
	}
	if err != nil {
		return Tally{}, fmt.Errorf("tally %q: %w", name, err)
	}
	return t, nil
}

// Tallies returns all of the server's tallies, ordered by name.
func (s *Store) Tallies(ctx context.Context, guildID snowflake.ID) ([]Tally, error) {
	return listTallies(ctx, s.db, guildID)
}

// querier is satisfied by *sql.DB and *sql.Tx.
type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func listTallies(ctx context.Context, db querier, guildID snowflake.ID) ([]Tally, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT name, words, reaction, header, cooldown_s, skip_urls, topic, topic_threshold
		FROM tallies WHERE guild_id = ? ORDER BY name`, int64(guildID))
	if err != nil {
		return nil, fmt.Errorf("list tallies: %w", err)
	}
	defer rows.Close()
	out := []Tally{}
	for rows.Next() {
		t, err := scanTally(rows)
		if err != nil {
			return nil, fmt.Errorf("list tallies: %w", err)
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list tallies: %w", err)
	}
	return out, nil
}

func scanTally(row interface{ Scan(...any) error }) (Tally, error) {
	var (
		t        Tally
		words    string
		topic    string
		cooldown int64
	)
	if err := row.Scan(&t.Name, &words, &t.Reaction, &t.Header, &cooldown, &t.SkipURLs, &topic, &t.TopicThreshold); err != nil {
		return Tally{}, err
	}
	if err := json.Unmarshal([]byte(topic), &t.Topic); err != nil {
		return Tally{}, fmt.Errorf("decode topic: %w", err)
	}
	if len(t.Topic) == 0 {
		t.Topic = nil
	}
	if t.TopicThreshold == DefaultTopicThreshold {
		t.TopicThreshold = 0 // the default is kept as zero, so a tally reads back as it was written
	}
	if err := json.Unmarshal([]byte(words), &t.Words); err != nil {
		return Tally{}, fmt.Errorf("decode words: %w", err)
	}
	t.Cooldown = time.Duration(cooldown) * time.Second
	return t, nil
}

// DeleteTally removes a tally and its counts, or returns ErrNotFound.
func (s *Store) DeleteTally(ctx context.Context, guildID snowflake.ID, name string) error {
	defer s.changing(ctx)()
	res, err := s.db.ExecContext(ctx, "DELETE FROM tallies WHERE guild_id = ? AND name = ?", int64(guildID), name)
	if err != nil {
		return fmt.Errorf("delete tally %q: %w", name, err)
	}
	if err := requireRow(res, "delete tally %q", name); err != nil {
		return err
	}
	s.notify(ctx, guildID, Change{Kind: ChangeSettings}, Change{Kind: ChangeCounts, Tally: name})
	return nil
}

// ResetTally clears a tally's counts and keeps its settings. It returns
// ErrNotFound if there is no such tally.
func (s *Store) ResetTally(ctx context.Context, guildID snowflake.ID, name string) error {
	defer s.changing(ctx)()
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		if err := tallyExists(ctx, tx, guildID, name); err != nil {
			return fmt.Errorf("reset tally %q: %w", name, err)
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM tally_counts WHERE guild_id = ? AND tally = ?", int64(guildID), name); err != nil {
			return fmt.Errorf("reset tally %q: %w", name, err)
		}
		return nil
	})
	if err != nil {
		return err
	}
	s.notify(ctx, guildID, Change{Kind: ChangeCounts, Tally: name})
	return nil
}

// Increment counts one message by userID for the tally, at time at. Call it
// once per message, however many times the tally's words appear in it. If the
// tally has a cooldown and the user's last counted message was less than the
// cooldown before at, nothing changes and counted is false. It returns the
// user's count after the call, or ErrNotFound if there is no such tally.
//
// messageID, when not zero, is the message: it is remembered once counted, and a message already
// remembered for the tally (another bot counted it, spec section 13.4) isn't counted again.
func (s *Store) Increment(ctx context.Context, guildID snowflake.ID, tally string, userID snowflake.ID, at time.Time, messageID snowflake.ID) (count int, counted bool, err error) {
	defer s.changing(ctx)()
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		counted = false
		var cooldown int64
		err := tx.QueryRowContext(ctx, "SELECT cooldown_s FROM tallies WHERE guild_id = ? AND name = ?",
			int64(guildID), tally).Scan(&cooldown)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}

		var lastAt int64
		err = tx.QueryRowContext(ctx, "SELECT count, last_at FROM tally_counts WHERE guild_id = ? AND tally = ? AND user_id = ?",
			int64(guildID), tally, int64(userID)).Scan(&count, &lastAt)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			count = 0
		case err != nil:
			return err
		case cooldown > 0 && at.UnixMilli()-lastAt < cooldown*1000:
			return nil
		}
		if messageID != 0 {
			seen, err := seenMessage(ctx, tx, guildID, SeenCount, tally, messageID)
			if err != nil || seen {
				return err
			}
		}

		err = tx.QueryRowContext(ctx, `
			INSERT INTO tally_counts (guild_id, tally, user_id, count, last_at) VALUES (?, ?, ?, 1, ?)
			ON CONFLICT (guild_id, tally, user_id) DO UPDATE SET count = count + 1, last_at = MAX(last_at, excluded.last_at)
			RETURNING count`,
			int64(guildID), tally, int64(userID), at.UnixMilli()).Scan(&count)
		if err != nil {
			return err
		}
		counted = true
		if messageID != 0 {
			return remember(ctx, tx, guildID, SeenCount, tally, messageID)
		}
		return nil
	})
	if err != nil {
		return 0, false, fmt.Errorf("increment tally %q: %w", tally, err)
	}
	if counted && messageID != 0 {
		s.notify(ctx, guildID, Change{Kind: ChangeCount, Tally: tally, User: userID, Message: messageID, At: at})
	}
	return count, counted, nil
}

// Leaderboard returns the top n users of a tally by count. Ties go to whoever
// got there first, then to the lower user ID. It returns ErrNotFound if there
// is no such tally.
func (s *Store) Leaderboard(ctx context.Context, guildID snowflake.ID, tally string, n int) ([]LeaderboardEntry, error) {
	out := []LeaderboardEntry{}
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		if err := tallyExists(ctx, tx, guildID, tally); err != nil {
			return err
		}
		if n <= 0 {
			return nil
		}
		rows, err := tx.QueryContext(ctx, `
			SELECT user_id, count FROM tally_counts
			WHERE guild_id = ? AND tally = ? AND count > 0
			ORDER BY count DESC, last_at ASC, user_id ASC
			LIMIT ?`, int64(guildID), tally, n)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var (
				id int64
				e  LeaderboardEntry
			)
			if err := rows.Scan(&id, &e.Count); err != nil {
				return err
			}
			e.UserID = snowflake.ID(id)
			out = append(out, e)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("leaderboard %q: %w", tally, err)
	}
	return out, nil
}

func tallyExists(ctx context.Context, tx *sql.Tx, guildID snowflake.ID, name string) error {
	var one int
	err := tx.QueryRowContext(ctx, "SELECT 1 FROM tallies WHERE guild_id = ? AND name = ?", int64(guildID), name).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

// requireRow turns "no row affected" into ErrNotFound.
func requireRow(res sql.Result, format string, args ...any) error {
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf(format+": %w", append(args, err)...)
	}
	if n == 0 {
		return fmt.Errorf(format+": %w", append(args, ErrNotFound)...)
	}
	return nil
}
