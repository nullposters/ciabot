package bot

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"

	"github.com/nullposters/ciabot/impl/go/internal/store"
)

// webhookName is the name of the per-channel replay webhook.
const webhookName = "CIABot"

// maxReplayLen is Discord's message length limit, in characters, for the replayed text including
// the reply quote line.
const maxReplayLen = 2000

// maxWebhookUsername is Discord's limit on a webhook message's username, in characters.
const maxWebhookUsername = 80

// refusedNames are the words Discord refuses in a webhook message's username, in any case. (?i)
// folds case as Unicode does, except for the dotted and dotless i.
var refusedNames = regexp.MustCompile(`(?i)d[iİı]scord|clyde`)

// fallbackUsername is who a replay is from when nothing is left of the author's name.
const fallbackUsername = "Citizen"

// errReplayLost marks a replay that may or may not be in the channel: it was sent, or may have
// been, and Discord's answer never came. Posting it again could put it there twice.
var errReplayLost = errors.New("no answer from Discord, the replay may be out")

// replyRef points at the message a reply answered.
type replyRef struct {
	GuildID, ChannelID, MessageID snowflake.ID
	// AuthorID is the replied-to message's author, or zero when unknown or a webhook (a webhook
	// ID is not a user and would show as an unknown mention).
	AuthorID snowflake.ID
}

// replyTo returns the reply reference of a message, or nil when it isn't a reply.
func replyTo(guildID snowflake.ID, m discord.Message) *replyRef {
	ref := m.MessageReference
	if m.Type != discord.MessageTypeReply || ref == nil || ref.MessageID == nil {
		return nil
	}
	r := &replyRef{GuildID: guildID, ChannelID: m.ChannelID, MessageID: *ref.MessageID}
	if ref.GuildID != nil {
		r.GuildID = *ref.GuildID
	}
	if ref.ChannelID != nil {
		r.ChannelID = *ref.ChannelID
	}
	if rm := m.ReferencedMessage; rm != nil && rm.WebhookID == nil {
		r.AuthorID = rm.Author.ID
	}
	return r
}

// buildReplay returns the text of a replay: the censored text, under a quote line linking the
// replied-to message when the original was a reply (spec section 4.5). ok is false when the
// result is longer than Discord allows.
func buildReplay(censored string, reply *replyRef) (text string, ok bool) {
	text = censored
	if reply != nil {
		link := discord.MessageURL(reply.GuildID, reply.ChannelID, reply.MessageID)
		quote := "> ↪ Replying to " + link
		if reply.AuthorID != 0 {
			quote = "> ↪ Replying to <@" + reply.AuthorID.String() + ">: " + link
		}
		text = quote + "\n" + censored
	}
	return text, utf8.RuneCountInString(text) <= maxReplayLen
}

// replayIdentity is the name and avatar a replay is posted under: the author's server nickname
// (else their display name, else username) and server avatar (else their own avatar, else
// Discord's default one).
func replayIdentity(guildID snowflake.ID, m discord.Message) (name, avatarURL string) {
	if m.Member != nil {
		member := *m.Member
		// The gateway's message member has no user or guild; both are needed for the name and
		// the server avatar URL.
		member.User = m.Author
		member.GuildID = guildID
		name, avatarURL = member.EffectiveName(), member.EffectiveAvatarURL()
	} else {
		name, avatarURL = m.Author.EffectiveName(), m.Author.EffectiveAvatarURL()
	}
	return webhookUsername(name), avatarURL
}

// webhookUsername makes a name one that Discord takes for a webhook message (spec section 4.5): the
// words it refuses are removed, over and over since removing one can form another, and the rest is
// cut to its limit.
func webhookUsername(name string) string {
	for refusedNames.MatchString(name) {
		name = refusedNames.ReplaceAllString(name, "")
	}
	name = strings.TrimSpace(truncateRunes(strings.TrimSpace(name), maxWebhookUsername))
	if !strings.ContainsFunc(name, visible) {
		return fallbackUsername
	}
	return name
}

func truncateRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}

// visible reports whether r shows on its own: not a space, a control or format character, a mark that
// needs another character, or one of the fillers that look like nothing.
func visible(r rune) bool {
	return unicode.IsGraphic(r) && !unicode.IsSpace(r) && !unicode.IsMark(r) &&
		!unicode.Is(unicode.Other_Default_Ignorable_Code_Point, r) && r != '\u2800' // blank braille
}

// replay posts msg through the channel's webhook, into the thread when the message was in one. A
// webhook that Discord no longer knows, or that was moved to another channel, is forgotten,
// replaced and tried once more. The error is errReplayLost when the replay may be out anyway.
func (p *pipeline) replay(ctx context.Context, log *slog.Logger, ch channelInfo, msg discord.WebhookMessageCreate) (*discord.Message, store.Webhook, error) {
	params := rest.CreateWebhookMessageParams{Wait: true, ThreadID: ch.ThreadID}
	var stale, tried snowflake.ID
	var failed error
	for {
		hook, err := p.webhook(ctx, ch.WebhookChannelID, stale)
		if err != nil {
			return nil, store.Webhook{}, err
		}
		if hook.ID == tried {
			return nil, store.Webhook{}, failed // it's the right webhook, so trying again won't help
		}
		sent, err := p.api.CreateWebhookMessage(hook.ID, hook.Token, msg, params, rest.WithCtx(ctx))
		switch {
		case err == nil && sent == nil:
			return nil, store.Webhook{}, fmt.Errorf("execute webhook: no message returned: %w", errReplayLost)
		case err == nil && !wrongChannel(ch, sent):
			return sent, hook, nil
		case err == nil:
			log.Warn("webhook was moved to another channel, taking the replay back and replacing the webhook",
				slog.String("webhook_id", hook.ID.String()), slog.String("moved_to", sent.ChannelID.String()))
			err = errors.New("the webhook is in another channel")
			if !p.takeBack(ctx, log, hook, sent.ID, 0) {
				p.forgetWebhook(ctx, log, ch.WebhookChannelID)
				return nil, store.Webhook{}, fmt.Errorf("execute webhook: %w: %w", errReplayLost, err)
			}
			stale = hook.ID
		case rest.IsJSONErrorCode(err, rest.JSONErrorCodeUnknownWebhook, rest.JSONErrorCodeInvalidWebhookToken,
			// It was moved to a forum or media channel, which only takes posts in a thread.
			rest.JSONErrorCodeWebhooksPostedToForumChannelsMustHaveThreadNameOrID):
			log.Info("cached webhook is gone or was moved, replacing it", slog.String("webhook_id", hook.ID.String()))
			stale = hook.ID
		case ch.ThreadID != 0 && rest.IsJSONErrorCode(err, rest.JSONErrorCodeUnknownChannel):
			// Either the thread is gone, or the webhook was moved: then it doesn't know this channel's
			// threads. Looking for the channel's webhook again tells.
			p.forgetWebhook(ctx, log, ch.WebhookChannelID)
		case !refused(err):
			return nil, store.Webhook{}, fmt.Errorf("execute webhook: %w: %w", errReplayLost, err)
		default:
			return nil, store.Webhook{}, fmt.Errorf("execute webhook: %w", err)
		}
		failed = fmt.Errorf("execute webhook: %w", err)
		if tried != 0 {
			return nil, store.Webhook{}, failed
		}
		tried = hook.ID
	}
}

// forgetWebhook drops a channel's cached webhook, so the next replay looks for one again.
func (p *pipeline) forgetWebhook(ctx context.Context, log *slog.Logger, channelID snowflake.ID) {
	if err := p.webhooks.DeleteWebhook(context.WithoutCancel(ctx), channelID); err != nil {
		log.Error("forget webhook", slog.Any("err", err))
	}
}

// wrongChannel reports whether a replay came out in another channel than ch, because the webhook
// was moved there. A thread names its channel in the request, so Discord refuses that one instead.
func wrongChannel(ch channelInfo, sent *discord.Message) bool {
	return ch.ThreadID == 0 && sent.ChannelID != 0 && sent.ChannelID != ch.WebhookChannelID
}

// refused reports whether err says that Discord didn't do what was asked: its own answer, or that the
// request was never sent. With any other error (a timeout, a lost connection, a server error) it may
// have done it.
func refused(err error) bool {
	if errors.Is(err, errNotSent) {
		return true
	}
	var re *rest.Error
	if !errors.As(err, &re) {
		return false
	}
	if re.Response == nil {
		return re.Code != 0
	}
	return re.Response.StatusCode >= http.StatusBadRequest && re.Response.StatusCode < http.StatusInternalServerError
}

// takeBack deletes a replay, in a time of its own, and reports whether it's gone.
func (p *pipeline) takeBack(ctx context.Context, log *slog.Logger, hook store.Webhook, messageID, threadID snowflake.ID) bool {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	err := p.api.DeleteWebhookMessage(hook.ID, hook.Token, messageID, threadID, rest.WithCtx(ctx))
	if err == nil || rest.IsJSONErrorCode(err, rest.JSONErrorCodeUnknownMessage) {
		return true
	}
	log.Error("cover-up: take back replay", slog.String("replay_id", messageID.String()), slog.Any("err", safeErr(err)))
	return false
}

// webhook returns the channel's replay webhook: the cached one, else an existing webhook of
// ours in the channel, else a new one. stale is a webhook ID Discord reported gone; it is
// forgotten and never returned.
func (p *pipeline) webhook(ctx context.Context, channelID, stale snowflake.ID) (store.Webhook, error) {
	unlock := p.lockChannel(channelID)
	defer unlock()

	cached, err := p.webhooks.Webhook(ctx, channelID)
	switch {
	case err == nil && cached.ID != stale:
		// Another message may already have replaced a stale webhook while we waited.
		return cached, nil
	case err == nil:
		if err := p.webhooks.DeleteWebhook(ctx, channelID); err != nil {
			return store.Webhook{}, err
		}
	case !errors.Is(err, store.ErrNotFound):
		return store.Webhook{}, err
	}

	existing, err := p.api.GetWebhooks(channelID, rest.WithCtx(ctx))
	if err != nil {
		return store.Webhook{}, fmt.Errorf("list webhooks: %w", err)
	}
	for _, h := range existing {
		if w, ok := ownWebhook(h, p.appID); ok && w.ID != stale {
			w.ChannelID = channelID
			return w, p.webhooks.PutWebhook(ctx, w)
		}
	}

	created, err := p.api.CreateWebhook(channelID, discord.WebhookCreate{Name: webhookName}, rest.WithCtx(ctx))
	if err != nil {
		return store.Webhook{}, fmt.Errorf("create webhook: %w", err)
	}
	w := store.Webhook{ChannelID: channelID, ID: created.ID(), Token: created.Token}
	if err := p.webhooks.PutWebhook(ctx, w); err != nil {
		return store.Webhook{}, err
	}
	p.log.Info("created replay webhook", slog.String("channel_id", channelID.String()), slog.String("webhook_id", w.ID.String()))
	return w, nil
}

// ownWebhook reports whether a listed webhook is a replay webhook the bot can use: an incoming
// webhook named CIABot that the bot's own application appID made, and that comes with its token
// (without one the bot can't post through it). Whoever made someone else's has its token too, and
// could edit or delete the replays.
func ownWebhook(h discord.Webhook, appID snowflake.ID) (store.Webhook, bool) {
	var iw discord.IncomingWebhook
	switch v := h.(type) {
	case discord.IncomingWebhook:
		iw = v
	case *discord.IncomingWebhook:
		if v == nil {
			return store.Webhook{}, false
		}
		iw = *v
	default:
		return store.Webhook{}, false
	}
	if iw.Name() != webhookName || iw.Token == "" || appID == 0 || iw.ApplicationID != appID {
		return store.Webhook{}, false
	}
	return store.Webhook{ID: iw.ID(), Token: iw.Token}, true
}

// lockChannel serializes webhook setup for one channel and returns the unlock function.
func (p *pipeline) lockChannel(channelID snowflake.ID) func() {
	v, _ := p.channelLocks.LoadOrStore(channelID, &sync.Mutex{})
	mu := v.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}
