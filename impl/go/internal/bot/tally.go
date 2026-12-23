package bot

import (
	"context"
	"log/slog"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"

	"github.com/nullposters/ciabot/impl/go/internal/dossiertopics"
	"github.com/nullposters/ciabot/impl/go/internal/match"
	"github.com/nullposters/ciabot/impl/go/internal/store"
)

// maxReactionLetters is the longest word a reaction can spell in letter emoji. Discord allows 20
// different reactions on a message, and other tallies may need some of them.
const maxReactionLetters = 10

// customEmoji is a custom server emoji as Discord puts it in message text: <:name:id>, or
// <a:name:id> when animated.
var customEmoji = regexp.MustCompile(`^<a?:([A-Za-z0-9_]{2,32}):([0-9]{1,20})>$`)

// isRegionalIndicator reports whether r is one of the letter emoji 🇦..🇿.
func isRegionalIndicator(r rune) bool { return r >= 0x1F1E6 && r <= 0x1F1FF }

// parseReaction reads a tally's reaction (spec section 5.1) and returns the reactions to add, in
// order: one custom emoji (<:name:id>), one reaction per letter of a word spelled in letter
// emoji (each letter at most once, since Discord can't add the same reaction twice), or one
// unicode emoji. Surrounding spaces are ignored. Errors are userErrors.
//
// A unicode emoji is only checked loosely (no spaces, no plain letters or digits, nothing
// that looks like markup); Discord has the final say when the bot reacts.
func parseReaction(s string) ([]string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, userErrorf("The reaction can't be empty.")
	}
	if customEmoji.MatchString(s) {
		return []string{s}, nil
	}
	rs := []rune(s)
	if slices.ContainsFunc(rs, isRegionalIndicator) {
		if !allFunc(rs, isRegionalIndicator) {
			return nil, userErrorf("A reaction spelled in letter emoji can only contain letter emoji (🇦 to 🇿).")
		}
		if len(rs) > maxReactionLetters {
			return nil, userErrorf("A reaction can spell at most %d letters.", maxReactionLetters)
		}
		out := make([]string, len(rs))
		for i, r := range rs {
			if slices.Contains(rs[:i], r) {
				return nil, userErrorf("Each letter can only be used once in a reaction (Discord can't add the same reaction twice).")
			}
			out[i] = string(r)
		}
		return out, nil
	}
	if !plausibleEmoji(rs) {
		return nil, userErrorf("That doesn't look like an emoji. Use one emoji, a custom emoji from this server, or a short word in letter emoji like 🇧🇦🇩.")
	}
	return []string{s}, nil
}

// plausibleEmoji is the loose check for one unicode emoji: it has a non-ASCII rune, and no
// spaces, ASCII letters or markup characters. Digits, # and * are allowed for keycaps (1️⃣).
func plausibleEmoji(rs []rune) bool {
	if len(rs) > store.MaxReactionLen {
		return false
	}
	nonASCII := false
	for _, r := range rs {
		switch {
		case r > unicode.MaxASCII:
			if unicode.IsSpace(r) {
				return false
			}
			nonASCII = true
		case r >= '0' && r <= '9', r == '#', r == '*':
		default:
			return false
		}
	}
	return nonASCII
}

func allFunc[T any](s []T, f func(T) bool) bool {
	for _, v := range s {
		if !f(v) {
			return false
		}
	}
	return true
}

// apiEmoji is a reaction in the form Discord's reaction endpoint takes in its URL path:
// name:id for a custom emoji, the emoji itself otherwise, path-escaped either way.
func apiEmoji(reaction string) string {
	if m := customEmoji.FindStringSubmatch(reaction); m != nil {
		return url.PathEscape(m[1] + ":" + m[2])
	}
	return url.PathEscape(reaction)
}

// matchingTallies returns the tallies that count a message with this text (spec section 5.3):
// any of the tally's words match, and the tally doesn't skip URLs or the text has none.
func matchingTallies(tallies []store.Tally, text string) []store.Tally {
	var out []store.Tally
	for _, t := range tallies {
		if !match.New(terms(t.Words)).Any(text) {
			continue
		}
		if t.SkipURLs && match.HasURL(text) {
			continue
		}
		out = append(out, t)
	}
	return out
}

// tallyStore is the part of the store the tally counter uses.
type tallyStore interface {
	Tallies(ctx context.Context, guildID snowflake.ID) ([]store.Tally, error)
	Increment(ctx context.Context, guildID snowflake.ID, tally string, userID snowflake.ID, at time.Time, messageID snowflake.ID) (int, bool, error)
}

// reactionAPI is the part of Discord's REST API the tally counter uses.
type reactionAPI interface {
	AddReaction(channelID snowflake.ID, messageID snowflake.ID, emoji string, opts ...rest.RequestOpt) error
}

// countTimeout bounds counting one message, the topic model included. It's a time of its own, so a slow
// cover-up never costs the count.
const countTimeout = 5 * time.Second

// tallyCounter counts messages for the server's tallies and reacts on them. Its hook runs in
// the message pipeline after the cover-up. The tally switch and exclusions gate counting and reactions.
type tallyCounter struct {
	tallies tallyStore
	api     reactionAPI
	now     func() time.Time
	log     *slog.Logger
	model   *topicModel
}

// hook is the tally counter's messageHook. For each tally the message matches, it adds one to
// the author's count (the store applies the cooldown) and reacts, on the replay when the
// cover-up replaced the message, else on the message itself. The reaction goes on even when
// the cooldown kept the message from counting. Problems are logged, never shown.
func (c *tallyCounter) hook(ctx context.Context, in incoming, out outcome) {
	m := in.Message
	if in.settings != nil && (!in.settings.TalliesEnabled || excluded(in.settings, m, store.FeatureTallies)) {
		return
	}
	log := c.log.With(
		slog.String("guild_id", in.GuildID.String()),
		slog.String("channel_id", m.ChannelID.String()),
		slog.String("message_id", m.ID.String()),
	)
	countCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), countTimeout)
	defer cancel()
	tallies, err := c.tallies.Tallies(countCtx, in.GuildID)
	if err != nil {
		log.Error("tallies: load", slog.Any("err", err))
		return
	}
	matched := matchWithTopics(countCtx, c.model, tallies, m.Content)
	if len(matched) == 0 {
		return
	}

	channel, target := m.ChannelID, m.ID
	if out.Replay != nil {
		target = out.Replay.ID
		if out.Replay.ChannelID != 0 {
			channel = out.Replay.ChannelID
		}
	}
	at := m.CreatedAt
	if at.IsZero() {
		at = c.now()
	}
	for _, t := range matched {
		count, counted, err := c.tallies.Increment(countCtx, in.GuildID, t.Name, m.Author.ID, at, m.ID)
		if err != nil {
			log.Error("tallies: count", slog.String("tally", t.Name), slog.Any("err", err))
		} else {
			log.Debug("tallies: matched", slog.String("tally", t.Name), slog.Bool("counted", counted), slog.Int("count", count))
		}
	}
	// Reactions can be slow, so they come once everything is counted.
	for _, t := range matched {
		reactions, err := parseReaction(t.Reaction)
		if err != nil {
			log.Warn("tallies: stored reaction is not valid", slog.String("tally", t.Name), slog.Any("err", err))
			continue
		}
		// Every matching tally reacts; a spelled word only keeps reactions to people from adding another.
		claimSpelled(in, reactions)
		for _, r := range reactions {
			if err := c.api.AddReaction(channel, target, apiEmoji(r), rest.WithCtx(ctx)); err != nil {
				// One letter failing means the word can't be spelled: stop this tally's reactions.
				log.Warn("tallies: react failed",
					slog.String("tally", t.Name),
					slog.String("missing", permissionHint(err, "Add Reactions")),
					slog.Any("err", safeErr(err)))
				break
			}
		}
	}
}

// matchWithTopics is matchingTallies plus the tallies whose topic the message is about (spec
// section 5.3). Only tallies that need it are scored, all in one request.
func matchWithTopics(ctx context.Context, m *topicModel, tallies []store.Tally, text string) []store.Tally {
	if m == nil {
		return matchingTallies(tallies, text)
	}
	hasURL := match.HasURL(text)
	counts := make([]bool, len(tallies))
	var topics []dossiertopics.Topic
	var indices []int
	for i, t := range tallies {
		if t.SkipURLs && hasURL {
			continue
		}
		counts[i] = match.New(terms(t.Words)).Any(text)
		if !counts[i] && len(t.Topic) > 0 {
			topics = append(topics, dossiertopics.Topic{Name: t.Name, Examples: t.Topic})
			indices = append(indices, i)
		}
	}
	if len(topics) > 0 {
		spans, plain := textForTopics(text)
		if len(spans) >= 2 {
			if result, ok := m.analyze(ctx, plain, topics, nil); ok {
				for j, i := range indices {
					counts[i] = topicCounts(result.Scores[j], tallies[i])
				}
			}
		}
	}
	var out []store.Tally
	for i, t := range tallies {
		if counts[i] {
			out = append(out, t)
		}
	}
	return out
}
