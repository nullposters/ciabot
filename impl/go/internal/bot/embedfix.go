package bot

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"

	"github.com/nullposters/ciabot/impl/go/internal/embed"
	"github.com/nullposters/ciabot/impl/go/internal/media"
	"github.com/nullposters/ciabot/impl/go/internal/redact"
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
	// replyTimeout bounds the fixed-link reply and hiding previews, with a deadline of their own so
	// slow reactions or videos never cost the links.
	replyTimeout = 30 * time.Second
	// maxUploads is how many videos are fetched and posted at once, at most one per server, so a
	// server's slow links leave a slot for the others. Each is held in memory.
	maxUploads = 2
	// encodeWait is how long a re-encode waits for the bot's other tools: long enough for a fetch that
	// is under way to end, but not for another re-encode.
	encodeWait = fetchTimeout + 5*time.Second
	// typingEvery re-sends the typing indicator, which Discord shows for about 10 seconds.
	typingEvery = 8 * time.Second
)

// embedFixer replies to links that barely preview in Discord with fixed links that do, and hides
// the original's previews (spec section 8). For rules that upload, it posts the video itself
// first (section 8.8). When the pipeline already replaced the message with its links fixed (section
// 8.5), only the tracking sticker (section 8.6) is left to do. Its hook runs in the message pipeline after the cover-up, so it sees every
// message from a person, whatever the redaction settings (bypass prefix, pause, enabled, channel
// lists). Bots and webhooks, the bot's own messages included, never get here.
type embedFixer struct {
	settings settingsSource
	channels channelSource
	api      embedAPI
	// videos fetches videos to upload; nil switches uploads off (no yt-dlp on this host).
	videos videoFetcher
	// slot holds a place for each video being fetched and posted (maxUploads), which bounds how many
	// are in memory; nil doesn't limit them.
	slot chan struct{}
	// tools says when yt-dlp and ffmpeg may run; nil doesn't limit them.
	tools *toolGate
	// guildSlots holds a chan struct{} of one per server: its videos wait here for each other, before
	// they take a slot.
	guildSlots sync.Map // snowflake.ID -> chan struct{}
	// stopping is done when the bot shuts down: video fetches and replies stop, and the links
	// still go out. nil never stops them.
	stopping context.Context
	// limit is a server's upload limit in bytes (uploadLimit by its boost tier).
	limit func(guildID snowflake.ID) int64
	// rng draws the tracking sticker's chance.
	rng redact.Rand
	log *slog.Logger
	// uploadFor overrides uploadTimeout, encodeFor media.EncodeBudget, typingTick typingEvery and
	// freeMemory debug.FreeOSMemory, for tests.
	uploadFor  time.Duration
	encodeFor  time.Duration
	typingTick time.Duration
	freeMemory func()

	// stickerMu guards lastSticker, when each person last got the tracking sticker, by the time of
	// their message. It's kept in memory only.
	stickerMu   sync.Mutex
	lastSticker map[stickerKey]time.Time
}

// stickerKey is a person in a server.
type stickerKey struct{ guild, user snowflake.ID }

// hook is the embed fixer's messageHook. It replies to the replay when the cover-up replaced the
// message (the original is gone then), else to the message itself, and then sends the tracking
// sticker if one is due. Problems are logged, never shown in the channel.
func (f *embedFixer) hook(ctx context.Context, in incoming, out outcome) {
	if excluded(in.settings, in.Message, store.FeatureEmbeds) || out.MaybeFixed {
		return
	}
	// The hooks before this one may have used up the pipeline's deadline.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), replyTimeout)
	defer cancel()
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
	if !out.Fixed && !f.reply(ctx, log, in, out, *settings) {
		return
	}
	if settings.TrackingSticker != 0 && embed.HasTracking(m.Content, store.EmbedRules(settings.EmbedFixes)) {
		f.sticker(ctx, log, in, out, *settings)
	}
}

// reply replies with the message's fixed links and hides its previews (spec section 8.3). It
// reports whether a fix went out.
func (f *embedFixer) reply(ctx context.Context, log *slog.Logger, in incoming, out outcome, settings store.Settings) bool {
	m := in.Message
	fixes := embed.Find(m.Content, store.EmbedRules(settings.EmbedFixes), embed.FakeQuery)
	if len(fixes.Links) == 0 {
		return false
	}

	ch, err := f.channels.channel(ctx, in.GuildID, m.ChannelID)
	if err != nil {
		log.Error("embed fixes: look up channel", slog.Any("err", err))
		return false
	}
	send := discord.PermissionSendMessages
	if ch.ThreadID != 0 {
		send = discord.PermissionSendMessagesInThreads
	}
	if missing := ch.missing(send, discord.PermissionEmbedLinks); len(missing) > 0 {
		log.Warn("embed fixes: missing permissions, no reply", slog.String("missing", strings.Join(missing, ", ")))
		return false
	}

	target, flags := m.ID, m.Flags
	if out.Replay != nil {
		target, flags = out.Replay.ID, out.Replay.Flags
	}
	ref := replyReference(in, out)

	uploaded := make([]videoResult, len(fixes.Links))
	// With replace, nothing is uploaded, also when it falls back to replying (spec section 8.8).
	if len(fixes.Uploads) > 0 && f.videos != nil && settings.EmbedsMode == store.EmbedsReply {
		uploaded = f.upload(log, in.GuildID, m.ChannelID, ch, ref, fixes)
		// The deadline may have passed while the videos went out.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), replyTimeout)
		defer cancel()
	}
	var links []string
	videos, length, lowMemory := 0, 0, false
	for i, l := range fixes.Links {
		if uploaded[i] == videoPosted {
			videos++
			continue
		}
		n := utf8.RuneCountInString(l) + 1 // and its line feed
		if length+n > maxReplyLen+1 {
			log.Info("embed fixes: a link doesn't fit in the reply, left out", slog.Int("length", n-1))
			fixes.HidePreviews = false // this link still needs its own
			continue
		}
		length += n
		links = append(links, l)
		lowMemory = lowMemory || uploaded[i] == videoLowMemory
	}
	if len(links) == 0 && videos == 0 {
		return false
	}
	// The note goes before the links when it fits: they come first (spec section 8.3, step 3).
	if n := utf8.RuneCountInString(lowMemoryNote) + 1; lowMemory && length+n <= maxReplyLen+1 {
		links = append([]string{lowMemoryNote}, links...)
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
			return videos > 0
		}
	}
	log.Info("embed fixes: replied", slog.Int("links", len(links)), slog.Int("videos", videos),
		slog.Bool("hide_previews", fixes.HidePreviews))

	if !fixes.HidePreviews {
		return true
	}
	if missing := ch.missing(discord.PermissionManageMessages); len(missing) > 0 {
		log.Warn("embed fixes: can't hide previews", slog.String("missing", strings.Join(missing, ", ")))
		return true
	}
	// Only SUPPRESS_EMBEDS may change on someone else's message, so keep its other flags as they are.
	flags = flags.Add(discord.MessageFlagSuppressEmbeds)
	if _, err := f.api.UpdateMessage(m.ChannelID, target, discord.MessageUpdate{Flags: &flags}, rest.WithCtx(ctx)); err != nil {
		log.Error("embed fixes: hiding previews failed, reply kept",
			slog.String("missing", permissionHint(err, "Manage Messages")),
			slog.Any("err", safeErr(err)))
	}
	return true
}

// replyReference makes a message a reply to the replay if there is one, else to the original.
func replyReference(in incoming, out outcome) *discord.MessageReference {
	target := in.Message.ID
	if out.Replay != nil {
		target = out.Replay.ID
	}
	return &discord.MessageReference{MessageID: &target, ChannelID: &in.Message.ChannelID, GuildID: &in.GuildID}
}

// sticker replies with the tracking sticker, unless its cooldown or its chance says no (spec section
// 8.6).
func (f *embedFixer) sticker(ctx context.Context, log *slog.Logger, in incoming, out outcome, settings store.Settings) {
	undo, due := f.stickerDue(in, settings)
	if !due {
		return
	}
	// The deadline may have passed while videos went out.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), replyTimeout)
	defer cancel()
	if _, err := f.api.CreateMessage(in.Message.ChannelID, discord.MessageCreate{
		StickerIDs:       []snowflake.ID{settings.TrackingSticker},
		MessageReference: replyReference(in, out),
		AllowedMentions:  noMentions(),
	}, rest.WithCtx(ctx)); err != nil {
		undo()
		log.Error("embed fixes: tracking sticker failed",
			slog.String("sticker_id", settings.TrackingSticker.String()),
			slog.String("missing", permissionHint(err, "Send Messages")),
			slog.Any("err", safeErr(err)))
	}
}

// stickerDue reports whether the message's author gets the tracking sticker: past their cooldown,
// which draws nothing, and then by chance. Their cooldown starts right away, so two messages at once
// don't both get it; undo takes that back when the sticker doesn't go out.
func (f *embedFixer) stickerDue(in incoming, settings store.Settings) (undo func(), due bool) {
	f.stickerMu.Lock()
	defer f.stickerMu.Unlock()
	key, at := stickerKey{in.GuildID, in.Message.Author.ID}, in.Message.ID.Time()
	last, had := f.lastSticker[key]
	cooldown := time.Duration(settings.TrackingStickerCooldown) * time.Second
	if cooldown > 0 && had && at.Sub(last) < cooldown {
		return nil, false
	}
	if f.rng.IntN(100) >= settings.TrackingStickerChance {
		return nil, false
	}
	if f.lastSticker == nil {
		f.lastSticker = map[stickerKey]time.Time{}
	}
	// No cooldown is longer than this, so older times don't matter anymore.
	maps.DeleteFunc(f.lastSticker, func(_ stickerKey, t time.Time) bool { return at.Sub(t) > store.MaxTallyCooldown })
	f.lastSticker[key] = at
	return func() {
		f.stickerMu.Lock()
		defer f.stickerMu.Unlock()
		if !f.lastSticker[key].Equal(at) {
			return // a later message got it meanwhile
		}
		if had {
			f.lastSticker[key] = last
		} else {
			delete(f.lastSticker, key)
		}
	}, true
}

// lowMemoryNote goes before the links whose video was stopped because the bot was running low on
// memory (spec section 8.8, step 4, allows it).
const lowMemoryNote = "Stopped processing the video because the bot was running low on memory. Here's the link instead."

// videoResult is what became of a link's video.
type videoResult int

const (
	// videoLinked: the link goes out instead, as it does for a link that doesn't upload.
	videoLinked videoResult = iota
	// videoPosted: the video went out.
	videoPosted
	// videoLowMemory: the bot stopped the video's tools, or one failed, for want of memory; the link
	// goes out with lowMemoryNote.
	videoLowMemory
)

// upload posts the video of each link whose rule uploads, each as its own reply (spec section
// 8.8), and reports what became of each of fixes.Links' videos. A link whose video can't be
// fetched, doesn't fit or fails to post is left for the fixed-link reply. The video is held in
// memory, not kept anywhere, and dropped once it's posted.
func (f *embedFixer) upload(log *slog.Logger, guildID, channelID snowflake.ID, ch channelInfo, ref *discord.MessageReference, fixes embed.Fixes) []videoResult {
	uploaded := make([]videoResult, len(fixes.Links))
	// A link that can't have a video to upload doesn't wait for the slot to find that out.
	uploads := slices.DeleteFunc(slices.Clone(fixes.Uploads), func(u embed.Upload) bool { return !media.Covers(u.Source) })
	if len(uploads) == 0 {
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

	for _, u := range uploads {
		uploaded[u.Index] = f.inTurn(ctx, guildID, func() videoResult {
			return f.uploadOne(ctx, base, log.With(slog.String("source", u.Source)), channelID, ref, u.Source, limit)
		})
	}
	return uploaded
}

// inTurn runs upload once no other video of the server is being fetched or posted. When ctx ends
// first, upload runs all the same: it sees that there's no time left, and says so.
func (f *embedFixer) inTurn(ctx context.Context, guildID snowflake.ID, upload func() videoResult) videoResult {
	v, _ := f.guildSlots.LoadOrStore(guildID, make(chan struct{}, 1))
	turn := v.(chan struct{})
	select {
	case turn <- struct{}{}:
		defer func() { <-turn }()
	case <-ctx.Done():
	}
	return upload()
}

// toolGate shares the host's memory between uploads: several may fetch at once, but a re-encode runs
// alone, with no other upload's tools beside it. Whoever comes first goes first, so neither a run of
// fetches nor one server's re-encodes keep another upload waiting forever.
type toolGate struct {
	next   chan struct{} // held by the one who is next, while waiting for places
	places chan struct{} // one for each fetch; a re-encode takes them all
}

func newToolGate(fetches int) *toolGate {
	return &toolGate{next: make(chan struct{}, 1), places: make(chan struct{}, fetches)}
}

func (g *toolGate) fetch(ctx context.Context) (done func(), err error) { return g.enter(ctx, 1) }
func (g *toolGate) encode(ctx context.Context) (done func(), err error) {
	return g.enter(ctx, cap(g.places))
}

// enter waits for n places and returns the func that gives them back.
func (g *toolGate) enter(ctx context.Context, n int) (done func(), err error) {
	select {
	case g.next <- struct{}{}:
		defer func() { <-g.next }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	taken := 0
	done = func() {
		for range taken {
			<-g.places
		}
	}
	for range n {
		select {
		case g.places <- struct{}{}:
			taken++
		case <-ctx.Done():
			done()
			return nil, ctx.Err()
		}
	}
	return done, nil
}

// fetch fetches a video once the bot's tools are free for it.
func (f *embedFixer) fetch(ctx context.Context, source string, limit int64) (*media.Video, error) {
	if f.tools != nil {
		done, err := f.tools.fetch(ctx)
		if err != nil {
			return nil, fmt.Errorf("waiting for a re-encode: %w", err)
		}
		defer done()
	}
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	return f.videos.Fetch(ctx, source, limit)
}

// encode runs a re-encode once no other upload's tools run. It gets budget from then on;
// took is how long it ran.
func (f *embedFixer) encode(base context.Context, enc media.Reencoder, budget time.Duration) (v *media.Video, took time.Duration, err error) {
	if f.tools != nil {
		wait, cancel := context.WithTimeout(base, encodeWait)
		done, err := f.tools.encode(wait)
		cancel()
		if err != nil {
			return nil, 0, fmt.Errorf("waiting for other videos: %w", err)
		}
		defer done()
	}
	ctx, cancel := context.WithTimeout(base, budget)
	defer cancel()
	began := time.Now()
	v, err = enc.Run(ctx)
	return v, time.Since(began), err
}

// uploadOne fetches and posts one video while holding the upload slot, and reports whether it went
// out. ctx is the message's time for its videos. When the fetch offers to re-encode the video, that
// runs past ctx, on a budget of its own under base, which only ends when the bot shuts down; the
// slot is held throughout, so no more than maxUploads videos are in memory.
func (f *embedFixer) uploadOne(ctx, base context.Context, log *slog.Logger, channelID snowflake.ID, ref *discord.MessageReference, source string, limit int64) videoResult {
	if ctx.Err() != nil {
		// An earlier link's video took what time the message had, or the bot is shutting down.
		log.Info("embed fixes: no time left for the video, posting the link", slog.Any("err", ctx.Err()))
		return videoLinked
	}
	if f.slot != nil {
		select {
		case f.slot <- struct{}{}:
			defer func() { <-f.slot }()
		case <-ctx.Done():
			log.Info("embed fixes: no time left for the video, posting the link", slog.Any("err", ctx.Err()))
			return videoLinked
		}
	}
	free := f.freeMemory
	if free == nil {
		free = debug.FreeOSMemory
	}
	defer free() // give the video's memory back now, not at some later GC

	start := time.Now()
	v, err := f.fetch(ctx, source, limit)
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
		var took time.Duration
		v, took, err = f.encode(base, enc, budget)
		encoded = []any{slog.Float64("video_secs", enc.Seconds()), slog.Duration("encode", took.Round(time.Millisecond))}
		if err != nil {
			if low := lowOnMemory(log.With(encoded...), err); low {
				return videoLowMemory
			}
			log.With(encoded...).Warn("embed fixes: re-encode failed, posting the link", slog.Any("err", safeErr(err)))
			return videoLinked
		}
		var cancelPost context.CancelFunc
		postCtx, cancelPost = context.WithTimeout(base, postTimeout)
		defer cancelPost()
	}
	if err != nil {
		if lowOnMemory(log, err) {
			return videoLowMemory
		}
		log.Info("embed fixes: no video to upload, posting the link", slog.Any("err", safeErr(err)))
		return videoLinked
	}
	if postCtx.Err() != nil {
		log.Info("embed fixes: no time left to post the video, posting the link", slog.Any("err", postCtx.Err()))
		return videoLinked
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
		return videoLinked
	}
	log.With(encoded...).Info("embed fixes: uploaded the video", slog.Int("bytes", len(v.Data)), slog.String("how", v.How), slog.String("format", v.Format),
		slog.Duration("fetch", fetched.Round(time.Millisecond)), slog.Duration("total", time.Since(start).Round(time.Millisecond)))
	return videoPosted
}

// lowOnMemory reports whether err says the video's tools were stopped, or failed, for want of memory,
// and logs it as a warning with the memory used and the limit, so an operator can tell when the limit
// needs raising.
func lowOnMemory(log *slog.Logger, err error) bool {
	var low *media.MemoryError
	if !errors.As(err, &low) {
		return false
	}
	if low.Limit > 0 {
		log.Warn("embed fixes: stopped the video's tools, the service is low on memory; posting the link",
			slog.String("tool", low.Tool), slog.Int64("used_bytes", low.Used), slog.Int64("limit_bytes", low.Limit))
	} else {
		log.Warn("embed fixes: a video tool ran out of memory, posting the link",
			slog.String("tool", low.Tool), slog.Int64("tool_limit_bytes", low.ToolLimit), slog.Any("err", safeErr(err)))
	}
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
