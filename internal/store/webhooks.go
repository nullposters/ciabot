package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/disgoorg/snowflake/v2"
)

// Webhook is the bot's cached webhook for one channel, used to replay messages.
type Webhook struct {
	ChannelID snowflake.ID
	ID        snowflake.ID
	// Token lets the bot execute the webhook. It's a secret: never log it.
	Token string
}

// String keeps the token out of %v and %s output.
func (w Webhook) String() string {
	return fmt.Sprintf("Webhook{channel:%s id:%s}", w.ChannelID, w.ID)
}

// GoString keeps the token out of %#v output too.
func (w Webhook) GoString() string { return w.String() }

// Webhook returns the cached webhook for a channel, or ErrNotFound.
func (s *Store) Webhook(ctx context.Context, channelID snowflake.ID) (Webhook, error) {
	var id int64
	w := Webhook{ChannelID: channelID}
	err := s.db.QueryRowContext(ctx, "SELECT webhook_id, token FROM webhooks WHERE channel_id = ?",
		int64(channelID)).Scan(&id, &w.Token)
	if errors.Is(err, sql.ErrNoRows) {
		return Webhook{}, fmt.Errorf("webhook for channel %s: %w", channelID, ErrNotFound)
	}
	if err != nil {
		return Webhook{}, fmt.Errorf("webhook for channel %s: %w", channelID, err)
	}
	w.ID = snowflake.ID(id)
	return w, nil
}

// PutWebhook caches a channel's webhook, replacing any previous one.
func (s *Store) PutWebhook(ctx context.Context, w Webhook) error {
	if w.ChannelID == 0 || w.ID == 0 || w.Token == "" {
		return errors.New("put webhook: channel ID, webhook ID and token are required")
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO webhooks (channel_id, webhook_id, token) VALUES (?, ?, ?)
		ON CONFLICT (channel_id) DO UPDATE SET webhook_id = excluded.webhook_id, token = excluded.token`,
		int64(w.ChannelID), int64(w.ID), w.Token)
	if err != nil {
		return fmt.Errorf("put webhook for channel %s: %w", w.ChannelID, err)
	}
	return nil
}

// DeleteWebhook forgets a channel's webhook, e.g. after Discord reports it
// deleted. Deleting one that isn't cached is not an error.
func (s *Store) DeleteWebhook(ctx context.Context, channelID snowflake.ID) error {
	if _, err := s.db.ExecContext(ctx, "DELETE FROM webhooks WHERE channel_id = ?", int64(channelID)); err != nil {
		return fmt.Errorf("delete webhook for channel %s: %w", channelID, err)
	}
	return nil
}
