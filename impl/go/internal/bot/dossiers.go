package bot

import (
	"context"
	"log/slog"
	"time"

	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"

	"github.com/nullposters/ciabot/impl/go/internal/dossiertopics"
	"github.com/nullposters/ciabot/impl/go/internal/store"
)

const dossierQueueSize = 32
const defaultDossierThreshold = 0.35
const dossierScoreTimeout = 3 * time.Second
const dossierPruneInterval = time.Hour

type dossierScoreTask struct {
	activity                     store.DossierActivity
	targetChannel, targetMessage snowflake.ID
	text                         string
	topics                       []dossiertopics.Topic
}

type dossierCollector struct {
	store     *store.Store
	api       reactionAPI
	channels  channelSource
	client    *dossiertopics.Client
	queue     chan dossierScoreTask
	log       *slog.Logger
	threshold float64
}

func (c *dossierCollector) hook(ctx context.Context, in incoming, out outcome) {
	cfg, err := c.store.DossierSettings(ctx, in.GuildID)
	if err != nil {
		c.log.Warn("read dossier collection settings", slog.Any("err", err))
		return
	}
	if !cfg.Active {
		return
	}
	m := in.Message
	if excluded(in.settings, m, store.FeatureDossiers) {
		return
	}
	ch, err := c.channels.channel(ctx, in.GuildID, m.ChannelID)
	if err != nil || ch.PrivateThread {
		return
	}
	activity := store.DossierActivity{
		Guild: in.GuildID, User: m.Author.ID, Message: m.ID,
		Channel: ch.WebhookChannelID, Sent: m.ID.Time(), Redacted: out.Redacted,
	}
	if reply := replyTo(in.GuildID, m); reply != nil && reply.GuildID == in.GuildID && reply.ChannelID == m.ChannelID {
		activity.ReplyTo = reply.AuthorID
	}
	topics, err := c.store.RecordDossierActivity(ctx, activity)
	if err != nil {
		c.log.Warn("record dossier activity", slog.Any("err", err))
		return
	}
	if c.client == nil || len(topics) == 0 || m.Content == "" {
		return
	}
	task := dossierScoreTask{
		activity: activity, text: m.Content, topics: make([]dossiertopics.Topic, len(topics)),
		targetChannel: m.ChannelID, targetMessage: m.ID,
	}
	if out.Replay != nil {
		task.targetMessage = out.Replay.ID
		if out.Replay.ChannelID != 0 {
			task.targetChannel = out.Replay.ChannelID
		}
	}
	for i, topic := range topics {
		task.topics[i] = dossiertopics.Topic{Name: topic.Name, Examples: topic.Examples}
	}
	select {
	case c.queue <- task:
	default:
	}
}

func (c *dossierCollector) score(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case task := <-c.queue:
			request, cancel := context.WithTimeout(ctx, dossierScoreTimeout)
			result, err := c.client.Score(request, task.text, task.topics, c.threshold)
			cancel()
			if err != nil {
				continue
			}
			switch result.State {
			case dossiertopics.Match, dossiertopics.NoMatch:
				c.recordScore(ctx, task, result.Topic)
			}
		}
	}
}

func (c *dossierCollector) recordScore(ctx context.Context, task dossierScoreTask, topic string) {
	emoji, err := c.store.RecordDossierScore(ctx, task.activity, topic)
	if err != nil {
		if ctx.Err() == nil {
			c.log.Warn("record dossier topic count", slog.Any("err", err))
		}
		return
	}
	if emoji == "" {
		return
	}

	reactionCtx, cancel := context.WithTimeout(ctx, dossierScoreTimeout)
	defer cancel()
	if err := c.api.AddReaction(task.targetChannel, task.targetMessage, apiEmoji(emoji), rest.WithCtx(reactionCtx)); err != nil && ctx.Err() == nil {
		c.log.Warn("dossier topic reaction failed",
			slog.String("guild_id", task.activity.Guild.String()),
			slog.String("channel_id", task.targetChannel.String()),
			slog.String("message_id", task.targetMessage.String()),
			slog.String("missing", permissionHint(err, "Add Reactions")),
			slog.Any("err", safeErr(err)))
	}
}

// prune deletes old days of both kinds of dossiers, in every mode and every server.
func (c *dossierCollector) prune(ctx context.Context) {
	ticker := time.NewTicker(dossierPruneInterval)
	defer ticker.Stop()
	for {
		if err := c.store.PruneDossiers(ctx, time.Now()); err != nil && ctx.Err() == nil {
			c.log.Warn("prune dossiers", slog.Any("err", err))
		}
		if err := c.store.PruneEnlistDays(ctx, time.Now()); err != nil && ctx.Err() == nil {
			c.log.Warn("prune enlisted people's dossiers", slog.Any("err", err))
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return
		}
	}
}
