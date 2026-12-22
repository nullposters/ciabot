package bot

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/handler"
	"github.com/disgoorg/snowflake/v2"

	"github.com/nullposters/ciabot/impl/go/internal/store"
)

// The commands of opt-in dossiers (spec sections 6.1 and 10.1): /cia dossier for anyone, and
// /cia-admin dossiers for mods. They exist only in enlist mode.

// enlistCommands holds what the /cia dossier handlers need.
type enlistCommands struct {
	st    *store.Store
	log   *slog.Logger
	model *topicModel
	now   func() time.Time
}

// enlistPerson is someone a /cia dossier command is about.
type enlistPerson struct {
	ID    snowflake.ID
	Name  string
	Roles []snowflake.ID
}

func enlistOptions() discord.ApplicationCommandOptionSubCommandGroup {
	return discord.ApplicationCommandOptionSubCommandGroup{
		Name: "dossier", Description: "Your file at the agency, if you enlist",
		Options: []discord.ApplicationCommandOptionSubCommand{
			ruleSub("enlist", "Let the agency keep a file on you in this server"),
			ruleSub("forget", "Delete your file and stop recording"),
			ruleSub("view", "Show your file, or someone's",
				discord.ApplicationCommandOptionUser{Name: "agent", Description: "Whose file (default: yours)"},
				discord.ApplicationCommandOptionBool{Name: "share", Description: "Show it to the whole channel"}),
		},
	}
}

func (c *enlistCommands) routes(r handler.Router) {
	r.Command("/enlist", c.handle("enlist", func(e *handler.CommandEvent, guild snowflake.ID, self enlistPerson) (string, error) {
		return c.enlist(e.Ctx, guild, self)
	}))
	r.Command("/forget", c.handle("forget", func(e *handler.CommandEvent, guild snowflake.ID, self enlistPerson) (string, error) {
		return c.forget(e.Ctx, guild, self.ID)
	}))
	r.Command("/view", c.handle("view", func(e *handler.CommandEvent, guild snowflake.ID, self enlistPerson) (string, error) {
		d := e.SlashCommandInteractionData()
		agent := self
		if m, ok := d.OptMember("agent"); ok {
			agent = personOf(m.Member)
		} else if u, ok := d.OptUser("agent"); ok { // someone who left
			agent = enlistPerson{ID: u.ID, Name: u.EffectiveName()}
		}
		return c.view(e.Ctx, guild, agent)
	}))
}

func personOf(m discord.Member) enlistPerson {
	return enlistPerson{ID: m.User.ID, Name: m.EffectiveName(), Roles: m.RoleIDs}
}

// handle runs a /cia dossier subcommand for the person who used it. The reply is theirs alone,
// unless it worked and they asked to share it.
func (c *enlistCommands) handle(what string, run func(*handler.CommandEvent, snowflake.ID, enlistPerson) (string, error)) handler.CommandHandler {
	return func(e *handler.CommandEvent) error {
		guild, member := e.GuildID(), e.Member()
		if guild == nil || member == nil {
			return e.CreateMessage(errorMessage())
		}
		text, err := run(e, *guild, personOf(member.Member))
		if err != nil {
			return e.CreateMessage(failureReply(c.log, userCmd+" dossier "+what, guild.String(), err))
		}
		msg := reply(text)
		if e.SlashCommandInteractionData().Bool("share") {
			msg.Flags = 0
		}
		return e.CreateMessage(msg)
	}
}

// settings are the server's, or a userError while dossiers are off there.
func (c *enlistCommands) settings(ctx context.Context, guild snowflake.ID) (store.Settings, error) {
	s, err := c.st.Settings(ctx, guild)
	if err == nil && !s.DossiersEnabled {
		err = userErrorf("Dossiers are off in this server.")
	}
	return s, err
}

func (c *enlistCommands) enlist(ctx context.Context, guild snowflake.ID, who enlistPerson) (string, error) {
	s, err := c.settings(ctx, guild)
	if err != nil {
		return "", err
	}
	if s.Excludes(who.ID, who.Roles, store.FeatureDossiers) {
		return "", userErrorf("The mods have left you out of dossiers in this server.")
	}
	opened, err := c.st.Enlist(ctx, guild, who.ID, c.now())
	if err != nil {
		return "", err
	}
	if !opened {
		return "", userErrorf("%s", "You're already enlisted. `"+userCmd+" dossier view` shows your file, and `"+userCmd+" dossier forget` deletes it.")
	}
	return "You're enlisted. From now on the agency keeps a file on you in this server.\n" +
		"- **What's kept:** totals for each day: how many messages you sent, at which hours (UTC), in which channels, " +
		"whose messages you replied to, how many were redacted, how many were compared with the interests " +
		"(`" + adminCmd + " dossiers interests`), and how many were about each.\n" +
		"- **What isn't:** the text of your messages is never kept. Days older than 90 are deleted.\n" +
		"- **Who sees it:** anyone in this server can read your file with `" + userCmd + " dossier view`. If the server moves " +
		"to another bot account, the mods can move your file with it.\n" +
		"- **Changed your mind?** `" + userCmd + " dossier forget` deletes your file and everything in it.", nil
}

func (c *enlistCommands) forget(ctx context.Context, guild, user snowflake.ID) (string, error) {
	deleted, err := c.st.DeleteEnlistFile(ctx, guild, user)
	if err != nil {
		return "", err
	}
	if !deleted {
		return "", userErrorf("You don't have a file in this server.")
	}
	return "Your file and everything in it is deleted, and you're off the list.", nil
}

func (c *enlistCommands) view(ctx context.Context, guild snowflake.ID, agent enlistPerson) (string, error) {
	s, err := c.settings(ctx, guild)
	if err != nil {
		return "", err
	}
	file, err := c.st.EnlistFile(ctx, guild, agent.ID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return "", err
	}
	if err != nil || s.Excludes(agent.ID, agent.Roles, store.FeatureDossiers) {
		// One reply for both, so it doesn't tell who is excluded.
		return "", userErrorf("There's no file to show on <@%s>. People open their own with `"+userCmd+" dossier enlist`.", agent.ID)
	}
	now := c.now()
	v := enlistFileView{
		User: agent.ID, Name: agent.Name, Totals: file.Totals(now),
		Days: max(0, int(now.Sub(file.Enlisted)/(24*time.Hour))),
	}
	for _, i := range s.Interests() {
		v.Interests = append(v.Interests, i.Name)
	}
	if v.Totals.Messages > 0 && v.Totals.Scored == 0 {
		if state := c.model.state(ctx); state != "ready" {
			v.ModelState = state
		}
	}
	if !s.Excludes(agent.ID, agent.Roles, store.FeatureTallies) {
		v.TopTally, v.TopTallyCount, err = c.st.TopTally(ctx, guild, agent.ID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return "", err
		}
	}
	return v.render(), nil
}

func enlistAdminOptions() discord.ApplicationCommandOptionSubCommandGroup {
	text := func(name, desc string, required bool, maxLen int) discord.ApplicationCommandOptionString {
		return discord.ApplicationCommandOptionString{Name: name, Description: desc, Required: required, MaxLength: &maxLen}
	}
	interest := func(name string) discord.ApplicationCommandOptionString {
		o := text(name, "The interest", true, store.MaxInterestLen)
		o.Autocomplete = true
		return o
	}
	examples := func(desc string) discord.ApplicationCommandOptionString {
		return text("examples", desc, false, store.MaxInterestExamples*(store.MaxInterestExample+2))
	}
	channel := discord.ApplicationCommandOptionChannel{Name: "channel", Description: "The channel", Required: true, ChannelTypes: channelTypes}
	return discord.ApplicationCommandOptionSubCommandGroup{
		Name: "dossiers", Description: "Interests and channels of dossiers",
		Options: []discord.ApplicationCommandOptionSubCommand{
			ruleSub("add-interest", "Add an interest", text("text", "Like a game's name", true, store.MaxInterestLen),
				examples("Comma-separated phrases messages are compared with (default: its name)")),
			ruleSub("remove-interest", "Remove one of this server's interests", interest("text")),
			ruleSub("examples", "Set the phrases messages are compared with", interest("interest"),
				examples("Comma-separated; leave out to use just its name")),
			ruleSub("reaction", "React to messages about an interest", interest("interest"),
				text("reaction", "An emoji, or a word in letter emoji; leave out to stop", false, store.MaxReactionLen)),
			ruleSub("interests", "List the interests"),
			ruleSub("add-channel", "Record only in the listed channels", channel),
			ruleSub("remove-channel", "Take a channel off the list", channel),
			ruleSub("channels", "List the channels dossiers record in"),
		},
	}
}

func (a admin) enlistRoutes(r handler.Router) {
	r.Command("/add-interest", a.mutate("dossiers add-interest", func(d discord.SlashCommandInteractionData, _ time.Time) settingsChange {
		examples, given := d.OptString("examples")
		return addInterest(d.String("text"), examples, given)
	}))
	r.Command("/remove-interest", a.mutate("dossiers remove-interest", func(d discord.SlashCommandInteractionData, _ time.Time) settingsChange {
		return removeInterest(d.String("text"))
	}))
	r.Command("/examples", a.mutate("dossiers examples", func(d discord.SlashCommandInteractionData, _ time.Time) settingsChange {
		examples, given := d.OptString("examples")
		return setInterestExamples(d.String("interest"), examples, given)
	}))
	r.Command("/reaction", a.mutate("dossiers reaction", func(d discord.SlashCommandInteractionData, _ time.Time) settingsChange {
		reaction, given := d.OptString("reaction")
		return setInterestReaction(d.String("interest"), reaction, given)
	}))
	r.Command("/interests", a.view("dossiers interests", interestsList))
	r.Command("/add-channel", a.mutate("dossiers add-channel", func(d discord.SlashCommandInteractionData, _ time.Time) settingsChange {
		return addDossierChannel(d.Snowflake("channel"))
	}))
	r.Command("/remove-channel", a.mutate("dossiers remove-channel", func(d discord.SlashCommandInteractionData, _ time.Time) settingsChange {
		return removeDossierChannel(d.Snowflake("channel"))
	}))
	r.Command("/channels", a.view("dossiers channels", dossierChannelsList))
	own := func(s store.Settings) []string { return s.DossierInterests }
	r.Autocomplete("/remove-interest", a.interestAutocomplete("text", own))
	r.Autocomplete("/examples", a.interestAutocomplete("interest", own))
	r.Autocomplete("/reaction", a.interestAutocomplete("interest", func(s store.Settings) []string {
		var names []string
		for _, i := range s.Interests() {
			names = append(names, i.Name)
		}
		return names
	}))
}

func (a admin) interestAutocomplete(option string, names func(store.Settings) []string) handler.AutocompleteHandler {
	return func(e *handler.AutocompleteEvent) error {
		guild := e.GuildID()
		if guild == nil {
			return e.AutocompleteResult(nil)
		}
		s, err := a.st.Settings(e.Ctx, *guild)
		if err != nil {
			a.log.Error("interest autocomplete", slog.String("guild_id", guild.String()), slog.Any("err", err))
			return e.AutocompleteResult(nil)
		}
		return e.AutocompleteResult(interestChoices(names(s), e.Data.String(option)))
	}
}

// interestChoices are the names containing typed, in any case, at most maxAutocompleteChoices.
func interestChoices(names []string, typed string) []discord.AutocompleteChoice {
	typed = strings.ToLower(strings.TrimSpace(typed))
	choices := []discord.AutocompleteChoice{}
	for _, name := range names {
		if len(choices) < maxAutocompleteChoices && strings.Contains(strings.ToLower(name), typed) {
			choices = append(choices, discord.AutocompleteChoiceString{Name: name, Value: name})
		}
	}
	return choices
}

// interestExamples reads typed examples: like a tally's topic examples, and at least one.
func interestExamples(text string) ([]string, error) {
	examples := topicExamples(text)
	if len(examples) == 0 {
		return nil, userErrorf("Give at least one example (several are comma-separated).")
	}
	return examples, nil
}

// serverInterest is the server's interest called name, as it spells it. builtIn is whether it is a
// built-in one.
func serverInterest(s *store.Settings, name string) (interest string, builtIn bool, err error) {
	interests := s.Interests()
	i := store.FindInterest(interests, strings.TrimSpace(name))
	if i < 0 {
		return "", false, userErrorf("**%s** isn't an interest here. `"+adminCmd+" dossiers interests` lists them.", escapeMarkdown(strings.TrimSpace(name)))
	}
	return interests[i].Name, i < len(interests)-len(s.DossierInterests), nil
}

// dropExamples and dropReaction take an interest's entry off the list.
func dropExamples(s *store.Settings, interest string) {
	s.DossierExamples = slices.DeleteFunc(s.DossierExamples, func(e store.InterestExamples) bool { return e.Interest == interest })
}

func dropReaction(s *store.Settings, interest string) {
	s.DossierReactions = slices.DeleteFunc(s.DossierReactions, func(r store.InterestReaction) bool { return r.Interest == interest })
}

func addInterest(text, examples string, given bool) settingsChange {
	return func(s *store.Settings) (string, error) {
		name := strings.TrimSpace(text)
		if name == "" {
			return "", userErrorf("The interest can't be empty.")
		}
		if known, _, err := serverInterest(s, name); err == nil {
			return "", userErrorf("**%s** is already an interest.", escapeMarkdown(known))
		}
		s.DossierInterests = append(s.DossierInterests, name)
		msg := fmt.Sprintf("Added the interest **%s**. Messages from now on can count toward it.", escapeMarkdown(name))
		if given {
			list, err := interestExamples(examples)
			if err != nil {
				return "", err
			}
			s.DossierExamples = append(s.DossierExamples, store.InterestExamples{Interest: name, Examples: list})
			msg += " Examples: " + escapeMarkdown(strings.Join(list, ", ")) + "."
		}
		return msg, nil
	}
}

func removeInterest(text string) settingsChange {
	return func(s *store.Settings) (string, error) {
		name, builtIn, err := serverInterest(s, text)
		if err != nil {
			return "", err
		}
		if builtIn {
			return "", userErrorf("**%s** is built in, so it can't be removed.", escapeMarkdown(name))
		}
		s.DossierInterests = slices.DeleteFunc(s.DossierInterests, func(i string) bool { return i == name })
		dropExamples(s, name)
		dropReaction(s, name)
		return fmt.Sprintf("Removed the interest **%s**. Files don't show it any more.", escapeMarkdown(name)), nil
	}
}

func setInterestExamples(interest, examples string, given bool) settingsChange {
	return func(s *store.Settings) (string, error) {
		name, builtIn, err := serverInterest(s, interest)
		if err != nil {
			return "", err
		}
		if builtIn {
			return "", userErrorf("**%s** is built in, so its examples can't be changed.", escapeMarkdown(name))
		}
		dropExamples(s, name)
		if !given {
			return fmt.Sprintf("**%s** has no examples now: messages are compared with its name.", escapeMarkdown(name)), nil
		}
		list, err := interestExamples(examples)
		if err != nil {
			return "", err
		}
		s.DossierExamples = append(s.DossierExamples, store.InterestExamples{Interest: name, Examples: list})
		return fmt.Sprintf("Messages are now compared with these for **%s**: %s.", escapeMarkdown(name), escapeMarkdown(strings.Join(list, ", "))), nil
	}
}

func setInterestReaction(interest, reaction string, given bool) settingsChange {
	return func(s *store.Settings) (string, error) {
		name, _, err := serverInterest(s, interest)
		if err != nil {
			return "", err
		}
		had := len(s.DossierReactions)
		dropReaction(s, name)
		if !given {
			if len(s.DossierReactions) == had {
				return "", userErrorf("**%s** has no reaction.", escapeMarkdown(name))
			}
			return fmt.Sprintf("Messages about **%s** get no reaction any more.", escapeMarkdown(name)), nil
		}
		reaction = strings.TrimSpace(reaction)
		if _, err := parseReaction(reaction); err != nil {
			return "", err
		}
		s.DossierReactions = append(s.DossierReactions, store.InterestReaction{Interest: name, Reaction: reaction})
		return fmt.Sprintf("Enlisted people's messages about **%s** now get %s. It shows the channel what a message counted toward.", escapeMarkdown(name), reaction), nil
	}
}

func interestsList(s store.Settings) discord.MessageCreate {
	var items, plain []string
	builtIn := len(store.BuiltInInterests())
	for i, interest := range s.Interests() {
		line := interest.Name
		if i >= builtIn {
			line += " (this server's own"
			if e := slices.IndexFunc(s.DossierExamples, func(e store.InterestExamples) bool { return e.Interest == interest.Name }); e >= 0 {
				line += "; examples: " + strings.Join(s.DossierExamples[e].Examples, ", ")
			}
			line += ")"
		}
		shown := escapeMarkdown(line)
		if r := slices.IndexFunc(s.DossierReactions, func(r store.InterestReaction) bool { return r.Interest == interest.Name }); r >= 0 {
			line += " " + s.DossierReactions[r].Reaction
			shown += " " + s.DossierReactions[r].Reaction
		}
		items, plain = append(items, shown), append(plain, line)
	}
	return listMessage("Dossier interests", items, plain, "", "interests.txt")
}

func addDossierChannel(id snowflake.ID) settingsChange {
	return func(s *store.Settings) (string, error) {
		if slices.Contains(s.DossierChannels, id) {
			return "", userErrorf("<#%s> is already on the list.", id)
		}
		s.DossierChannels = append(s.DossierChannels, id)
		return dossierChannelsText(*s), nil
	}
}

func removeDossierChannel(id snowflake.ID) settingsChange {
	return func(s *store.Settings) (string, error) {
		i := slices.Index(s.DossierChannels, id)
		if i < 0 {
			return "", userErrorf("<#%s> isn't on the list.", id)
		}
		s.DossierChannels = slices.Delete(s.DossierChannels, i, i+1)
		return dossierChannelsText(*s), nil
	}
}

func dossierChannelsList(s store.Settings) discord.MessageCreate {
	return reply(dossierChannelsText(s))
}

// dossierChannelsText says where dossiers record. 50 mentions fit in a message.
func dossierChannelsText(s store.Settings) string {
	if len(s.DossierChannels) == 0 {
		return "Dossiers record in every channel."
	}
	mentions := make([]string, len(s.DossierChannels))
	for i, id := range s.DossierChannels {
		mentions[i] = "<#" + id.String() + ">"
	}
	return "Dossiers record only in " + strings.Join(mentions, ", ") + "."
}
