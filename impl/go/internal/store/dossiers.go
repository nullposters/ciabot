package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/disgoorg/snowflake/v2"
)

const DossierWindowDays = 90

type DossierTopic struct {
	Name     string   `json:"name"`
	Examples []string `json:"examples"`
	Emoji    string   `json:"emoji,omitempty"`
}

type DossierSettings struct {
	Active       bool
	Initialized  bool
	Channels     []snowflake.ID
	ShareChannel snowflake.ID
	Topics       []DossierTopic
}

type DossierSummary struct {
	Since      time.Time `json:"-"`
	Messages   int
	Scored     int
	Redactions int
	Hours      [24]int
	Channels   map[snowflake.ID]int
	Replies    map[snowflake.ID]int
	Topics     map[string]int
}

type DossierActivity struct {
	Guild, User, Message, Channel, ReplyTo snowflake.ID
	Sent                                   time.Time
	Redacted                               bool
}

func (s *Store) DossierSettings(ctx context.Context, guild snowflake.ID) (DossierSettings, error) {
	return readDossierSettings(ctx, s.db, guild)
}

type dossierQuerier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func readDossierSettings(ctx context.Context, db dossierQuerier, guild snowflake.ID) (DossierSettings, error) {
	var cfg DossierSettings
	var since int64
	var channels, topics string
	err := db.QueryRowContext(ctx, `SELECT active_since, channels, share_channel, topics
		FROM dossier_guilds WHERE guild_id = ?`, guild.String()).Scan(&since, &channels, &cfg.ShareChannel, &topics)
	if errors.Is(err, sql.ErrNoRows) {
		return cfg, nil
	}
	if err != nil {
		return cfg, err
	}
	cfg.Active, cfg.Initialized = since != 0, true
	if err := json.Unmarshal([]byte(channels), &cfg.Channels); err != nil {
		return cfg, err
	}
	err = json.Unmarshal([]byte(topics), &cfg.Topics)
	return cfg, err
}

func (s *Store) ActivateDossiers(ctx context.Context, guild snowflake.ID, cfg DossierSettings, roster []snowflake.ID, now time.Time) (int, error) {
	channels, err := json.Marshal(cfg.Channels)
	if err != nil {
		return 0, err
	}
	var count int
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		existing, err := readDossierSettings(ctx, tx, guild)
		if err != nil {
			return err
		}
		if existing.Active {
			return ErrExists
		}
		if existing.Initialized {
			if _, err := tx.ExecContext(ctx, `UPDATE dossier_guilds SET active_since=?, channels=?, share_channel=? WHERE guild_id=?`,
				now.UnixMilli(), string(channels), cfg.ShareChannel.String(), guild.String()); err != nil {
				return err
			}
		} else {
			if _, err := tx.ExecContext(ctx, `INSERT INTO dossier_guilds (guild_id, active_since, channels, share_channel) VALUES (?, ?, ?, ?)`,
				guild.String(), now.UnixMilli(), string(channels), cfg.ShareChannel.String()); err != nil {
				return err
			}
			for _, user := range roster {
				if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO dossier_members VALUES (?, ?, ?)`,
					guild.String(), user.String(), now.UnixMilli()); err != nil {
					return err
				}
			}
		}
		return tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM dossier_members WHERE guild_id=?`, guild.String()).Scan(&count)
	})
	return count, err
}

func (s *Store) DeactivateDossiers(ctx context.Context, guild snowflake.ID) error {
	_, err := s.db.ExecContext(ctx, `UPDATE dossier_guilds SET active_since=0 WHERE guild_id=?`, guild.String())
	return err
}

func (s *Store) AddDossierMember(ctx context.Context, guild, user snowflake.ID, now time.Time) (bool, error) {
	result, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO dossier_members
		SELECT guild_id, ?, ? FROM dossier_guilds WHERE guild_id=? AND active_since>0`,
		user.String(), now.UnixMilli(), guild.String())
	return dossierChanged(result, err)
}

func (s *Store) RemoveDossierMember(ctx context.Context, guild, user snowflake.ID) (bool, error) {
	result, err := s.db.ExecContext(ctx, `DELETE FROM dossier_members WHERE guild_id=? AND user_id=?`, guild.String(), user.String())
	return dossierChanged(result, err)
}

func dossierChanged(result sql.Result, err error) (bool, error) {
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	return count != 0, err
}

func (s *Store) SetDossierTopics(ctx context.Context, guild snowflake.ID, topics []DossierTopic) error {
	body, err := json.Marshal(topics)
	if err != nil {
		return err
	}
	changed, err := dossierChanged(s.db.ExecContext(ctx, `UPDATE dossier_guilds SET topics=? WHERE guild_id=?`, string(body), guild.String()))
	if err == nil && !changed {
		return ErrNotFound
	}
	return err
}

func dossierDay(t time.Time) int64 { return t.Unix() / 86400 }

// RecordDossierActivity applies the baseline counts once, and returns the topics
// to score asynchronously for a newly accepted message.
func (s *Store) RecordDossierActivity(ctx context.Context, a DossierActivity) ([]DossierTopic, error) {
	var topics []DossierTopic
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		cfg, err := readDossierSettings(ctx, tx, a.Guild)
		if err != nil || !cfg.Active || !slices.Contains(cfg.Channels, a.Channel) {
			return err
		}
		day := dossierDay(a.Sent)
		changed, err := dossierChanged(tx.ExecContext(ctx, `INSERT OR IGNORE INTO dossier_receipts (guild_id, user_id, message_id, day)
			SELECT m.guild_id, m.user_id, ?, ? FROM dossier_members m JOIN dossier_guilds g USING (guild_id)
			WHERE m.guild_id=? AND m.user_id=? AND m.enrolled_at<=? AND g.active_since<=? AND g.active_since>0`,
			a.Message.String(), day, a.Guild.String(), a.User.String(), a.Sent.UnixMilli(), a.Sent.UnixMilli()))
		if err != nil || !changed {
			return err
		}
		totals, err := readDossierDay(ctx, tx, a, day)
		if err != nil {
			return err
		}
		totals.Messages++
		totals.Hours[a.Sent.UTC().Hour()]++
		if a.Redacted {
			totals.Redactions++
		}
		if a.ReplyTo != 0 && a.ReplyTo != a.User {
			totals.Replies[a.ReplyTo]++
		}
		topics = cfg.Topics
		return writeDossierDay(ctx, tx, a, day, totals)
	})
	return topics, err
}

// RecordDossierScore supplements an existing message receipt. Tasks queued before
// deactivation or removal cannot recreate activity. A newly counted hit returns
// the currently configured emoji, if any, after committing the count.
func (s *Store) RecordDossierScore(ctx context.Context, a DossierActivity, topic string) (string, error) {
	var emoji string
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		changed, err := dossierChanged(tx.ExecContext(ctx, `UPDATE dossier_receipts SET scored=1
			WHERE guild_id=? AND user_id=? AND message_id=? AND scored=0 AND EXISTS
			(SELECT 1 FROM dossier_guilds WHERE guild_id=? AND active_since>0 AND active_since<=?)`,
			a.Guild.String(), a.User.String(), a.Message.String(), a.Guild.String(), a.Sent.UnixMilli()))
		if err != nil || !changed {
			return err
		}
		day := dossierDay(a.Sent)
		totals, err := readDossierDay(ctx, tx, a, day)
		if err != nil {
			return err
		}
		if totals.Messages == 0 {
			return nil
		}
		totals.Scored++
		if topic != "" {
			totals.Topics[topic]++
			cfg, err := readDossierSettings(ctx, tx, a.Guild)
			if err != nil {
				return err
			}
			for _, configured := range cfg.Topics {
				if configured.Name == topic {
					emoji = configured.Emoji
					break
				}
			}
		}
		return writeDossierDay(ctx, tx, a, day, totals)
	})
	if err != nil {
		return "", err
	}
	return emoji, nil
}

func newDossierSummary() DossierSummary {
	return DossierSummary{Channels: map[snowflake.ID]int{}, Replies: map[snowflake.ID]int{}, Topics: map[string]int{}}
}

func readDossierDay(ctx context.Context, db dossierQuerier, a DossierActivity, day int64) (DossierSummary, error) {
	totals := newDossierSummary()
	var body string
	err := db.QueryRowContext(ctx, `SELECT totals FROM dossier_days WHERE guild_id=? AND user_id=? AND channel_id=? AND day=?`,
		a.Guild.String(), a.User.String(), a.Channel.String(), day).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return totals, nil
	}
	if err != nil {
		return totals, err
	}
	err = json.Unmarshal([]byte(body), &totals)
	return totals, err
}

func writeDossierDay(ctx context.Context, tx *sql.Tx, a DossierActivity, day int64, totals DossierSummary) error {
	body, err := json.Marshal(totals)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO dossier_days VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(guild_id, user_id, channel_id, day) DO UPDATE SET totals=excluded.totals`,
		a.Guild.String(), a.User.String(), a.Channel.String(), day, string(body))
	return err
}

func (s *Store) ReadDossier(ctx context.Context, guild, user snowflake.ID, visible []snowflake.ID, now time.Time) (DossierSummary, error) {
	totals := newDossierSummary()
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		var since int64
		err := tx.QueryRowContext(ctx, `SELECT m.enrolled_at FROM dossier_members m JOIN dossier_guilds g USING (guild_id)
			WHERE m.guild_id=? AND m.user_id=? AND g.active_since>0`, guild.String(), user.String()).Scan(&since)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		totals.Since = time.UnixMilli(since)
		rows, err := tx.QueryContext(ctx, `SELECT channel_id, totals FROM dossier_days
			WHERE guild_id=? AND user_id=? AND day BETWEEN ? AND ?`, guild.String(), user.String(),
			dossierDay(now)-DossierWindowDays+1, dossierDay(now))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var channel snowflake.ID
			var body string
			if err := rows.Scan(&channel, &body); err != nil {
				return err
			}
			if !slices.Contains(visible, channel) {
				continue
			}
			var day DossierSummary
			if err := json.Unmarshal([]byte(body), &day); err != nil {
				return err
			}
			totals.Messages += day.Messages
			totals.Scored += day.Scored
			totals.Redactions += day.Redactions
			totals.Channels[channel] += day.Messages
			for i, count := range day.Hours {
				totals.Hours[i] += count
			}
			for id, count := range day.Replies {
				totals.Replies[id] += count
			}
			for topic, count := range day.Topics {
				totals.Topics[topic] += count
			}
		}
		return rows.Err()
	})
	return totals, err
}

func (s *Store) PruneDossiers(ctx context.Context, now time.Time) error {
	cutoff := dossierDay(now) - DossierWindowDays + 1
	return s.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM dossier_receipts WHERE day<?`, cutoff); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM dossier_days WHERE day<?`, cutoff)
		return err
	})
}
