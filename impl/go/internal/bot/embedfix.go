package bot

import (
	"bytes"
	"context"
	"log/slog"
	"runtime/debug"
	"strings"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"

	"github.com/nullposters/ciabot/impl/go/internal/embed"
	"github.com/nullposters/ciabot/impl/go/internal/media"
	"github.com/nullposters/ciabot/impl/go/internal/store"
)

// embedAPI is the part of Discord's REST API the embed fixer uses.
type embedAPI interface {
	CreateMessage(channelID snowflake.ID, messageCreate discord.MessageCreate, opts ...rest.RequestOpt) (*discord.Message, error)
	UpdateMessage(channelID snowflake.ID, messageID snowflake.ID, messageUpdate discord.MessageUpdate, opts ...rest.RequestOpt) (*discord.Message, error)
	SendTyping(channelID snowflake.ID, opts ...rest.RequestOpt) error
}

// videoFetcher gets a post's video for an upload (spec section 8.8). *media.Fetcher implements it.
type videoFetcher interface {
	Fetch(ctx context.Context, url string, limit int64) (*media.Video, error)
}

// fetchTimeout bounds one video fetch, waiting for the fetch before it included.
const fetchTimeout = time.Minute

// uploadTimeout bounds a whole message's embed fix when it uploads videos. It replaces the
// pipeline's shorter deadline: fetching and posting videos takes longer than a cover-up. Like
// that deadline, shutdown waits for it rather than cancelling it.
const uploadTimeout = 2 * time.Minute

// typingEvery re-sends the typing indicator, which Discord shows for about 10 seconds.
const typingEvery = 8 * time.Second

// embedFixer replies to links that barely preview in Discord with fixed links that do, and hides
// the original's previews (spec section 8). For rules that upload, it posts the video itself
// first (section 8.8). Its hook runs in the message pipeline after the cover-up, so it sees every
// message from a person, whatever the redaction settings (bypass prefix, pause, enabled, channel
// lists). Bots and webhooks, the bot's own messages included, never get here.
type embedFixer struct {
	settings settingsSource
	channels channelSource
	api      embedAPI
	// videos fetches videos to upload; nil switches uploads off (no yt-dlp on this host).
	videos videoFetcher
	// limit is a server's upload limit in bytes (uploadLimit by its boost tier).
	limit func(guildID snowflake.ID) int64
	log   *slog.Logger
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
	ref := &discord.MessageReference{MessageID: &target, ChannelID: &channelID, GuildID: &guildID}
	if len(fixes.Uploads) > 0 && f.videos != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), uploadTimeout)
		defer cancel()
	}

	uploaded := f.upload(ctx, log, guildID, channelID, ch, ref, fixes)
	var links []string
	for i, l := range fixes.Links {
		if !uploaded[i] {
			links = append(links, l)
		}
	}
	if len(links) > 0 {
		if _, err := f.api.CreateMessage(m.ChannelID, discord.MessageCreate{
			Content:          strings.Join(links, "\n"),
			MessageReference: ref,
			AllowedMentions:  noMentions(), // no pings, the replied-to author included
		}, rest.WithCtx(ctx)); err != nil {
			log.Error("embed fixes: reply failed",
				slog.String("missing", permissionHint(err, "Send Messages or Embed Links")),
				slog.Any("err", safeErr(err)))
			return
		}
	}
	log.Info("embed fixes: replied", slog.Int("links", len(links)), slog.Int("videos", len(fixes.Links)-len(links)),
		slog.Bool("hide_previews", fixes.HidePreviews))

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

// upload posts the video of each link whose rule uploads, each as its own reply (spec section
// 8.8), and reports which of fixes.Links went out as a video. A link whose video can't be fetched,
// doesn't fit or fails to post is left for the fixed-link reply. The video is only ever in memory,
// and dropped as soon as it's posted.
func (f *embedFixer) upload(ctx context.Context, log *slog.Logger, guildID, channelID snowflake.ID, ch channelInfo, ref *discord.MessageReference, fixes embed.Fixes) []bool {
	uploaded := make([]bool, len(fixes.Links))
	if len(fixes.Uploads) == 0 || f.videos == nil {
		return uploaded
	}
	if missing := ch.missing(discord.PermissionAttachFiles); len(missing) > 0 {
		log.Warn("embed fixes: can't upload videos, posting links", slog.String("missing", strings.Join(missing, ", ")))
		return uploaded
	}
	limit := int64(defaultUploadLimit)
	if f.limit != nil {
		limit = f.limit(guildID)
	}
	stopTyping := f.keepTyping(ctx, channelID)
	defer stopTyping()
	defer debug.FreeOSMemory() // give the videos' memory back right away, not at the next GC

	for _, u := range fixes.Uploads {
		ulog := log.With(slog.String("source", u.Source))
		start := time.Now()
		fctx, cancel := context.WithTimeout(ctx, fetchTimeout)
		v, err := f.videos.Fetch(fctx, u.Source, limit)
		cancel()
		if err != nil {
			ulog.Info("embed fixes: no video to upload, posting the link", slog.Any("err", err))
			continue
		}
		fetched := time.Since(start)
		_, err = f.api.CreateMessage(channelID, discord.MessageCreate{
			Files:            []*discord.File{discord.NewFile(v.Name, "", bytes.NewReader(v.Data))},
			MessageReference: ref,
			AllowedMentions:  noMentions(),
		}, rest.WithCtx(ctx))
		if err != nil {
			ulog.Error("embed fixes: video reply failed, posting the link",
				slog.Int("bytes", len(v.Data)),
				slog.String("missing", permissionHint(err, "Attach Files")),
				slog.Any("err", safeErr(err)))
			continue
		}
		uploaded[u.Index] = true
		ulog.Info("embed fixes: uploaded the video", slog.Int("bytes", len(v.Data)), slog.String("how", v.How),
			slog.Duration("fetch", fetched.Round(time.Millisecond)), slog.Duration("total", time.Since(start).Round(time.Millisecond)))
	}
	return uploaded
}

// keepTyping shows the typing indicator in the channel until the returned func is called. It is
// best effort: a failure is ignored.
func (f *embedFixer) keepTyping(ctx context.Context, channelID snowflake.ID) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(typingEvery)
		defer t.Stop()
		for {
			_ = f.api.SendTyping(channelID, rest.WithCtx(ctx))
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

// defaultUploadLimit is Discord's upload limit for every server without a higher boost tier
// (20 MiB since September 2026).
const defaultUploadLimit = 20 << 20

// uploadLimit is a server's upload limit by its boost tier (spec section 8.8, step 3).
func uploadLimit(tier discord.PremiumTier) int64 {
	switch tier {
	case discord.PremiumTier2:
		return 50 << 20
	case discord.PremiumTier3:
		return 100 << 20
	default:
		return defaultUploadLimit
	}
}
