package bot

import (
	"context"
	"log/slog"
	"strings"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"

	"github.com/nullposters/ciabot/impl/go/internal/embed"
	"github.com/nullposters/ciabot/impl/go/internal/store"
)

// embedAPI is the part of Discord's REST API the embed fixer uses.
type embedAPI interface {
	CreateMessage(channelID snowflake.ID, messageCreate discord.MessageCreate, opts ...rest.RequestOpt) (*discord.Message, error)
	UpdateMessage(channelID snowflake.ID, messageID snowflake.ID, messageUpdate discord.MessageUpdate, opts ...rest.RequestOpt) (*discord.Message, error)
}

// embedFixer replies to links that barely preview in Discord with fixed links that do, and hides
// the original's previews (spec section 8). Its hook runs in the message pipeline after the
// cover-up, so it sees every message from a person, whatever the redaction settings (bypass
// prefix, pause, enabled, channel lists). Bots and webhooks, the bot's own messages included,
// never get here.
type embedFixer struct {
	settings settingsSource
	channels channelSource
	api      embedAPI
	log      *slog.Logger
}

// hook is the embed fixer's messageHook. It replies to the replay when the cover-up replaced the
// message (the original is gone then), else to the message itself. Problems are logged, never
// shown in the channel.
func (f *embedFixer) hook(ctx context.Context, in incoming, out outcome) {
	m := in.Message
	log := f.log.With(
		slog.String("guild_id", in.GuildID.String()),
		slog.String("channel_id", m.ChannelID.String()),
		slog.String("message_id", m.ID.String()),
	)
	settings, err := f.settings.Settings(ctx, in.GuildID)
	if err != nil {
		log.Error("embed fixes: load settings", slog.Any("err", err))
		return
	}
	if !settings.EmbedsEnabled || len(settings.EmbedFixes) == 0 {
		return
	}
	fixes := embed.Find(m.Content, store.EmbedRules(settings.EmbedFixes))
	if len(fixes.Links) == 0 {
		return
	}

	ch, err := f.channels.channel(ctx, in.GuildID, m.ChannelID)
	if err != nil {
		log.Error("embed fixes: look up channel", slog.Any("err", err))
		return
	}
	send := discord.PermissionSendMessages
	if ch.ThreadID != 0 {
		send = discord.PermissionSendMessagesInThreads
	}
	if missing := ch.missing(send, discord.PermissionEmbedLinks); len(missing) > 0 {
		log.Warn("embed fixes: missing permissions, no reply", slog.String("missing", strings.Join(missing, ", ")))
		return
	}

	target, flags := m.ID, m.Flags
	if out.Replay != nil {
		target, flags = out.Replay.ID, out.Replay.Flags
	}
	guildID, channelID := in.GuildID, m.ChannelID
	if _, err := f.api.CreateMessage(m.ChannelID, discord.MessageCreate{
		Content:          strings.Join(fixes.Links, "\n"),
		MessageReference: &discord.MessageReference{MessageID: &target, ChannelID: &channelID, GuildID: &guildID},
		AllowedMentions:  noMentions(), // no pings, the replied-to author included
	}, rest.WithCtx(ctx)); err != nil {
		log.Error("embed fixes: reply failed",
			slog.String("missing", permissionHint(err, "Send Messages or Embed Links")),
			slog.Any("err", safeErr(err)))
		return
	}
	log.Info("embed fixes: replied", slog.Int("links", len(fixes.Links)), slog.Bool("hide_previews", fixes.HidePreviews))

	if !fixes.HidePreviews {
		return
	}
	if missing := ch.missing(discord.PermissionManageMessages); len(missing) > 0 {
		log.Warn("embed fixes: can't hide previews", slog.String("missing", strings.Join(missing, ", ")))
		return
	}
	// Only SUPPRESS_EMBEDS may change on someone else's message, so keep its other flags as they are.
	flags = flags.Add(discord.MessageFlagSuppressEmbeds)
	if _, err := f.api.UpdateMessage(m.ChannelID, target, discord.MessageUpdate{Flags: &flags}, rest.WithCtx(ctx)); err != nil {
		log.Error("embed fixes: hiding previews failed, reply kept",
			slog.String("missing", permissionHint(err, "Manage Messages")),
			slog.Any("err", safeErr(err)))
	}
}
