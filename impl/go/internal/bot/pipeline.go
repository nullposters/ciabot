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

// cleanupTimeout bounds deleting the original (or taking the replay back) once the replay is out.
const cleanupTimeout = 10 * time.Second

// discordAPI is the part of Discord's REST API the pipeline uses. *rest.Rest implements it;
// tests use a fake.
type discordAPI interface {
	GetWebhooks(channelID snowflake.ID, opts ...rest.RequestOpt) ([]discord.Webhook, error)
	CreateWebhook(channelID snowflake.ID, create discord.WebhookCreate, opts ...rest.RequestOpt) (*discord.IncomingWebhook, error)
	CreateWebhookMessage(webhookID snowflake.ID, token string, create discord.WebhookMessageCreate, params rest.CreateWebhookMessageParams, opts ...rest.RequestOpt) (*discord.Message, error)
	DeleteWebhookMessage(webhookID snowflake.ID, token string, messageID snowflake.ID, threadID snowflake.ID, opts ...rest.RequestOpt) error
	DeleteMessage(channelID snowflake.ID, messageID snowflake.ID, opts ...rest.RequestOpt) error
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

// handle runs one message through the pipeline. It never returns an error: problems are logged
// and never reach the channel.
func (p *pipeline) handle(ctx context.Context, in incoming) {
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
	if settings.ChannelsCover == "everything" {
		ch, err := p.channels.channel(ctx, in.GuildID, in.Message.ChannelID)
		if err != nil || !channelAllowed(settings, ch) {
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
			replay, retry := p.replace(ctx, log, in, ch, fixed)
			if replay != nil {
				log.Info("cover-up: message replaced with its links fixed",
					slog.Int("found", res.Found), slog.Int("redacted", res.Redacted),
					slog.String("replay_id", replay.ID.String()))
				return outcome{Replay: replay, ThreadID: ch.ThreadID, Redacted: res.Changed, Fixed: true}
			}
			if !retry {
				return outcome{}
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

// replace replays text in place of the message and deletes the original (spec section 4.5). The
// replay goes out first: the original is only deleted once its replacement exists, and if the delete
// fails the replay is taken back. It returns nil when the message was left alone; retry says whether
// another text could still work, because this one was too long or couldn't be posted.
func (p *pipeline) replace(ctx context.Context, log *slog.Logger, in incoming, ch channelInfo, text string) (replay *discord.Message, retry bool) {
	m := in.Message
	content, ok := buildReplay(text, replyTo(in.GuildID, m))
	if !ok {
		log.Info("cover-up: message too long to replay, left alone")
		return nil, true
	}

	if missing := ch.missing(discord.PermissionManageMessages, discord.PermissionManageWebhooks); len(missing) > 0 {
		log.Warn("cover-up: missing permissions, message left alone",
			slog.String("missing", strings.Join(missing, ", ")),
			slog.String("webhook_channel_id", ch.WebhookChannelID.String()))
		return nil, false
	}

	name, avatar := replayIdentity(in.GuildID, m)
	replay, hook, err := p.replay(ctx, ch, discord.WebhookMessageCreate{
		Content:         content,
		Username:        name,
		AvatarURL:       avatar,
		AllowedMentions: noMentions(),
	})
	if err != nil {
		log.Error("cover-up: replay failed, message left alone",
			slog.String("webhook_channel_id", ch.WebhookChannelID.String()),
			slog.String("missing", permissionHint(err, "Manage Webhooks")),
			slog.Any("err", safeErr(err)))
		return nil, true
	}

	// The replay is out: finish the job (delete, or take the replay back) even if ctx ran out
	// meanwhile, so the channel is never left with both messages.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	if err := p.api.DeleteMessage(m.ChannelID, m.ID, rest.WithCtx(ctx)); err != nil {
		log.Error("cover-up: delete original failed, taking the replay back",
			slog.String("missing", permissionHint(err, "Manage Messages")),
			slog.Any("err", safeErr(err)))
		if err := p.api.DeleteWebhookMessage(hook.ID, hook.Token, replay.ID, ch.ThreadID, rest.WithCtx(ctx)); err != nil {
			log.Error("cover-up: take back replay", slog.String("replay_id", replay.ID.String()), slog.Any("err", safeErr(err)))
		}
		return nil, false
	}
	return replay, false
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
	p.acts = acts
	p.model = model
	tallies := &tallyCounter{tallies: st, api: client.Rest, now: time.Now, log: p.log, model: model}
	fixer := &embedFixer{
		settings: st, channels: p.channels, api: client.Rest, rng: p.rng, log: p.log,
		videos: videos, slot: make(chan struct{}, 1), stopping: ctx,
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
