package bot

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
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
	return truncateRunes(name, maxWebhookUsername), avatarURL
}

func truncateRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}

// replay posts msg through the channel's webhook, into the thread when the message was in one.
// A cached webhook that Discord no longer knows is forgotten, replaced and tried once more.
func (p *pipeline) replay(ctx context.Context, ch channelInfo, msg discord.WebhookMessageCreate) (*discord.Message, store.Webhook, error) {
	hook, err := p.webhook(ctx, ch.WebhookChannelID, 0)
	if err != nil {
		return nil, store.Webhook{}, err
	}
	params := rest.CreateWebhookMessageParams{Wait: true, ThreadID: ch.ThreadID}
	sent, err := p.api.CreateWebhookMessage(hook.ID, hook.Token, msg, params, rest.WithCtx(ctx))
	if rest.IsJSONErrorCode(err, rest.JSONErrorCodeUnknownWebhook, rest.JSONErrorCodeInvalidWebhookToken) {
		p.log.Info("cached webhook is gone, replacing it",
			slog.String("channel_id", ch.WebhookChannelID.String()), slog.String("webhook_id", hook.ID.String()))
		if hook, err = p.webhook(ctx, ch.WebhookChannelID, hook.ID); err != nil {
			return nil, store.Webhook{}, err
		}
		sent, err = p.api.CreateWebhookMessage(hook.ID, hook.Token, msg, params, rest.WithCtx(ctx))
	}
	if err != nil {
		return nil, store.Webhook{}, fmt.Errorf("execute webhook: %w", err)
	}
	if sent == nil {
		return nil, store.Webhook{}, errors.New("execute webhook: no message returned")
	}
	return sent, hook, nil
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
		if w, ok := ownWebhook(h); ok && w.ID != stale {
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
// webhook named CIABot whose token Discord shows us (it only does for the bot's own webhooks).
func ownWebhook(h discord.Webhook) (store.Webhook, bool) {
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
	if iw.Name() != webhookName || iw.Token == "" {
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
