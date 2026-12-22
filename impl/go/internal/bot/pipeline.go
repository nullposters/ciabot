package bot

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/url"
	"strings"
	"sync"
	"time"

	disgobot "github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/cache"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"

	"github.com/nullposters/ciabot/impl/go/internal/config"
	"github.com/nullposters/ciabot/impl/go/internal/dossiertopics"
	"github.com/nullposters/ciabot/impl/go/internal/embed"
	"github.com/nullposters/ciabot/impl/go/internal/match"
	"github.com/nullposters/ciabot/impl/go/internal/redact"
	"github.com/nullposters/ciabot/impl/go/internal/store"
)

// coverUpTimeout bounds one message's trip through the pipeline. Shutdown doesn't cancel it (it
// waits instead), so a replay that went out is never left without its delete.
const coverUpTimeout = 30 * time.Second

// cleanupTimeout bounds each step once the replay is out: a try at deleting the original, checking
// whether it's still there, and taking the replay back.
const cleanupTimeout = 10 * time.Second

const (
	// retryWait is the time Discord gets to finish a delete it didn't answer, before the bot tries
	// again or looks whether the message is gone.
	retryWait = 2 * time.Second
	// settleTime is how long after taking a replay back the bot looks again whether an unanswered
	// delete of the original still went through.
	settleTime = 10 * time.Second
)

// discordAPI is the part of Discord's REST API the pipeline uses. *rest.Rest implements it;
// tests use a fake.
type discordAPI interface {
	GetWebhooks(channelID snowflake.ID, opts ...rest.RequestOpt) ([]discord.Webhook, error)
	CreateWebhook(channelID snowflake.ID, create discord.WebhookCreate, opts ...rest.RequestOpt) (*discord.IncomingWebhook, error)
	CreateWebhookMessage(webhookID snowflake.ID, token string, create discord.WebhookMessageCreate, params rest.CreateWebhookMessageParams, opts ...rest.RequestOpt) (*discord.Message, error)
	DeleteWebhookMessage(webhookID snowflake.ID, token string, messageID snowflake.ID, threadID snowflake.ID, opts ...rest.RequestOpt) error
	DeleteMessage(channelID snowflake.ID, messageID snowflake.ID, opts ...rest.RequestOpt) error
	GetMessage(channelID snowflake.ID, messageID snowflake.ID, opts ...rest.RequestOpt) (*discord.Message, error)
}

// webhookCache is the store's per-channel webhook cache.
type webhookCache interface {
	Webhook(ctx context.Context, channelID snowflake.ID) (store.Webhook, error)
	PutWebhook(ctx context.Context, w store.Webhook) error
	DeleteWebhook(ctx context.Context, channelID snowflake.ID) error
}

// settingsSource loads a server's settings.
type settingsSource interface {
	Settings(ctx context.Context, guildID snowflake.ID) (store.Settings, error)
}

// incoming is one new server message, as the pipeline sees it.
type incoming struct {
	GuildID  snowflake.ID
	Message  discord.Message
	settings *store.Settings
	spelled  *bool
}

// outcome is what the cover-up did with a message. Hooks get it so they can act on whichever
// message is still visible.
type outcome struct {
	// Replay is the copy posted through the webhook, censored, with its links fixed, or both. Nil
	// when the message was left alone (nothing to change, skipped, or the replay failed); the
	// original is then still there.
	Replay *discord.Message
	// Redacted and Fixed say what the replay changed: words redacted, links fixed (spec section
	// 8.5).
	Redacted, Fixed bool
	// MaybeFixed: a replay with fixed links may be in the channel next to the original, but that's
	// not certain. The links aren't posted again.
	MaybeFixed bool
	// ThreadID is the thread the replay is in, or zero when it isn't in a thread.
	ThreadID snowflake.ID
}

// messageHook runs after the cover-up on messages admitted by sync ownership, the bypass prefix
// and any channel list covering everything. Hooks use their own feature settings.
//
// Tallies plug in here (tallyCounter.hook): they count from in.Message (author and original
// content), and react on out.Replay when it is set (the original is gone then), else on the
// original.
//
// Embed fixes plug in here too (embedFixer.hook), after the tallies: they read links from
// in.Message and reply to out.Replay when it is set, else to the original.
type messageHook func(ctx context.Context, in incoming, out outcome)

// pipeline handles new server messages: the cover-up first, then the hooks.
type pipeline struct {
	settings settingsSource
	webhooks webhookCache
	api      discordAPI
	appID    snowflake.ID // the bot's own application, which made its webhooks
	channels channelSource
	rng      redact.Rand
	model    *topicModel
	now      func() time.Time
	log      *slog.Logger
	hooks    []messageHook
	// acts, when set, reports whether this bot is the one to act on a message. In a server synced
	// with other bots, one of them acts on each message and the rest leave it alone entirely
	// (spec section 13.6).
	acts func(in incoming) bool

	// channelLocks serializes webhook setup per channel, so two messages at once don't create
	// two webhooks.
	channelLocks sync.Map // snowflake.ID -> *sync.Mutex
}

// globalRand draws from math/rand/v2's goroutine-safe global source.
type globalRand struct{}

func (globalRand) IntN(n int) int { return rand.IntN(n) }

func newPipeline(st *store.Store, api discordAPI, channels channelSource, log *slog.Logger) *pipeline {
	return &pipeline{
		settings: st,
		webhooks: st,
		api:      api,
		channels: channels,
		rng:      globalRand{},
		now:      time.Now,
		log:      log,
	}
}

// handle runs one message through the pipeline. It never returns an error: problems, panics
// included, are logged and never reach the channel.
func (p *pipeline) handle(ctx context.Context, in incoming) {
	defer func() {
		if r := recover(); r != nil {
			p.log.Error("message pipeline panicked", slog.String("message_id", in.Message.ID.String()), slog.Any("panic", r))
		}
	}()
	if !considered(in.Message) {
		return
	}
	if p.acts != nil && !p.acts(in) {
		return
	}
	settings, err := p.settings.Settings(ctx, in.GuildID)
	if err != nil {
		p.log.Error("message: load settings", slog.String("guild_id", in.GuildID.String()), slog.Any("err", err))
		return
	}
	in.settings = &settings
	if bypassed(settings, in.Message) {
		return
	}
	if settings.ChannelsCover == "everything" && settings.ChannelMode != store.ChannelsAll {
		ch, err := p.channels.channel(ctx, in.GuildID, in.Message.ChannelID)
		if err != nil {
			p.log.Error("message: look up channel, message skipped",
				slog.String("guild_id", in.GuildID.String()),
				slog.String("channel_id", in.Message.ChannelID.String()),
				slog.String("message_id", in.Message.ID.String()),
				slog.Any("err", err))
			return
		}
		if !channelAllowed(settings, ch) {
			return
		}
	}
	in.spelled = new(bool)
	out := p.coverUp(ctx, in)
	for _, h := range p.hooks {
		p.runHook(ctx, h, in, out)
	}
}

// runHook runs one hook; a panic in it is logged instead of taking the bot down.
func (p *pipeline) runHook(ctx context.Context, h messageHook, in incoming, out outcome) {
	defer func() {
		if r := recover(); r != nil {
			p.log.Error("message hook panicked", slog.String("message_id", in.Message.ID.String()), slog.Any("panic", r))
		}
	}()
	h(ctx, in, out)
}

// considered reports whether a message goes through the pipeline at all: sent by a person (not
// a bot, not a webhook, which includes our own replays), a regular message or reply, not a
// forward.
func considered(m discord.Message) bool {
	if m.Author.Bot || m.Author.System || m.WebhookID != nil {
		return false
	}
	if m.Type != discord.MessageTypeDefault && m.Type != discord.MessageTypeReply {
		return false
	}
	if len(m.MessageSnapshots) > 0 || (m.MessageReference != nil && m.MessageReference.Type == discord.MessageReferenceTypeForward) {
		return false
	}
	return true
}

// bypassed reports whether the message starts with the bypass prefix: the bot leaves it alone
// entirely (spec section 4.1, item 3).
func bypassed(s store.Settings, m discord.Message) bool {
	return s.BypassPrefix != "" && strings.HasPrefix(m.Content, s.BypassPrefix)
}

// skipReason says why the cover-up leaves a message alone, before looking for trigger words
// (spec section 4.1). Empty means go on.
func skipReason(s store.Settings, m discord.Message, ch channelInfo, now time.Time) string {
	switch {
	case bypassed(s, m):
		return "bypass prefix"
	case !s.Enabled:
		return "disabled"
	case s.Paused(now):
		return "paused"
	case !channelAllowed(s, ch):
		return "channel list"
	}
	return irreplaceable(m, ch)
}

// irreplaceable says why a message can't be replaced by a replay at all, whether to redact it or to
// fix its links (spec sections 4.1, items 4 and 7, and 8.5). Empty means it can.
func irreplaceable(m discord.Message, ch channelInfo) string {
	switch {
	case len(m.Attachments) > 0 || len(m.StickerItems) > 0 || m.Poll != nil:
		return "attachments, stickers or poll"
	case ch.ThreadID != 0 && ch.ForumPost && m.ID == ch.ThreadID:
		return "forum post opener"
	}
	return ""
}

// channelAllowed applies the channel allow or deny list. A thread counts as its own channel or
// as its parent: listing a channel covers the threads in it.
func channelAllowed(s store.Settings, ch channelInfo) bool {
	listed := func(id snowflake.ID) bool {
		for _, c := range s.Channels {
			if c == id {
				return true
			}
		}
		return false
	}
	in := listed(ch.ID) || (ch.ThreadID != 0 && listed(ch.WebhookChannelID))
	switch s.ChannelMode {
	case store.ChannelsAllow:
		return in
	case store.ChannelsDeny:
		return !in
	}
	return true
}

// coverUp redacts a message and, with embeds_mode replace, fixes its links. When either changed the
// text, one replay with both replaces the message. If that replay can't go out, a redacted message is
// replayed with the censored text alone, and the embed fixer replies with the links.
func (p *pipeline) coverUp(ctx context.Context, in incoming) outcome {
	m := in.Message
	log := p.log.With(
		slog.String("guild_id", in.GuildID.String()),
		slog.String("channel_id", m.ChannelID.String()),
		slog.String("message_id", m.ID.String()),
	)

	settings := in.settings
	if settings == nil {
		loaded, err := p.settings.Settings(ctx, in.GuildID)
		if err != nil {
			log.Error("cover-up: load settings", slog.Any("err", err))
			return outcome{}
		}
		settings = &loaded
	}
	redacts := !excluded(settings, m, store.FeatureRedaction) && (len(settings.Words) > 0 || settings.RandomChance > 0)
	rules := store.EmbedRules(settings.EmbedFixes)
	fixed, fixes := "", false
	if settings.EmbedsEnabled && settings.EmbedsMode == store.EmbedsReplace && !excluded(settings, m, store.FeatureEmbeds) {
		fixed, fixes = embed.FixText(m.Content, rules, embed.FakeQuery)
	}
	if !redacts && !fixes {
		return outcome{}
	}

	ch, err := p.channels.channel(ctx, in.GuildID, m.ChannelID)
	if err != nil {
		log.Error("cover-up: look up channel", slog.Any("err", err))
		return outcome{}
	}
	res := redact.Result{}
	if redacts {
		if reason := skipReason(*settings, m, ch, p.now()); reason != "" {
			log.Debug("cover-up: skipped", slog.String("reason", reason))
		} else {
			res = p.censor(ctx, m.Content, *settings)
		}
	}
	if fixes && irreplaceable(m, ch) == "" {
		if res.Changed {
			fixed, fixes = embed.FixText(res.Text, rules, embed.FakeQuery)
		}
		if fixes {
			replay, left := p.replace(ctx, log, in, ch, fixed)
			if replay != nil {
				log.Info("cover-up: message replaced with its links fixed",
					slog.Int("found", res.Found), slog.Int("redacted", res.Redacted),
					slog.String("replay_id", replay.ID.String()))
				return outcome{Replay: replay, ThreadID: ch.ThreadID, Redacted: res.Changed, Fixed: true}
			}
			if left != notPosted {
				return outcome{MaybeFixed: left == maybePosted}
			}
		}
	}
	if !res.Changed {
		return outcome{}
	}
	replay, _ := p.replace(ctx, log, in, ch, res.Text)
	if replay == nil {
		return outcome{}
	}
	log.Info("cover-up: message redacted",
		slog.Int("found", res.Found), slog.Int("redacted", res.Redacted),
		slog.String("replay_id", replay.ID.String()))
	return outcome{Replay: replay, ThreadID: ch.ThreadID, Redacted: true}
}

// censor redacts a message's text with the server's settings.
func (p *pipeline) censor(ctx context.Context, content string, settings store.Settings) redact.Result {
	var rank func() [][]match.Match
	if settings.RandomMode == "keywords" && p.model != nil {
		rank = func() [][]match.Match { return p.model.rank(ctx, content) }
	}
	return redact.WithRandom(content, match.New(terms(settings.Words)), redact.Chances{
		Base: settings.BaseChance, Escalation: settings.Escalation, Max: settings.MaxChance,
	}, settings.RandomChance, settings.RandomWordChance, settings.Styles, p.rng, rank)
}

// leftAlone says how replace left a message it didn't replace.
type leftAlone int

const (
	// asItWas: nothing was posted, or it was taken back, and another text wouldn't fare better.
	asItWas leftAlone = iota
	// notPosted: this text was too long or couldn't be posted. Another one could still work.
	notPosted
	// maybePosted: the replay may be in the channel, and so may the original. Nothing more is
	// posted, or the text could be there twice.
	maybePosted
)

// replace replays text in place of the message and deletes the original (spec section 4.5). The
// replay goes out first: the original is only deleted once its replacement exists, and if the delete
// fails the replay is taken back. It returns nil, and how, when the message was left alone.
func (p *pipeline) replace(ctx context.Context, log *slog.Logger, in incoming, ch channelInfo, text string) (*discord.Message, leftAlone) {
	m := in.Message
	content, ok := buildReplay(text, replyTo(in.GuildID, m))
	if !ok {
		log.Info("cover-up: message too long to replay, left alone")
		return nil, notPosted
	}

	if missing := ch.missing(discord.PermissionManageMessages, discord.PermissionManageWebhooks); len(missing) > 0 {
		log.Warn("cover-up: missing permissions, message left alone",
			slog.String("missing", strings.Join(missing, ", ")),
			slog.String("webhook_channel_id", ch.WebhookChannelID.String()))
		return nil, asItWas
	}

	name, avatar := replayIdentity(in.GuildID, m)
	msg := discord.WebhookMessageCreate{
		Content:         content,
		Username:        name,
		AvatarURL:       avatar,
		AllowedMentions: noMentions(),
	}
	replay, hook, err := p.replay(ctx, log, ch, msg)
	if err != nil {
		log.Error("cover-up: replay failed, message left alone",
			slog.String("webhook_channel_id", ch.WebhookChannelID.String()),
			slog.String("missing", permissionHint(err, "Manage Webhooks")),
			slog.Bool("may_be_out", errors.Is(err, errReplayLost)),
			slog.Any("err", safeErr(err)))
		if errors.Is(err, errReplayLost) {
			return nil, maybePosted
		}
		return nil, notPosted
	}

	// The replay is out: finish the job (delete, or take the replay back) even if ctx ran out
	// meanwhile, so the channel isn't left with both messages.
	del := p.deleteOriginal(ctx, m)
	err = del.err
	switch {
	case del.original == gone:
		return replay, asItWas
	case del.original == unknown:
		// Taking the replay back could lose the message for good.
		log.Error("cover-up: can't tell whether the original was deleted, replay kept",
			slog.String("replay_id", replay.ID.String()), slog.Any("err", safeErr(err)))
		return nil, maybePosted
	}
	log.Error("cover-up: delete original failed, taking the replay back",
		slog.String("missing", permissionHint(err, "Manage Messages")),
		slog.Any("err", safeErr(err)))
	back := p.takeBack(ctx, log, hook, replay.ID, ch.ThreadID)
	if del.pending {
		return p.settle(ctx, log, m, ch, msg, replay, back)
	}
	if !back {
		return nil, maybePosted
	}
	return nil, asItWas
}

// settle ends a replacement whose replay was taken back while a delete of the original had no
// answer: Discord may carry that delete out late, and then neither would be left. So it looks again
// after settleTime, and posts the replay again unless the original is still there. In doubt the
// channel ends up with both. back is whether the replay is known to be gone.
func (p *pipeline) settle(ctx context.Context, log *slog.Logger, m discord.Message, ch channelInfo, msg discord.WebhookMessageCreate, replay *discord.Message, back bool) (*discord.Message, leftAlone) {
	time.Sleep(settleTime)
	original, err := p.lookUp(ctx, m.ChannelID, m.ID)
	if original == there {
		if back {
			return nil, asItWas
		}
		return nil, maybePosted
	}
	if !back {
		// The take-back had no answer or was refused, so the replay may still be there.
		channel := ch.WebhookChannelID
		if ch.ThreadID != 0 {
			channel = ch.ThreadID
		}
		if state, _ := p.lookUp(ctx, channel, replay.ID); state == there {
			if original == gone {
				return replay, asItWas
			}
			return nil, maybePosted
		}
	}
	log.Warn("cover-up: the original may be gone after all, posting the replay again",
		slog.Bool("gone", original == gone), slog.Any("err", safeErr(err)))
	for try := range 2 {
		if try > 0 {
			time.Sleep(retryWait)
		}
		again, err := p.replayAgain(ctx, log, ch, msg)
		if err == nil {
			if original == gone {
				return again, asItWas
			}
			return nil, maybePosted
		}
		lost := errors.Is(err, errReplayLost)
		log.Error("cover-up: posting the replay again failed",
			slog.Bool("original_gone", original == gone), slog.Bool("may_be_out", lost), slog.Any("err", safeErr(err)))
		if lost && original != gone {
			break // either may be there, so a third copy isn't worth it
		}
	}
	return nil, maybePosted
}

// replayAgain is replay in a time of its own.
func (p *pipeline) replayAgain(ctx context.Context, log *slog.Logger, ch channelInfo, msg discord.WebhookMessageCreate) (*discord.Message, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	sent, _, err := p.replay(ctx, log, ch, msg)
	return sent, err
}

// presence is what's known about a message being in its channel.
type presence int

const (
	unknown presence = iota
	there
	gone
)

// deletion is how deleting the original went.
type deletion struct {
	original presence
	// pending: a delete had no answer, so Discord may still carry it out, even when the original was
	// there a moment ago.
	pending bool
	err     error // why the last delete failed
}

// deleteOriginal deletes a replaced message. A delete whose answer never came may still have worked,
// so it is tried once more and then looked up, with a little time in between for a slow one to land.
func (p *pipeline) deleteOriginal(ctx context.Context, m discord.Message) deletion {
	var d deletion
	for try := range 2 {
		d.err = timed(ctx, func(opt rest.RequestOpt) error { return p.api.DeleteMessage(m.ChannelID, m.ID, opt) })
		switch {
		case d.err == nil, try > 0 && rest.IsJSONErrorCode(d.err, rest.JSONErrorCodeUnknownMessage): // the first try worked after all
			d.original = gone
			return d
		case try == 0 && refused(d.err):
			d.original = there
			return d // once an answer is lost, a refusal doesn't say what the first try did
		}
		d.pending = true
		time.Sleep(retryWait)
	}
	d.original, _ = p.lookUp(ctx, m.ChannelID, m.ID)
	return d
}

// lookUp asks Discord whether a message is there. err is why it's unknown, or Discord's answer that
// it's gone.
func (p *pipeline) lookUp(ctx context.Context, channelID, messageID snowflake.ID) (presence, error) {
	err := timed(ctx, func(opt rest.RequestOpt) error {
		_, err := p.api.GetMessage(channelID, messageID, opt)
		return err
	})
	switch {
	case err == nil:
		return there, nil
	case rest.IsJSONErrorCode(err, rest.JSONErrorCodeUnknownMessage):
		return gone, err
	}
	return unknown, err
}

// timed makes a request that gets cleanupTimeout, whatever is left of ctx.
func timed(ctx context.Context, call func(rest.RequestOpt) error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	return call(rest.WithCtx(ctx))
}

// terms converts stored trigger words to matcher terms.
func terms(words []store.Word) []match.Term {
	out := make([]match.Term, len(words))
	for i, w := range words {
		out[i] = match.Term{Text: w.Text, Mode: match.Mode(w.Mode)}
	}
	return out
}

// noMentions disables every ping in a replay, whatever its text says. Parse must be an empty
// list, not null.
func noMentions() *discord.AllowedMentions {
	return &discord.AllowedMentions{Parse: []discord.AllowedMentionType{}}
}

// permissionHint names the permission a REST error points at, for the log.
func permissionHint(err error, perm string) string {
	if rest.IsJSONErrorCode(err, rest.JSONErrorCodeLackPermissionsToPerformAction, rest.JSONErrorCodeMissingAccess) {
		return perm
	}
	return ""
}

// safeErr makes an error safe to log. A transport error (*url.Error) quotes the request URL, and
// a webhook URL holds the webhook token, which must never be logged. Discord's own errors
// (*rest.Error) print only their code and message.
func safeErr(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return fmt.Errorf("%s request failed: %w", ue.Op, ue.Err)
	}
	return err
}

// startPipeline sends every new server message through a pipeline, each in its own goroutine
// so slow REST calls don't hold up the gateway. The returned stop function stops taking new
// messages and waits for the ones in flight; call it before closing the client. When ctx is done,
// video uploads in flight stop and fall back to links, so the wait stays short.
//
// acts, when not nil, picks the messages this bot acts on (pipeline.acts).
func startPipeline(ctx context.Context, client *disgobot.Client, st *store.Store, videos videoFetcher, log *slog.Logger, cfg config.Config, acts func(incoming) bool, model *topicModel) (stop func()) {
	p := newPipeline(st, client.Rest, newCacheChannels(client.Caches, client.Rest), redactSecrets(log))
	p.appID = client.ApplicationID
	p.acts = acts
	p.model = model
	tallies := &tallyCounter{tallies: st, api: client.Rest, now: time.Now, log: p.log, model: model}
	fixer := &embedFixer{
		settings: st, channels: p.channels, api: client.Rest, rng: p.rng, log: p.log,
		videos: videos, slot: make(chan struct{}, maxUploads), tools: newToolGate(maxUploads), stopping: ctx,
		limit: func(guildID snowflake.ID) int64 {
			if g, ok := client.Caches.Guild(guildID); ok {
				return uploadLimit(g.PremiumTier)
			}
			return defaultUploadLimit
		},
	}
	p.hooks = append(p.hooks, tallies.hook, personalReactions(client.Rest, p.rng, p.log))
	dossierCtx, cancelDossiers := context.WithCancel(ctx)
	dossiers := &dossierCollector{store: st, api: client.Rest, channels: p.channels, log: p.log}
	var dossierWG sync.WaitGroup
	dossierWG.Go(func() { dossiers.prune(dossierCtx) })
	if cfg.Dossiers == config.DossiersRoster {
		if cfg.DossierSocket != "" {
			dossiers.client = dossiertopics.NewClient(cfg.DossierSocket)
			dossiers.threshold = defaultDossierThreshold
			if cfg.DossierThreshold != nil {
				dossiers.threshold = *cfg.DossierThreshold
			}
			dossiers.queue = make(chan dossierScoreTask, dossierQueueSize)
			dossierWG.Go(func() { dossiers.score(dossierCtx) })
		}
		p.hooks = append(p.hooks, dossiers.hook)
	}
	if cfg.Dossiers == config.DossiersEnlist {
		recorder := &enlistRecorder{st: st, api: client.Rest, channels: p.channels, model: model, now: time.Now, log: p.log}
		p.hooks = append(p.hooks, recorder.hook)
	}
	p.hooks = append(p.hooks, fixer.hook)
	var (
		mu      sync.Mutex
		stopped bool
		wg      sync.WaitGroup
	)
	client.AddEventListeners(disgobot.NewListenerFunc(func(e *events.GuildMessageCreate) {
		mu.Lock()
		defer mu.Unlock()
		if stopped {
			return
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), coverUpTimeout)
			defer cancel()
			p.handle(ctx, incoming{GuildID: e.GuildID, Message: e.Message})
		}()
	}))
	return func() {
		mu.Lock()
		stopped = true
		mu.Unlock()
		wg.Wait()
		cancelDossiers()
		dossierWG.Wait()
	}
}

// isSelf is a member cache policy that keeps only the bot's own member, which permission
// checks need. Nothing else about members is cached.
func isSelf(client **disgobot.Client) cache.Policy[discord.Member] {
	return func(m discord.Member) bool {
		c := *client
		return c != nil && m.User.ID != 0 && m.User.ID == c.ID()
	}
}
