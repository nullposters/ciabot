package bot

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/disgoorg/disgo/cache"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/handler"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"

	"github.com/nullposters/ciabot/impl/go/internal/store"
)

func (d *dossierCommands) view(e *handler.CommandEvent) error {
	guild := e.GuildID()
	if guild == nil || e.Member() == nil || e.Member().Pending {
		return e.CreateMessage(reply("Dossiers are unavailable in this server."))
	}
	if err := e.DeferCreateMessage(true); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(e.Ctx, dossierCommandTimeout)
	defer cancel()
	message, err := d.readView(ctx, e, *guild)
	if err != nil {
		message = failureReply(d.log, userCmd+" dossier view", guild.String(), err).Content
	}
	return updateDossierResponse(e, message)
}

type dossierVisibilityAPI interface {
	GetGuild(guildID snowflake.ID, withCounts bool, opts ...rest.RequestOpt) (*discord.RestGuild, error)
	GetGuildChannels(guildID snowflake.ID, opts ...rest.RequestOpt) ([]discord.GuildChannel, error)
}

func (d *dossierCommands) readView(ctx context.Context, e *handler.CommandEvent, guild snowflake.ID) (string, error) {
	settings, err := d.st.DossierSettings(ctx, guild)
	if err != nil {
		return "", err
	}
	if !settings.Active {
		return "", userErrorf("Dossiers are off in this server.")
	}
	data := e.SlashCommandInteractionData()
	target := *e.Member()
	if _, specified := data.OptSnowflake("user"); specified {
		member, ok := data.OptMember("user")
		if !ok || member.User.ID == 0 || member.User.Bot || member.User.System || member.Pending {
			return "", userErrorf("No dossier is available for that user.")
		}
		target = member
	}

	share := data.Bool("share")
	requested := settings.Channels
	if share {
		if e.Channel().ID() != settings.ShareChannel || !slices.Contains(settings.Channels, settings.ShareChannel) {
			return "", userErrorf("Use the configured dossier sharing channel to share a file.")
		}
		requested = []snowflake.ID{settings.ShareChannel}
	}
	visible, err := visibleDossierChannels(ctx, e.Client().Rest, guild, e.Channel().ID(), e.Member().Member, requested, share)
	if err != nil {
		return "", err
	}
	if len(visible) == 0 {
		return "", userErrorf("No dossier activity is available in the channels you can access.")
	}

	now := time.Now()
	summary, err := d.readFile(ctx, guild, target.Member, visible, now)
	if err != nil {
		return "", err
	}
	message := renderDossier(target.EffectiveName(), target.User.ID, summary, settings.Topics, now)
	if !share {
		return message, nil
	}
	message += "\n*Activity from this channel only.*"
	sent, err := e.Client().Rest.CreateMessage(settings.ShareChannel, discord.MessageCreate{
		Content: message, Flags: discord.MessageFlagSuppressEmbeds, AllowedMentions: noMentions(),
	}, rest.WithCtx(ctx))
	if err != nil {
		return "", fmt.Errorf("share dossier: %w", err)
	}
	return fmt.Sprintf("Dossier shared in %s. https://discord.com/channels/%s/%s/%s",
		discord.ChannelMention(settings.ShareChannel), guild, settings.ShareChannel, sent.ID), nil
}

// readFile reads a member's dossier. Someone excluded from dossiers gets the same reply as someone
// without one, so it doesn't tell who is excluded.
func (d *dossierCommands) readFile(ctx context.Context, guild snowflake.ID, member discord.Member, channels []snowflake.ID, now time.Time) (store.DossierSummary, error) {
	server, err := d.st.Settings(ctx, guild)
	if err != nil {
		return store.DossierSummary{}, err
	}
	noFile := userErrorf("No dossier is available for that user.")
	if server.Excludes(member.User.ID, member.RoleIDs, store.FeatureDossiers) {
		return store.DossierSummary{}, noFile
	}
	summary, err := d.st.ReadDossier(ctx, guild, member.User.ID, channels, now)
	if errors.Is(err, store.ErrNotFound) {
		return store.DossierSummary{}, noFile
	}
	return summary, err
}

// Use fresh permissions because the underlying data may reveal activity from
// channels whose overwrites changed. Public output only uses the destination's
// activity. Private output can include configured channels the requester can
// read. A user must open an age-restricted channel to view its activity.
func visibleDossierChannels(ctx context.Context, api dossierVisibilityAPI, guild, source snowflake.ID, member discord.Member, requested []snowflake.ID, share bool) ([]snowflake.ID, error) {
	fresh, err := api.GetGuild(guild, false, rest.WithCtx(ctx))
	if err != nil {
		return nil, fmt.Errorf("load guild roles for dossier: %w", err)
	}
	channels, err := api.GetGuildChannels(guild, rest.WithCtx(ctx))
	if err != nil {
		return nil, fmt.Errorf("load channels for dossier: %w", err)
	}
	permissions := cache.New(cache.WithCaches(cache.FlagGuilds, cache.FlagRoles))
	permissions.AddGuild(discord.CacheGuild{Guild: fresh.Guild})
	for _, role := range fresh.Roles {
		role.GuildID = guild
		permissions.AddRole(role)
	}
	member.GuildID = guild
	required := discord.PermissionViewChannel | discord.PermissionReadMessageHistory
	if share {
		required |= discord.PermissionSendMessages
	}
	var visible []snowflake.ID
	for _, channel := range channels {
		if channel.GuildID() != guild || !slices.Contains(requested, channel.ID()) {
			continue
		}
		if textChannel, ok := channel.(discord.GuildMessageChannel); !ok || (textChannel.NSFW() && source != channel.ID()) {
			continue
		}
		if permissions.MemberPermissionsInChannel(channel, member).Has(required) {
			visible = append(visible, channel.ID())
		}
	}
	return visible, nil
}

func renderDossier(name string, user snowflake.ID, s store.DossierSummary, topics []store.DossierTopic, now time.Time) string {
	var b strings.Builder
	fmt.Fprintf(&b, "**FILE #%04d · %s**\n", user%10000, escapeMarkdown(strings.ToUpper(name)))
	if s.Messages == 0 {
		return b.String() + "No activity on file yet. The agency is patient."
	}
	fmt.Fprintf(&b, "**Activity:** %s in the last %d days\n", pluralCount(s.Messages, "message"), store.DossierWindowDays)
	if s.Messages >= 20 {
		start, quiet := dossierActivityWindows(s.Hours)
		if start != quiet {
			fmt.Fprintf(&b, "**UTC activity:** busiest %02d:00–%02d:00 · quietest %02d:00–%02d:00\n",
				start, (start+4)%24, quiet, (quiet+4)%24)
		}
	}

	activeTopics := make(map[string]int)
	if s.Scored > 0 {
		for _, topic := range topics {
			if n := s.Topics[topic.Name]; n >= 2 {
				activeTopics[topic.Name] = n
			}
		}
	}
	rankedTopics := rankDossierCounts(activeTopics, 4)
	if len(rankedTopics) == 0 {
		b.WriteString("**Interests:** none established yet\n")
	} else {
		var shown []string
		for _, topic := range rankedTopics {
			shown = append(shown, fmt.Sprintf("%s %d%%", escapeMarkdown(topic), dossierPercent(activeTopics[topic], s.Scored)))
		}
		fmt.Fprintf(&b, "**Interests:** %s\n", strings.Join(shown, " · "))
	}
	if len(s.Channels) > 0 {
		var shown []string
		for _, id := range rankDossierCounts(s.Channels, 4) {
			shown = append(shown, fmt.Sprintf("%s %d%%", discord.ChannelMention(id), dossierPercent(s.Channels[id], s.Messages)))
		}
		fmt.Fprintf(&b, "**Channels:** %s\n", strings.Join(shown, " · "))
	}
	if len(s.Replies) > 0 {
		var shown []string
		for _, id := range rankDossierCounts(s.Replies, 3) {
			shown = append(shown, fmt.Sprintf("%s (%d)", discord.UserMention(id), s.Replies[id]))
		}
		fmt.Fprintf(&b, "**Known associates:** %s\n", strings.Join(shown, " · "))
	}
	fmt.Fprintf(&b, "**Redactions:** %d\n", s.Redactions)
	fmt.Fprintf(&b, "**Assessment:** %s", dossierAssessment(user, s, rankedTopics, activeTopics, now))
	return b.String()
}

func rankDossierCounts[K interface{ ~string | ~uint64 }](counts map[K]int, limit int) []K {
	keys := make([]K, 0, len(counts))
	for key := range counts {
		keys = append(keys, key)
	}
	slices.SortFunc(keys, func(a, b K) int {
		if counts[a] != counts[b] {
			return counts[b] - counts[a]
		}
		if a < b {
			return -1
		}
		if b < a {
			return 1
		}
		return 0
	})
	return keys[:min(len(keys), limit)]
}

func dossierActivityWindows(hours [24]int) (int, int) {
	var sums [24]int
	for i := range sums {
		for j := range 4 {
			sums[i] += hours[(i+j)%24]
		}
	}
	peak, quiet := 0, 0
	for i, sum := range sums {
		if sum > sums[peak] {
			peak = i
		}
		if sum < sums[quiet] {
			quiet = i
		}
	}
	return peak, quiet
}

func dossierPercent(n, total int) int {
	return (200*n + total) / (2 * total)
}

func dossierAssessment(user snowflake.ID, s store.DossierSummary, topics []string, counts map[string]int, now time.Time) string {
	rotation := (uint64(user) + uint64(now.UTC().YearDay())) % 3
	if len(topics) != 0 {
		lines := [...]string{
			"Subject made %d references to **%s**. The matter is apparently still open.",
			"Filed %d reports under **%s**. Staff have asked for a separate drawer.",
			"Agency observation confirms %d references to **%s**. The subject insists it barely came up.",
		}
		topic := escapeMarkdown(topics[0])
		return fmt.Sprintf(lines[rotation], counts[topics[0]], topic)
	}
	if s.Redactions > 0 {
		lines := [...]string{
			"Redacted %d times. The paperwork has achieved sentience.",
			"Recorded %d redactions. The same department has requested additional stationery.",
			"Agency files contain %d redactions. A summary has been redacted for clarity.",
		}
		return fmt.Sprintf(lines[rotation], s.Redactions)
	}
	if s.Messages < 20 {
		return "The file is thin. Investigators are pretending this is routine."
	}
	lines := [...]string{
		"Subject remains at large and appears comfortable with the arrangement.",
		"Nothing conclusive. The agency has extended the investigation anyway.",
		"Reports continue to arrive. None of the responsible departments have claimed them.",
	}
	return lines[rotation]
}
