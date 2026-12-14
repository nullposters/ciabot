package bot

import (
	"context"
	"log/slog"
	"slices"
	"time"

	"github.com/disgoorg/snowflake/v2"

	"github.com/nullposters/ciabot/impl/go/internal/dossiertopics"
	"github.com/nullposters/ciabot/impl/go/internal/store"
)

const dossierQueueSize = 32
const defaultDossierThreshold = 0.35
const dossierScoreTimeout = 3 * time.Second
const dossierPruneInterval = time.Hour

type dossierScoreTask struct {
	activity store.DossierActivity
	text     string
	topics   []dossiertopics.Topic
}

type dossierCollector struct {
	store     *store.Store
	channels  channelSource
	guilds    []snowflake.ID
	client    *dossiertopics.Client
	queue     chan dossierScoreTask
	log       *slog.Logger
	threshold float64
}

func (c *dossierCollector) hook(ctx context.Context, in incoming, out outcome) {
	if !slices.Contains(c.guilds, in.GuildID) {
		return
	}
	cfg, err := c.store.DossierSettings(ctx, in.GuildID)
	if err != nil {
		c.log.Warn("read dossier collection settings", slog.Any("err", err))
		return
	}
	if !cfg.Active {
		return
	}
	m := in.Message
	ch, err := c.channels.channel(ctx, in.GuildID, m.ChannelID)
	if err != nil || ch.PrivateThread {
		return
	}
	activity := store.DossierActivity{
		Guild: in.GuildID, User: m.Author.ID, Message: m.ID,
		Channel: ch.WebhookChannelID, Sent: m.ID.Time(), Redacted: out.Replay != nil,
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
	task := dossierScoreTask{activity: activity, text: m.Content, topics: make([]dossiertopics.Topic, len(topics))}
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
				if err := c.store.RecordDossierScore(ctx, task.activity, result.Topic); err != nil && ctx.Err() == nil {
					c.log.Warn("record dossier topic count", slog.Any("err", err))
				}
			}
		}
	}
}

func (c *dossierCollector) prune(ctx context.Context) {
	ticker := time.NewTicker(dossierPruneInterval)
	defer ticker.Stop()
	for {
		if err := c.store.PruneDossiers(ctx, time.Now()); err != nil && ctx.Err() == nil {
			c.log.Warn("prune dossiers", slog.Any("err", err))
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return
		}
	}
}
