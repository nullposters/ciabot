package bot

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"

	"github.com/nullposters/ciabot/impl/go/internal/syncroles"
)

func (r *syncRunner) startRoles(ctx context.Context, guild, self snowflake.ID) func() {
	if r.roles == nil {
		return func() {}
	}
	if r.roleGuild != guild {
		r.log.Error("sync roles: channel belongs to a different server",
			slog.String("server", guild.String()), slog.String("expected", r.roleGuild.String()))
		return func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.runRoles(ctx, guild, self)
	}()
	return func() { cancel(); <-done }
}

func (r *syncRunner) runRoles(ctx context.Context, guild, self snowflake.ID) {
	body, err := syncroles.Encode(guild, r.channel, r.roles)
	if err != nil {
		r.log.Error("sync roles: encode announcement", slog.Any("err", err))
		return
	}
	registry := syncroles.Registry{}
	var sent time.Time
	var cursor snowflake.ID
	var previous map[string]snowflake.ID
	tick := time.NewTicker(syncroles.Poll)
	defer tick.Stop()
	for {
		call, cancel := context.WithTimeout(ctx, syncroles.Poll)
		now := r.now()
		if now.Sub(sent) >= syncroles.Refresh {
			posted, err := r.api.CreateMessage(r.channel, discord.MessageCreate{
				Content:         "CIABot role announcement",
				Files:           []*discord.File{discord.NewFile(syncroles.Filename, "", bytes.NewReader(body))},
				AllowedMentions: noMentions(),
			}, rest.WithCtx(call))
			if err != nil {
				r.log.Warn("sync roles: could not announce", slog.Any("err", safeErr(err)))
			} else {
				sent = now
				registry.Observe(self, posted.ID, r.roles)
				r.log.Info("sync roles: announced", slog.Any("roles", r.roles))
			}
		}
		next, err := r.readRoles(call, guild, self, now, cursor, registry)
		if err != nil {
			r.log.Warn("sync roles: could not read announcements", slog.Any("err", safeErr(err)))
		} else {
			cursor = next
		}
		cancel()
		owners := registry.Owners(r.now())
		if previous == nil || !maps.Equal(owners, previous) {
			r.log.Info("sync roles: resolved", slog.String("video", roleOwner(owners["video"])), slog.String("dossiers", roleOwner(owners["dossiers"])))
			previous = owners
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			return
		}
	}
}

func roleOwner(id snowflake.ID) string {
	if id == 0 {
		return "unclaimed"
	}
	return id.String()
}

// readRoles has its own in-memory cursor. A restart sees still-live announcements even when the
// settings sync cursor predates them or is already past them.
func (r *syncRunner) readRoles(ctx context.Context, guild, self snowflake.ID, now time.Time, cursor snowflake.ID, registry syncroles.Registry) (snowflake.ID, error) {
	floor := max(cursor, snowflake.New(now.Add(-syncroles.Lease)))
	newest := cursor
	var before snowflake.ID
	for {
		page, err := r.api.GetMessages(r.channel, 0, before, 0, syncPage, rest.WithCtx(ctx))
		if err != nil {
			return cursor, err
		}
		oldest := before
		for _, message := range page {
			if oldest == 0 || message.ID < oldest {
				oldest = message.ID
			}
			if message.ID <= floor || (before != 0 && message.ID >= before) {
				continue
			}
			newest = max(newest, message.ID)
			if err := r.readRoleMessage(ctx, guild, self, message, registry); err != nil {
				return cursor, fmt.Errorf("read role message %s: %w", message.ID, err)
			}
		}
		if len(page) < syncPage || oldest <= floor || oldest == before {
			return newest, nil
		}
		before = oldest
	}
}

func (r *syncRunner) readRoleMessage(ctx context.Context, guild, self snowflake.ID, message discord.Message, registry syncroles.Registry) error {
	if message.ChannelID != r.channel || !message.Author.Bot || message.WebhookID != nil ||
		(message.Author.ID != self && !slices.Contains(r.rolePeers, message.Author.ID)) || len(message.Attachments) != 1 {
		return nil
	}
	a := message.Attachments[0]
	if a.Filename != syncroles.Filename || a.Size > syncroles.MaxSize {
		return nil
	}
	body, err := r.fetch(ctx, a.URL, syncroles.MaxSize)
	var tooBig fileProblems
	if errors.As(err, &tooBig) {
		return nil
	}
	if err != nil {
		return err
	}
	roles, ok := syncroles.Decode(body, guild, r.channel)
	if ok {
		registry.Observe(message.Author.ID, message.ID, roles)
	}
	return nil
}
