package bot

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/handler"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"

	"github.com/nullposters/ciabot/impl/go/internal/store"
)

const (
	dossierCommandTimeout = 30 * time.Second
	dossierRosterPage     = 1000 // Discord's maximum page size.
	dossierTopicLimit     = 20
	dossierExampleLimit   = 8
	dossierTopicNameLen   = 40
	dossierExampleLen     = 100
)

type dossierCommands struct {
	st  *store.Store
	log *slog.Logger

	// Serialize admin operations within a server. Activation has Discord side
	// effects before writing the roster, and topic changes read before editing.
	admins guildLocks
}

// guildLocks is a lock for each server. The zero value is ready to use.
type guildLocks struct {
	mu sync.Mutex
	m  map[snowflake.ID]chan struct{}
}

// lock waits for the server's lock until ctx is done, and returns what releases it.
func (l *guildLocks) lock(ctx context.Context, guild snowflake.ID) (unlock func(), err error) {
	l.mu.Lock()
	if l.m == nil {
		l.m = map[snowflake.ID]chan struct{}{}
	}
	held, ok := l.m[guild]
	if !ok {
		held = make(chan struct{}, 1)
		l.m[guild] = held
	}
	l.mu.Unlock()
	select {
	case held <- struct{}{}:
		return func() { <-held }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type guildRosterAPI interface {
	GetMembers(guildID snowflake.ID, limit int, after snowflake.ID, opts ...rest.RequestOpt) ([]discord.Member, error)
}

func dossierAdminOptions() discord.ApplicationCommandOptionSubCommandGroup {
	channel := func(name, description string, required bool) discord.ApplicationCommandOptionChannel {
		return discord.ApplicationCommandOptionChannel{
			Name: name, Description: description, Required: required,
			ChannelTypes: []discord.ChannelType{discord.ChannelTypeGuildText, discord.ChannelTypeGuildNews},
		}
	}
	activate := []discord.ApplicationCommandOption{
		channel("share_channel", "Collect activity here and allow dossiers to be shared here", true),
	}
	for i := 2; i <= 5; i++ {
		activate = append(activate, channel(fmt.Sprintf("channel_%d", i), "Also collect from this channel", false))
	}
	name := discord.ApplicationCommandOptionString{
		Name: "name", Description: "Name of the topic shown on the file", Required: true, MaxLength: ptr(dossierTopicNameLen),
	}
	return discord.ApplicationCommandOptionSubCommandGroup{
		Name: "dossier", Description: "Manage this server's dossiers",
		Options: []discord.ApplicationCommandOptionSubCommand{
			{Name: "activate", Description: "Announce and start dossiers in the chosen channels", Options: activate},
			{Name: "deactivate", Description: "Stop collecting and showing dossiers"},
			{Name: "add-user", Description: "Enroll a current member for future activity", Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionUser{Name: "user", Description: "Server member to enroll", Required: true},
			}},
			{Name: "remove-user", Description: "Delete a member's dossier and stop collecting", Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionUser{Name: "user", Description: "Server member to remove"},
				discord.ApplicationCommandOptionString{Name: "user_id", Description: "Numeric Discord ID, useful for a former member", MaxLength: ptr(20)},
			}},
			{Name: "set-topic", Description: "Create or replace a topic and its example phrases", Options: []discord.ApplicationCommandOption{
				name,
				discord.ApplicationCommandOptionString{
					Name: "examples", Description: "Two to eight example phrases separated by |", Required: true,
					MaxLength: ptr(dossierExampleLimit * (dossierExampleLen + 3)),
				},
			}},
			{Name: "topic-emoji", Description: "Set or clear a topic's reaction without editing its examples", Options: []discord.ApplicationCommandOption{
				name,
				discord.ApplicationCommandOptionString{
					Name: "emoji", Description: "An emoji to react with, or off to clear it", Required: true,
					MaxLength: ptr(store.MaxReactionLen),
				},
			}},
			{Name: "remove-topic", Description: "Remove a topic from classification and display", Options: []discord.ApplicationCommandOption{name}},
			{Name: "topics", Description: "List the server's dossier topics"},
		},
	}
}

func dossierViewOptions() discord.ApplicationCommandOptionSubCommandGroup {
	return discord.ApplicationCommandOptionSubCommandGroup{
		Name: "dossier", Description: "Open an agency file",
		Options: []discord.ApplicationCommandOptionSubCommand{{
			Name: "view", Description: "Read a member's dossier",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionUser{Name: "user", Description: "Whose file to open (default: yours)"},
				discord.ApplicationCommandOptionBool{Name: "share", Description: "Post activity from the dossier sharing channel here"},
			},
		}},
	}
}

func (d *dossierCommands) adminRoutes(r handler.Router) {
	r.Command("/activate", d.admin("activate", d.activate))
	r.Command("/deactivate", d.admin("deactivate", d.deactivate))
	r.Command("/add-user", d.admin("add-user", d.addUser))
	r.Command("/remove-user", d.admin("remove-user", d.removeUser))
	r.Command("/set-topic", d.admin("set-topic", d.setTopic))
	r.Command("/topic-emoji", d.admin("topic-emoji", d.topicEmoji))
	r.Command("/remove-topic", d.admin("remove-topic", d.removeTopic))
	r.Command("/topics", d.admin("topics", d.topics))
}

func (d *dossierCommands) admin(name string, run func(context.Context, *handler.CommandEvent, snowflake.ID) (string, error)) handler.CommandHandler {
	return func(e *handler.CommandEvent) error {
		guild := e.GuildID()
		if guild == nil {
			return e.CreateMessage(reply("Dossiers are unavailable in this server."))
		}
		member := e.Member()
		if member == nil || (!member.Permissions.Has(discord.PermissionManageGuild) && !member.Permissions.Has(discord.PermissionAdministrator)) {
			return e.CreateMessage(reply("You need Manage Server to change dossiers."))
		}
		if err := e.DeferCreateMessage(true); err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(e.Ctx, dossierCommandTimeout)
		defer cancel()
		message, err := d.runAdmin(ctx, e, *guild, run)
		if err != nil {
			message = failureReply(d.log, adminCmd+" dossier "+name, guild.String(), err).Content
		}
		return updateDossierResponse(e, message)
	}
}

// runAdmin runs an admin operation once the server's earlier ones are done.
func (d *dossierCommands) runAdmin(ctx context.Context, e *handler.CommandEvent, guild snowflake.ID, run func(context.Context, *handler.CommandEvent, snowflake.ID) (string, error)) (string, error) {
	unlock, err := d.admins.lock(ctx, guild)
	if err != nil {
		return "", userErrorf("Another dossier change is still running in this server. Try again in a moment.")
	}
	defer unlock()
	return run(ctx, e, guild)
}

func updateDossierResponse(e *handler.CommandEvent, content string) error {
	_, err := e.UpdateInteractionResponse(discord.MessageUpdate{Content: &content, AllowedMentions: noMentions()})
	return err
}

// Snapshot the complete REST roster before changing any settings. Discord's
// List Guild Members endpoint requires the Server Members Intent to be enabled
// in the Developer Portal even though we use HTTP and do not subscribe to member events.
// Members excluded from dossiers in settings are left out.
func dossierRoster(ctx context.Context, api guildRosterAPI, guild snowflake.ID, asOf time.Time, settings store.Settings) ([]snowflake.ID, error) {
	var out []snowflake.ID
	var after snowflake.ID
	for {
		members, err := api.GetMembers(guild, dossierRosterPage, after, rest.WithCtx(ctx))
		if err != nil {
			var apiErr *rest.Error
			if errors.As(err, &apiErr) && apiErr.Response != nil && apiErr.Response.StatusCode == 403 {
				return nil, userErrorf("I couldn't list all server members. Check that Server Members Intent is enabled for this bot in the Discord Developer Portal.")
			}
			return nil, fmt.Errorf("list server members: %w", err)
		}
		if len(members) > dossierRosterPage {
			return nil, errors.New("server roster page exceeded the requested limit")
		}
		slices.SortFunc(members, func(a, b discord.Member) int { return cmp.Compare(a.User.ID, b.User.ID) })
		for _, member := range members {
			if member.User.ID <= after || member.JoinedAt == nil {
				return nil, errors.New("server roster contained incomplete or out-of-order members")
			}
			after = member.User.ID
			if !member.User.Bot && !member.User.System && !member.Pending && !member.JoinedAt.After(asOf) &&
				!settings.Excludes(member.User.ID, member.RoleIDs, store.FeatureDossiers) {
				out = append(out, member.User.ID)
			}
		}
		if len(members) < dossierRosterPage {
			return out, nil
		}
	}
}

func (d *dossierCommands) activate(ctx context.Context, e *handler.CommandEvent, guild snowflake.ID) (string, error) {
	settings, err := d.st.DossierSettings(ctx, guild)
	if err != nil {
		return "", err
	}
	if settings.Active {
		return "", userErrorf("Dossiers are already active. Deactivate them first to change collection channels.")
	}

	data := e.SlashCommandInteractionData()
	share, ok := data.OptChannel("share_channel")
	if !ok {
		return "", userErrorf("Choose a sharing channel.")
	}
	selected := []discord.ResolvedChannel{share}
	for i := 2; i <= 5; i++ {
		if channel, ok := data.OptChannel(fmt.Sprintf("channel_%d", i)); ok {
			selected = append(selected, channel)
		}
	}
	var channels []snowflake.ID
	for _, channel := range selected {
		if slices.Contains(channels, channel.ID) {
			return "", userErrorf("Choose each collection channel only once.")
		}
		if channel.ID == 0 || (channel.GuildID != 0 && channel.GuildID != guild) ||
			(channel.Type != discord.ChannelTypeGuildText && channel.Type != discord.ChannelTypeGuildNews) {
			return "", userErrorf("Dossiers collect from text and announcement channels in this server.")
		}
		if !channel.Permissions.Has(discord.PermissionViewChannel, discord.PermissionReadMessageHistory) {
			return "", userErrorf("Choose channels you can read.")
		}
		channels = append(channels, channel.ID)
	}

	var roster []snowflake.ID
	if !settings.Initialized {
		server, err := d.st.Settings(ctx, guild)
		if err != nil {
			return "", err
		}
		roster, err = dossierRoster(ctx, e.Client().Rest, guild, time.Now(), server)
		if err != nil {
			return "", err
		}
		if len(roster) == 0 {
			return "", userErrorf("No eligible server members were returned. Dossiers are still off.")
		}
	}
	notice := "Dossier notice: an admin is setting up joke files in this channel. Once active, CIABot keeps 90 days of activity totals, including message counts, hours, replies, redactions and topic matches. Message text is processed locally for topics. Use " + userCmd + " dossier view to open a file or contact a server admin to be removed. Activity from age-restricted channels can only be viewed from that channel."
	if settings.Initialized {
		notice += " Previously enrolled members keep their enrollment."
	} else {
		notice += " Current members are enrolled together, except anyone excluded from dossiers. New members must be added by an admin."
	}
	for _, channel := range channels {
		_, err := e.Client().Rest.CreateMessage(channel, discord.MessageCreate{Content: notice, AllowedMentions: noMentions()}, rest.WithCtx(ctx))
		if err != nil {
			var apiErr *rest.Error
			if errors.As(err, &apiErr) && apiErr.Response != nil && apiErr.Response.StatusCode == 403 {
				return "", userErrorf("I can't post the dossier notice in %s. Dossiers are still off.", discord.ChannelMention(channel))
			}
			return "", fmt.Errorf("post dossier notice in %s: %w", channel, err)
		}
	}

	count, err := d.st.ActivateDossiers(ctx, guild, store.DossierSettings{Channels: channels, ShareChannel: share.ID}, roster, time.Now())
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("Dossiers are active for %s in %s. New members must be added with `"+adminCmd+" dossier add-user`.",
		pluralCount(count, "member"), pluralCount(len(channels), "channel")), nil
}

func (d *dossierCommands) deactivate(ctx context.Context, _ *handler.CommandEvent, guild snowflake.ID) (string, error) {
	if err := d.st.DeactivateDossiers(ctx, guild); err != nil {
		return "", err
	}
	return "Dossiers are off. Collection and viewing are paused. Existing activity will still age out.", nil
}

func (d *dossierCommands) addUser(ctx context.Context, e *handler.CommandEvent, guild snowflake.ID) (string, error) {
	settings, err := d.st.DossierSettings(ctx, guild)
	if err != nil {
		return "", err
	}
	if !settings.Active {
		return "", userErrorf("Dossiers are off. Activate them first.")
	}
	member, ok := e.SlashCommandInteractionData().OptMember("user")
	if !ok || member.User.ID == 0 || member.User.Bot || member.User.System || member.Pending {
		return "", userErrorf("Choose a current human member of this server.")
	}
	server, err := d.st.Settings(ctx, guild)
	if err != nil {
		return "", err
	}
	if server.Excludes(member.User.ID, member.RoleIDs, store.FeatureDossiers) {
		return "", userErrorf("That member is excluded from dossiers. `%s exclude list` shows who is.", adminCmd)
	}
	added, err := d.st.AddDossierMember(ctx, guild, member.User.ID, time.Now())
	if err != nil {
		return "", err
	}
	if !added {
		return "", userErrorf("That member already has a dossier.")
	}
	return "Member enrolled. Their file starts with new activity.", nil
}

func (d *dossierCommands) removeUser(ctx context.Context, e *handler.CommandEvent, guild snowflake.ID) (string, error) {
	data := e.SlashCommandInteractionData()
	id, selected := data.OptSnowflake("user")
	raw, entered := data.OptString("user_id")
	if selected == entered {
		return "", userErrorf("Choose either a user or a numeric Discord ID.")
	}
	if entered {
		parsed, err := snowflake.Parse(raw)
		if err != nil || parsed == 0 {
			return "", userErrorf("Enter a valid numeric Discord ID.")
		}
		id = parsed
	}
	removed, err := d.st.RemoveDossierMember(ctx, guild, id)
	if err != nil {
		return "", err
	}
	if !removed {
		return "", userErrorf("That member has no dossier to remove.")
	}
	return "Dossier deleted. Collection has stopped for that member.", nil
}

func (d *dossierCommands) setTopic(ctx context.Context, e *handler.CommandEvent, guild snowflake.ID) (string, error) {
	data := e.SlashCommandInteractionData()
	topic, err := parseDossierTopic(data.String("name"), data.String("examples"))
	if err != nil {
		return "", err
	}
	settings, err := d.st.DossierSettings(ctx, guild)
	if err != nil {
		return "", err
	}
	if !settings.Initialized {
		return "", userErrorf("Activate dossiers before configuring topics.")
	}
	index := dossierTopicIndex(settings.Topics, topic.Name)
	if index != -1 {
		settings.Topics[index].Examples = topic.Examples
		topic = settings.Topics[index]
	} else if len(settings.Topics) < dossierTopicLimit {
		settings.Topics = append(settings.Topics, topic)
	} else {
		return "", userErrorf("This server already has %d dossier topics.", dossierTopicLimit)
	}
	if err := d.st.SetDossierTopics(ctx, guild, settings.Topics); err != nil {
		return "", err
	}
	return fmt.Sprintf("Saved **%s** with %s. Updated examples apply to new activity.",
		escapeMarkdown(topic.Name), pluralCount(len(topic.Examples), "example")), nil
}

func (d *dossierCommands) topicEmoji(ctx context.Context, e *handler.CommandEvent, guild snowflake.ID) (string, error) {
	data := e.SlashCommandInteractionData()
	emoji, err := parseDossierTopicEmoji(data.String("emoji"))
	if err != nil {
		return "", err
	}
	settings, err := d.st.DossierSettings(ctx, guild)
	if err != nil {
		return "", err
	}
	index := dossierTopicIndex(settings.Topics, strings.TrimSpace(data.String("name")))
	if index == -1 {
		return "", userErrorf("That dossier topic doesn't exist.")
	}
	topic := &settings.Topics[index]
	topic.Emoji = emoji
	if err := d.st.SetDossierTopics(ctx, guild, settings.Topics); err != nil {
		return "", err
	}
	if emoji == "" {
		return fmt.Sprintf("Cleared the reaction for **%s**.", escapeMarkdown(topic.Name)), nil
	}
	return fmt.Sprintf("New hits for **%s** will react with %s.", escapeMarkdown(topic.Name), emoji), nil
}

func parseDossierTopicEmoji(input string) (string, error) {
	if strings.EqualFold(strings.TrimSpace(input), "off") {
		return "", nil
	}
	reactions, err := parseReaction(input)
	if err != nil || len(reactions) != 1 {
		return "", userErrorf("Use one emoji, one custom emoji, or off.")
	}
	return reactions[0], nil
}

func (d *dossierCommands) removeTopic(ctx context.Context, e *handler.CommandEvent, guild snowflake.ID) (string, error) {
	settings, err := d.st.DossierSettings(ctx, guild)
	if err != nil {
		return "", err
	}
	index := dossierTopicIndex(settings.Topics, strings.TrimSpace(e.SlashCommandInteractionData().String("name")))
	if index == -1 {
		return "", userErrorf("That dossier topic doesn't exist.")
	}
	if err := d.st.SetDossierTopics(ctx, guild, slices.Delete(settings.Topics, index, index+1)); err != nil {
		return "", err
	}
	return "Dossier topic removed.", nil
}

func (d *dossierCommands) topics(ctx context.Context, _ *handler.CommandEvent, guild snowflake.ID) (string, error) {
	settings, err := d.st.DossierSettings(ctx, guild)
	if err != nil {
		return "", err
	}
	if len(settings.Topics) == 0 {
		return "This server has no dossier topics. Add one with `" + adminCmd + " dossier set-topic`.", nil
	}
	var detail, compact strings.Builder
	detail.WriteString("**Dossier topics**\n")
	compact.WriteString("**Dossier topics**\n")
	for _, topic := range settings.Topics {
		line := fmt.Sprintf("• %s · %s", escapeMarkdown(topic.Name), pluralCount(len(topic.Examples), "example"))
		detail.WriteString(line)
		fmt.Fprintf(&compact, "• %s", escapeMarkdown(topic.Name))
		if topic.Emoji != "" {
			fmt.Fprintf(&detail, " · %s", topic.Emoji)
			compact.WriteString(" · reaction on")
		}
		detail.WriteByte('\n')
		compact.WriteByte('\n')
	}
	if utf8.RuneCountInString(detail.String()) > maxReplyLen {
		return compact.String(), nil
	}
	return detail.String(), nil
}

func parseDossierTopic(name, input string) (store.DossierTopic, error) {
	topic := store.DossierTopic{Name: strings.TrimSpace(name)}
	if topic.Name == "" || utf8.RuneCountInString(topic.Name) > dossierTopicNameLen || strings.ContainsFunc(topic.Name, unicode.IsControl) {
		return store.DossierTopic{}, userErrorf("Use a single-line topic name of up to %d characters.", dossierTopicNameLen)
	}
	parts := strings.Split(input, "|")
	if len(parts) < 2 || len(parts) > dossierExampleLimit {
		return store.DossierTopic{}, userErrorf("Enter two to %d examples separated by |.", dossierExampleLimit)
	}
	for _, part := range parts {
		example := strings.TrimSpace(part)
		if example == "" || utf8.RuneCountInString(example) > dossierExampleLen || strings.ContainsFunc(example, unicode.IsControl) {
			return store.DossierTopic{}, userErrorf("Each example must be a single line of up to %d characters.", dossierExampleLen)
		}
		for _, previous := range topic.Examples {
			if strings.EqualFold(previous, example) {
				return store.DossierTopic{}, userErrorf("Each topic example must be different.")
			}
		}
		topic.Examples = append(topic.Examples, example)
	}
	return topic, nil
}

func dossierTopicIndex(topics []store.DossierTopic, name string) int {
	return slices.IndexFunc(topics, func(topic store.DossierTopic) bool { return strings.EqualFold(topic.Name, name) })
}
