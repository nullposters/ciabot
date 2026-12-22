package bot

import (
	"context"
	"log/slog"
	"slices"
	"time"

	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"

	"github.com/nullposters/ciabot/impl/go/internal/dossiertopics"
	"github.com/nullposters/ciabot/impl/go/internal/store"
)

// The spec's opt-in dossiers (spec section 10), for CIABOT_DOSSIERS=enlist: people enlist, and
// each of their messages adds to that day's totals. Only totals are kept, never text. This file
// records; enlistcmd.go has the commands, enlistview.go renders a file and enlistdata.go moves
// files through data files. Roster dossiers (dossiers.go) are a different feature.

const (
	// interestThreshold is the score from which a message counts toward its closest interest.
	interestThreshold = 0.35
	// enlistRecordTimeout bounds saving a message's totals. It starts once the message is scored,
	// so a slow cover-up or model never loses the record.
	enlistRecordTimeout = 5 * time.Second
)

// enlistRecorder adds enlisted people's messages to their files.
type enlistRecorder struct {
	st       *store.Store
	api      reactionAPI
	channels channelSource
	model    *topicModel
	now      func() time.Time
	log      *slog.Logger
}

// hook is the recorder's messageHook. The pipeline has already left out the messages section 10.2
// does, and those another synced bot acts on. Problems are logged, never shown.
func (c *enlistRecorder) hook(ctx context.Context, in incoming, out outcome) {
	s, m := in.settings, in.Message
	if s == nil || !s.DossiersEnabled || excluded(s, m, store.FeatureDossiers) {
		return
	}
	log := c.log.With(slog.String("guild_id", in.GuildID.String()), slog.String("message_id", m.ID.String()))
	lookup, cancel := context.WithTimeout(context.WithoutCancel(ctx), enlistRecordTimeout)
	defer cancel()
	enlisted, err := c.st.Enlisted(lookup, in.GuildID, m.Author.ID)
	if err != nil {
		log.Error("dossier: look up file", slog.Any("err", err))
		return
	}
	if !enlisted {
		return
	}
	ch, err := c.channels.channel(lookup, in.GuildID, m.ChannelID)
	if err != nil {
		log.Error("dossier: look up channel, message not recorded", slog.Any("err", safeErr(err)))
		return
	}
	channel := ch.WebhookChannelID // a thread's parent
	if len(s.DossierChannels) > 0 && !slices.Contains(s.DossierChannels, channel) {
		return
	}

	sent := m.CreatedAt
	if sent.IsZero() {
		sent = m.ID.Time()
	}
	totals := store.EnlistTotals{Messages: 1, Channels: map[snowflake.ID]int{channel: 1}}
	totals.Hours[sent.UTC().Hour()] = 1
	if out.Replay != nil {
		totals.Redactions = 1
	}
	if reply := replyTo(in.GuildID, m); reply != nil && reply.AuthorID != 0 && reply.AuthorID != m.Author.ID {
		totals.Replies = map[snowflake.ID]int{reply.AuthorID: 1}
	}
	interest, scored := c.interest(ctx, *s, m.Content)
	if scored {
		totals.Scored = 1
	}
	if interest != "" {
		totals.Interests = map[string]int{interest: 1}
	}

	save, cancelSave := context.WithTimeout(context.WithoutCancel(ctx), enlistRecordTimeout)
	defer cancelSave()
	recorded, err := c.st.RecordEnlisted(save, in.GuildID, store.EnlistRecord{
		User: m.Author.ID, Message: m.ID, Day: store.EnlistDay(sent), Totals: totals,
	}, c.now())
	if err != nil {
		log.Error("dossier: record message", slog.Any("err", err))
		return
	}
	if recorded && interest != "" {
		c.react(ctx, in, out, interest, log)
	}
}

// interest is what a message is about, or empty for nothing in particular. scored is false when the
// message is too short or the model isn't ready; analyze waits at most topicTimeout.
func (c *enlistRecorder) interest(ctx context.Context, s store.Settings, text string) (name string, scored bool) {
	spans, plain := textForTopics(text)
	if c.model == nil || len(spans) < 2 {
		return "", false
	}
	interests := s.Interests()
	topics := make([]dossiertopics.Topic, len(interests))
	for i, in := range interests {
		topics[i] = dossiertopics.Topic{Name: in.Name, Examples: in.Examples}
	}
	result, ok := c.model.analyze(ctx, plain, topics, nil)
	if !ok {
		return "", false
	}
	if i := closestInterest(result.Scores); i >= 0 {
		return interests[i].Name, true
	}
	return "", true
}

// closestInterest is the index of the highest score, the first on a tie, or -1 when it is below
// the threshold.
func closestInterest(scores []float64) int {
	best := -1
	for i, score := range scores {
		if score >= interestThreshold && (best < 0 || score > scores[best]) {
			best = i
		}
	}
	return best
}

// react adds the interest's reaction, if it has one (spec section 10.5), after the message's other
// reactions.
func (c *enlistRecorder) react(ctx context.Context, in incoming, out outcome, interest string, log *slog.Logger) {
	i := slices.IndexFunc(in.settings.DossierReactions, func(r store.InterestReaction) bool { return r.Interest == interest })
	if i < 0 {
		return
	}
	reactions, err := parseReaction(in.settings.DossierReactions[i].Reaction)
	if err != nil {
		log.Warn("dossier: stored reaction is not valid", slog.Any("err", err))
		return
	}
	if !claimSpelled(in, reactions) {
		return
	}
	channel, target := in.Message.ChannelID, in.Message.ID
	if out.Replay != nil {
		target = out.Replay.ID
		if out.Replay.ChannelID != 0 {
			channel = out.Replay.ChannelID
		}
	}
	for _, r := range reactions {
		if err := c.api.AddReaction(channel, target, apiEmoji(r), rest.WithCtx(ctx)); err != nil {
			log.Warn("dossier: react failed",
				slog.String("missing", permissionHint(err, "Add Reactions")), slog.Any("err", safeErr(err)))
			return
		}
	}
}
