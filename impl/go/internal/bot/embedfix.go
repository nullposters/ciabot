package bot

import (
	"bytes"
	"context"
	"errors"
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
// Its error may be a media.Reencoder: an offer to make a version of the video that fits.
type videoFetcher interface {
	Fetch(ctx context.Context, url string, limit int64) (*media.Video, error)
}

const (
	// fetchTimeout bounds fetching one video.
	fetchTimeout = time.Minute
	// uploadTimeout bounds all of a message's video replies, waiting for the upload slot included.
	// It replaces the pipeline's shorter deadline, which a cover-up fits but a video doesn't. A
	// re-encode isn't held to it: it gets media.EncodeBudget, and its video postTimeout.
	uploadTimeout = 90 * time.Second
	// postTimeout bounds posting a re-encoded video: the message's uploadTimeout is mostly gone by
	// then. A video's post is held to its context alone (ownTime), not to the restTimeout every
	// other request gets: a file made to fit the limit doesn't go up a slow line in that. In a
	// minute, 20 MiB need about 2.8 Mbit/s and 50 MiB about 7.
	postTimeout = time.Minute
	// replyTimeout bounds the fixed-link reply and hiding previews after video replies, with a
	// deadline of their own so slow videos never cost the links.
	replyTimeout = 30 * time.Second
	// typingEvery re-sends the typing indicator, which Discord shows for about 10 seconds.
	typingEvery = 8 * time.Second
)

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
	// slot lets one video at a time be fetched and posted, so at most one is in memory; nil
	// doesn't limit them.
	slot chan struct{}
	// stopping is done when the bot shuts down: video fetches and replies stop, and the links
	// still go out. nil never stops them.
	stopping context.Context
	// limit is a server's upload limit in bytes (uploadLimit by its boost tier).
	limit func(guildID snowflake.ID) int64
	log   *slog.Logger
	// uploadFor overrides uploadTimeout, encodeFor media.EncodeBudget, typingTick typingEvery and
	// freeMemory debug.FreeOSMemory, for tests.
	uploadFor  time.Duration
	encodeFor  time.Duration
	typingTick time.Duration
	freeMemory func()
}

// hook is the embed fixer's messageHook. It replies to the replay when the cover-up replaced the
// message (the original is gone then), else to the message itself. Problems are logged, never
// shown in the channel.
func (f *embedFixer) hook(ctx context.Context, in incoming, out outcome) {
	if excluded(in.settings, in.Message, store.FeatureEmbeds) {
		return
	}
	m := in.Message
	log := f.log.With(
		slog.String("guild_id", in.GuildID.String()),
		slog.String("channel_id", m.ChannelID.String()),
		slog.String("message_id", m.ID.String()),
	)
	settings := in.settings
	if settings == nil {
		loaded, err := f.settings.Settings(ctx, in.GuildID)
		if err != nil {
			log.Error("embed fixes: load settings", slog.Any("err", err))
			return
		}
		settings = &loaded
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

	uploaded := make([]bool, len(fixes.Links))
	if len(fixes.Uploads) > 0 && f.videos != nil {
		uploaded = f.upload(log, guildID, channelID, ch, ref, fixes)
		// The pipeline's deadline may have passed while the videos went out.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), replyTimeout)
		defer cancel()
	}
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
// doesn't fit or fails to post is left for the fixed-link reply. The video is held in memory, not
// kept anywhere, and dropped once it's posted.
func (f *embedFixer) upload(log *slog.Logger, guildID, channelID snowflake.ID, ch channelInfo, ref *discord.MessageReference, fixes embed.Fixes) []bool {
	uploaded := make([]bool, len(fixes.Links))
	if missing := ch.missing(discord.PermissionAttachFiles); len(missing) > 0 {
		log.Warn("embed fixes: can't upload videos, posting links", slog.String("missing", strings.Join(missing, ", ")))
		return uploaded
	}
	limit := int64(defaultUploadLimit)
	if f.limit != nil {
		limit = f.limit(guildID)
	}
	base := f.stopping
	if base == nil {
		base = context.Background()
	}
	timeout := f.uploadFor
	if timeout <= 0 {
		timeout = uploadTimeout
	}
	ctx, cancel := context.WithTimeout(base, timeout)
	defer cancel()
	// Typing lasts until the videos or their links are out: a re-encode outlives ctx.
	stopTyping := f.keepTyping(base, channelID)
	defer stopTyping()

	for _, u := range fixes.Uploads {
		if f.uploadOne(ctx, base, log.With(slog.String("source", u.Source)), channelID, ref, u.Source, limit) {
			uploaded[u.Index] = true
		}
	}
	return uploaded
}

// uploadOne fetches and posts one video while holding the upload slot, and reports whether it went
// out. ctx is the message's time for its videos. When the fetch offers to re-encode the video, that
// runs past ctx, on a budget of its own under base, which only ends when the bot shuts down; the
// slot is held throughout, so one video at a time is fetched, encoded and in memory.
func (f *embedFixer) uploadOne(ctx, base context.Context, log *slog.Logger, channelID snowflake.ID, ref *discord.MessageReference, source string, limit int64) bool {
	if ctx.Err() != nil {
		// An earlier link's video took what time the message had, or the bot is shutting down.
		log.Info("embed fixes: no time left for the video, posting the link", slog.Any("err", ctx.Err()))
		return false
	}
	if f.slot != nil {
		select {
		case f.slot <- struct{}{}:
			defer func() { <-f.slot }()
		case <-ctx.Done():
			log.Info("embed fixes: no time left for the video, posting the link", slog.Any("err", ctx.Err()))
			return false
		}
	}
	free := f.freeMemory
	if free == nil {
		free = debug.FreeOSMemory
	}
	defer free() // give the video's memory back now, not at some later GC

	start := time.Now()
	fctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	v, err := f.videos.Fetch(fctx, source, limit)
	cancel()
	fetched := time.Since(start)
	postCtx := ctx
	var encoded []any // what a re-encode adds to the log: the video's length and how long it took
	var enc media.Reencoder
	if errors.As(err, &enc) {
		log.Info("embed fixes: re-encoding the video to fit", slog.Any("cause", safeErr(err)), slog.Float64("video_secs", enc.Seconds()))
		budget := f.encodeFor
		if budget <= 0 {
			budget = media.EncodeBudget
		}
		// The fetch may have downloaded files and dropped them, for their codec or their size. The
		// encode allocates next to nothing here, so no collection would come by to give that memory
		// back while ffmpeg needs it.
		free()
		began := time.Now()
		ectx, cancel := context.WithTimeout(base, budget)
		v, err = enc.Run(ectx)
		cancel()
		encoded = []any{slog.Float64("video_secs", enc.Seconds()), slog.Duration("encode", time.Since(began).Round(time.Millisecond))}
		if err != nil {
			log.With(encoded...).Warn("embed fixes: re-encode failed, posting the link", slog.Any("err", safeErr(err)))
			return false
		}
		var cancelPost context.CancelFunc
		postCtx, cancelPost = context.WithTimeout(base, postTimeout)
		defer cancelPost()
	}
	if err != nil {
		log.Info("embed fixes: no video to upload, posting the link", slog.Any("err", safeErr(err)))
		return false
	}
	if postCtx.Err() != nil {
		log.Info("embed fixes: no time left to post the video, posting the link", slog.Any("err", postCtx.Err()))
		return false
	}
	_, err = f.api.CreateMessage(channelID, discord.MessageCreate{
		Files:            []*discord.File{discord.NewFile(v.Name, "", bytes.NewReader(v.Data))},
		MessageReference: ref,
		AllowedMentions:  noMentions(),
	}, rest.WithCtx(ownTime(postCtx)))
	if err != nil {
		log.Error("embed fixes: video reply failed, posting the link",
			slog.Int("bytes", len(v.Data)),
			slog.String("missing", permissionHint(err, "Attach Files")),
			slog.Any("err", safeErr(err)))
		return false
	}
	log.With(encoded...).Info("embed fixes: uploaded the video", slog.Int("bytes", len(v.Data)), slog.String("how", v.How), slog.String("format", v.Format),
		slog.Duration("fetch", fetched.Round(time.Millisecond)), slog.Duration("total", time.Since(start).Round(time.Millisecond)))
	return true
}

// keepTyping shows the typing indicator in the channel until the returned func is called, or ctx is
// done. It is best effort: a failure is ignored.
func (f *embedFixer) keepTyping(ctx context.Context, channelID snowflake.ID) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	every := f.typingTick
	if every <= 0 {
		every = typingEvery
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(every)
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

// defaultUploadLimit is Discord's upload limit for a server below Boost Level 2 (spec section 8.8,
// step 3).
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
