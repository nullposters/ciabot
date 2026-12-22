package bot

import (
	"context"
	"log/slog"
	"slices"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"

	"github.com/nullposters/ciabot/impl/go/internal/redact"
	"github.com/nullposters/ciabot/impl/go/internal/store"
)

func excluded(s *store.Settings, m discord.Message, feature store.Feature) bool {
	if s == nil {
		return false
	}
	var roles []snowflake.ID
	if m.Member != nil {
		roles = m.Member.RoleIDs
	}
	return s.Excludes(m.Author.ID, roles, feature)
}

func claimSpelled(in incoming, reactions []string) bool {
	if len(reactions) == 0 || in.spelled == nil || !slices.ContainsFunc([]rune(reactions[0]), isRegionalIndicator) {
		return true
	}
	if *in.spelled {
		return false
	}
	*in.spelled = true
	return true
}

func personalReactions(api reactionAPI, rng redact.Rand, log *slog.Logger) messageHook {
	return func(ctx context.Context, in incoming, out outcome) {
		s := in.settings
		if s == nil || !s.ReactionsEnabled || excluded(s, in.Message, store.FeatureReactions) {
			return
		}
		channel, target := in.Message.ChannelID, in.Message.ID
		if out.Replay != nil {
			target = out.Replay.ID
			if out.Replay.ChannelID != 0 {
				channel = out.Replay.ChannelID
			}
		}
		for _, rule := range s.Reactions {
			if rule.User != in.Message.Author.ID || rng.IntN(100) >= rule.Chance {
				continue
			}
			reactions, err := parseReaction(rule.Reaction)
			if err != nil || !claimSpelled(in, reactions) {
				continue
			}
			for _, r := range reactions {
				if err := api.AddReaction(channel, target, apiEmoji(r), rest.WithCtx(ctx)); err != nil {
					log.Warn("personal reaction failed", slog.Any("err", safeErr(err)))
					break
				}
			}
		}
	}
}
