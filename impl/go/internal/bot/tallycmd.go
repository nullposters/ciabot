package bot

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/handler"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"

	"github.com/nullposters/ciabot/impl/go/internal/store"
)

// leaderboardSize is how many users a leaderboard lists.
const leaderboardSize = 10

// maxAutocompleteChoices is the most choices Discord takes in one autocomplete reply.
const maxAutocompleteChoices = 25

// maxWordsOption bounds the comma-separated words option.
const maxWordsOption = 1000

// maxTopicOption fits a full topic: its examples and the commas between them.
const maxTopicOption = store.MaxTopicExamples * (store.MaxTopicExample + 2)

// tallySubcommands are the /cia-admin tally subcommands with a tally option, which autocompletes.
var tallySubcommands = []string{"delete", "reset", "words-add", "words-remove", "reaction", "header", "cooldown", "skip-urls", "topic"}

// routes registers the handlers of /cia-admin tally.
func (t tallyAdmin) routes(r handler.Router) {
	r.Command("/create", t.create)
	r.Command("/delete", t.delete)
	r.Command("/reset", t.reset)
	r.Command("/list", t.list)
	r.Command("/words-add", t.modify("words-add", func(d discord.SlashCommandInteractionData) tallyChange {
		return addTallyWords(d.String("words"), d.String("match"))
	}))
	r.Command("/words-remove", t.modify("words-remove", func(d discord.SlashCommandInteractionData) tallyChange {
		return removeTallyWords(d.String("words"))
	}))
	r.Command("/reaction", t.modify("reaction", func(d discord.SlashCommandInteractionData) tallyChange {
		return setTallyReaction(d.String("reaction"))
	}))
	r.Command("/header", t.modify("header", func(d discord.SlashCommandInteractionData) tallyChange {
		return setTallyHeader(d.String("text"))
	}))
	r.Command("/cooldown", t.modify("cooldown", func(d discord.SlashCommandInteractionData) tallyChange {
		return setTallyCooldown(d.String("duration"))
	}))
	r.Command("/skip-urls", t.modify("skip-urls", func(d discord.SlashCommandInteractionData) tallyChange {
		return setTallySkipURLs(d.Bool("enabled"))
	}))
	r.Command("/topic", t.modify("topic", func(d discord.SlashCommandInteractionData) tallyChange {
		return setTallyTopic(d, t.model.state(context.Background()))
	}))
	r.Command("/test", testTopicHandler(t.st, t.log, t.model))
	for _, sub := range tallySubcommands {
		r.Autocomplete("/"+sub, tallyAutocomplete(t.st, t.log))
	}
}

// tallyOption is the tally name option, autocompleted from the server's tallies.
func tallyOption(desc string) discord.ApplicationCommandOptionString {
	maxLen := 32
	return discord.ApplicationCommandOptionString{Name: "tally", Description: desc, Required: true, Autocomplete: true, MaxLength: &maxLen}
}

// tallyAdminOptions is the /cia-admin tally group.
func tallyAdminOptions() discord.ApplicationCommandOptionSubCommandGroup {
	str := func(name, desc string, required bool, maxLen int) discord.ApplicationCommandOptionString {
		return discord.ApplicationCommandOptionString{Name: name, Description: desc, Required: required, MaxLength: &maxLen}
	}
	sub := func(name, desc string, opts ...discord.ApplicationCommandOption) discord.ApplicationCommandOptionSubCommand {
		return discord.ApplicationCommandOptionSubCommand{Name: name, Description: desc, Options: opts}
	}
	matchOpt := discord.ApplicationCommandOptionString{
		Name:        "match",
		Description: "Whole words only (default) or anywhere, inside other words too",
		Choices: []discord.ApplicationCommandOptionChoiceString{
			{Name: "whole word", Value: string(store.MatchWord)},
			{Name: "substring", Value: string(store.MatchSubstring)},
		},
	}
	words := func(desc string) discord.ApplicationCommandOptionString {
		return str("words", desc, true, maxWordsOption)
	}
	reaction := str("reaction", "One emoji, a custom emoji, or a short word in letter emoji like 🇧🇦🇩", true, store.MaxReactionLen)

	threshold := discord.ApplicationCommandOptionInt{Name: "threshold", Description: "How close to the topic a message must be, in percent (default 35)", MinValue: ptr(1), MaxValue: ptr(100)}
	optionalWords := words("Words that count, comma-separated; needed without a topic")
	optionalWords.Required = false

	return discord.ApplicationCommandOptionSubCommandGroup{
		Name:        "tally",
		Description: "Reaction tallies for this server",
		Options: []discord.ApplicationCommandOptionSubCommand{
			sub("create", "Create a tally",
				str("name", "Name: lower-case letters, digits, - or _", true, 32),
				reaction,
				optionalWords,
				matchOpt,
				str("topic", "Examples of what messages are about, comma-separated", false, maxTopicOption),
				threshold),
			sub("topic", "Set a tally's topic or threshold; with neither, remove the topic",
				tallyOption("The tally"),
				str("examples", "Examples of what messages are about, comma-separated", false, maxTopicOption),
				threshold),
			sub("test", "Show a message's key words and how it scores on each tally's topic",
				str("text", "The message to test", true, 2000)),
			sub("delete", "Delete a tally and its counts", tallyOption("The tally to delete")),
			sub("reset", "Clear a tally's counts, keep its settings", tallyOption("The tally to reset")),
			sub("list", "List this server's tallies"),
			sub("words-add", "Add words to a tally",
				tallyOption("The tally"), words("Words to add, comma-separated"), matchOpt),
			sub("words-remove", "Remove words from a tally",
				tallyOption("The tally"), words("Words to remove, comma-separated")),
			sub("reaction", "Change a tally's reaction", tallyOption("The tally"), reaction),
			sub("header", "Change the text shown above a tally's leaderboard",
				tallyOption("The tally"),
				str("text", "The header; leave out to clear it", false, store.MaxTallyHeader)),
			sub("cooldown", "Set how long after a counted message the same user can't count again",
				tallyOption("The tally"),
				str("duration", "Like 30s, 5m or 1h (at most 1w), or off", true, 50)),
			sub("skip-urls", "Choose whether messages with a link count",
				tallyOption("The tally"),
				discord.ApplicationCommandOptionBool{Name: "enabled", Description: "True: messages with a link don't count", Required: true}),
		},
	}
}

// tallyAdmin holds what the /cia-admin tally handlers need.
type tallyAdmin struct {
	st    *store.Store
	log   *slog.Logger
	model *topicModel
}

// tallyChange edits a tally in place and returns the reply for the mod. A userError rejects the
// change with that text.
type tallyChange func(t *store.Tally) (string, error)

// tallyName reads a tally name option. Names are lower-case; case and surrounding spaces in
// what was typed don't matter.
func tallyName(s string) string { return strings.ToLower(strings.TrimSpace(s)) }

// noSuchTally is the reply for a tally name that doesn't exist.
func noSuchTally(name string) error {
	return userErrorf("There's no tally called **%s**. `"+adminCmd+" tally list` shows them.", escapeMarkdown(name))
}

// applyTallyChange runs change on the tally's latest saved state in one transaction. The result
// must pass the store's validation; if it doesn't, or change fails, nothing is saved.
// Validation problems come back as a userError.
func applyTallyChange(ctx context.Context, st *store.Store, guildID snowflake.ID, name string, change tallyChange) (string, error) {
	var msg string
	_, err := st.ModifyTally(ctx, guildID, name, func(t *store.Tally) error {
		m, err := change(t)
		if err != nil {
			return err
		}
		if err := t.Validate(); err != nil {
			return rejected(err)
		}
		msg = m
		return nil
	})
	if errors.Is(err, store.ErrNotFound) {
		return "", noSuchTally(name)
	}
	return msg, err
}

// modify handles a subcommand that changes one tally.
func (a tallyAdmin) modify(what string, mk func(discord.SlashCommandInteractionData) tallyChange) handler.CommandHandler {
	return func(e *handler.CommandEvent) error {
		guildID := e.GuildID()
		if guildID == nil {
			return e.CreateMessage(errorMessage())
		}
		d := e.SlashCommandInteractionData()
		name := tallyName(d.String("tally"))
		msg, err := applyTallyChange(e.Ctx, a.st, *guildID, name, mk(d))
		if err != nil {
			return e.CreateMessage(failureReply(a.log, adminCmd+" tally "+what, guildID.String(), err))
		}
		a.logChange(what, *guildID, e.User().ID, name)
		return e.CreateMessage(reply(msg))
	}
}

func (a tallyAdmin) logChange(what string, guildID, userID snowflake.ID, name string) {
	a.log.Info("tally changed",
		slog.String("command", what),
		slog.String("tally", name),
		slog.String("guild_id", guildID.String()),
		slog.String("user_id", userID.String()),
	)
}

func (a tallyAdmin) create(e *handler.CommandEvent) error {
	guildID := e.GuildID()
	if guildID == nil {
		return e.CreateMessage(errorMessage())
	}
	d := e.SlashCommandInteractionData()
	msg, err := createTally(e.Ctx, a.st, *guildID, d.String("name"), d.String("words"), d.String("reaction"), d.String("match"), tallyTopicFrom(d))
	if err != nil {
		return e.CreateMessage(failureReply(a.log, adminCmd+" tally create", guildID.String(), err))
	}
	if d.String("topic") != "" {
		msg += topicNote(a.model.state(e.Ctx))
	}
	a.logChange("create", *guildID, e.User().ID, tallyName(d.String("name")))
	return e.CreateMessage(reply(msg))
}

// createTally builds a tally from the /cia-admin tally create options and stores it.
func createTally(ctx context.Context, st *store.Store, guildID snowflake.ID, name, words, reaction, matchMode string, topic tallyTopicInput) (string, error) {
	name = tallyName(name)
	mode, err := tallyMatchMode(matchMode)
	if err != nil {
		return "", err
	}
	if topic.given && len(topic.examples) == 0 {
		return "", errNoExamples()
	}
	if topic.threshold != 0 && len(topic.examples) == 0 {
		return "", userErrorf("A threshold needs a `topic`.")
	}
	var list []string
	if strings.TrimSpace(words) != "" || len(topic.examples) == 0 {
		if list, err = parseWordList(words); err != nil {
			return "", err
		}
	}
	if _, err := parseReaction(reaction); err != nil {
		return "", err
	}
	t := store.Tally{Name: name, Reaction: strings.TrimSpace(reaction), Topic: topic.examples, TopicThreshold: topic.threshold}
	for _, w := range list {
		t.Words = append(t.Words, store.Word{Text: w, Mode: mode})
	}
	if err := t.Validate(); err != nil {
		return "", rejected(err)
	}
	switch err := st.CreateTally(ctx, guildID, t); {
	case errors.Is(err, store.ErrExists):
		return "", userErrorf("There's already a tally called **%s**.", escapeMarkdown(name))
	case errors.Is(err, store.ErrTooManyTallies):
		return "", userErrorf("This server already has %d tallies, the most it can have. Delete one first.", store.MaxTallies)
	case err != nil:
		return "", err
	}
	return fmt.Sprintf("Created tally **%s**: messages %s get %s. `"+userCmd+" leaderboard tally:%s` shows the counts.",
		escapeMarkdown(name), tallyCriteria(t), t.Reaction, name), nil
}

func (a tallyAdmin) delete(e *handler.CommandEvent) error {
	return a.byName(e, "delete", func(ctx context.Context, guildID snowflake.ID, name string) (string, error) {
		if err := a.st.DeleteTally(ctx, guildID, name); err != nil {
			return "", err
		}
		return fmt.Sprintf("Deleted tally **%s** and its counts.", escapeMarkdown(name)), nil
	})
}

func (a tallyAdmin) reset(e *handler.CommandEvent) error {
	return a.byName(e, "reset", func(ctx context.Context, guildID snowflake.ID, name string) (string, error) {
		if err := a.st.ResetTally(ctx, guildID, name); err != nil {
			return "", err
		}
		return fmt.Sprintf("Cleared the counts of **%s**. Its words and reaction stay.", escapeMarkdown(name)), nil
	})
}

// byName handles a subcommand that acts on a whole tally by name.
func (a tallyAdmin) byName(e *handler.CommandEvent, what string, act func(context.Context, snowflake.ID, string) (string, error)) error {
	guildID := e.GuildID()
	if guildID == nil {
		return e.CreateMessage(errorMessage())
	}
	name := tallyName(e.SlashCommandInteractionData().String("tally"))
	msg, err := act(e.Ctx, *guildID, name)
	if errors.Is(err, store.ErrNotFound) {
		err = noSuchTally(name)
	}
	if err != nil {
		return e.CreateMessage(failureReply(a.log, adminCmd+" tally "+what, guildID.String(), err))
	}
	a.logChange(what, *guildID, e.User().ID, name)
	return e.CreateMessage(reply(msg))
}

func (a tallyAdmin) list(e *handler.CommandEvent) error {
	guildID := e.GuildID()
	if guildID == nil {
		return e.CreateMessage(errorMessage())
	}
	tallies, err := a.st.Tallies(e.Ctx, *guildID)
	if err != nil {
		return e.CreateMessage(failureReply(a.log, adminCmd+" tally list", guildID.String(), err))
	}
	return e.CreateMessage(talliesList(tallies))
}

// talliesList shows each tally with its reaction, words and options.
func talliesList(tallies []store.Tally) discord.MessageCreate {
	items := make([]string, len(tallies))
	plain := make([]string, len(tallies))
	for i, t := range tallies {
		var extra []string
		if len(t.Topic) > 0 {
			extra = append(extra, "topic "+topicSummary(t))
		}
		if t.SkipURLs {
			extra = append(extra, "skips messages with links")
		}
		if t.Cooldown > 0 {
			extra = append(extra, "cooldown "+formatDuration(t.Cooldown))
		}
		tail := ""
		if len(extra) > 0 {
			tail = " · " + strings.Join(extra, " · ")
		}
		items[i] = fmt.Sprintf("**%s** %s: %s%s", escapeMarkdown(t.Name), t.Reaction, wordsSummary(t.Words), tail)
		plain[i] = fmt.Sprintf("%s %s: %s%s", t.Name, t.Reaction, plainWords(t.Words), tail)
	}
	title := fmt.Sprintf("%d tallies", len(tallies))
	if len(tallies) == 1 {
		title = "1 tally"
	}
	return listMessage(title, items, plain, "No tallies yet. Create one with `"+adminCmd+" tally create`.", "tallies.txt")
}

// wordsSummary lists a tally's words for a reply, marking substring ones.
func wordsSummary(words []store.Word) string {
	parts := make([]string, len(words))
	for i, w := range words {
		parts[i] = "**" + escapeMarkdown(w.Text) + "**"
		if w.Mode == store.MatchSubstring {
			parts[i] += " (substring)"
		}
	}
	return strings.Join(parts, ", ")
}

// maxBriefWords is how many words a reply names before summing up the rest, so a reply about
// many long words stays under Discord's message limit.
const maxBriefWords = 10

// wordsBrief is wordsSummary for replies: at most maxBriefWords words, then "and n more".
func wordsBrief(words []store.Word) string {
	if len(words) <= maxBriefWords {
		return wordsSummary(words)
	}
	return fmt.Sprintf("%s and %d more", wordsSummary(words[:maxBriefWords]), len(words)-maxBriefWords)
}

func plainWords(words []store.Word) string {
	parts := make([]string, len(words))
	for i, w := range words {
		parts[i] = w.Text
		if w.Mode == store.MatchSubstring {
			parts[i] += " (substring)"
		}
	}
	return strings.Join(parts, ", ")
}

// tallyMatchMode reads the match option: word (the default) or substring.
func tallyMatchMode(s string) (store.MatchMode, error) {
	switch store.MatchMode(s) {
	case "", store.MatchWord:
		return "", nil
	case store.MatchSubstring:
		return store.MatchSubstring, nil
	}
	return "", userErrorf("Unknown match mode %q: use whole word or substring.", s)
}

// parseWordList splits a comma-separated words option. Each word is trimmed with inner
// whitespace collapsed; empty entries and repeats, in any case, are dropped.
func parseWordList(s string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	for _, w := range strings.Split(s, ",") {
		w = normalizeWord(w)
		if key := strings.ToLower(w); key != "" && !seen[key] {
			seen[key] = true
			out = append(out, w)
		}
	}
	if len(out) == 0 {
		return nil, userErrorf("Give at least one word (several are comma-separated).")
	}
	return out, nil
}

func addTallyWords(words, matchMode string) tallyChange {
	return func(t *store.Tally) (string, error) {
		mode, err := tallyMatchMode(matchMode)
		if err != nil {
			return "", err
		}
		list, err := parseWordList(words)
		if err != nil {
			return "", err
		}
		var added []store.Word
		var skipped []string
		for _, w := range list {
			if i := findWord(t.Words, w); i >= 0 {
				if name := "**" + escapeMarkdown(t.Words[i].Text) + "**"; !slices.Contains(skipped, name) {
					skipped = append(skipped, name)
				}
				continue
			}
			added = append(added, store.Word{Text: w, Mode: mode})
		}
		if len(added) == 0 {
			if len(skipped) == 1 {
				return "", userErrorf("%s is already a word of **%s**.", skipped[0], escapeMarkdown(t.Name))
			}
			return "", userErrorf("**%s** already has all of those words.", escapeMarkdown(t.Name))
		}
		t.Words = append(t.Words, added...)
		msg := fmt.Sprintf("Added %s to **%s**. It has %s.", wordsBrief(added), escapeMarkdown(t.Name), pluralCount(len(t.Words), "word"))
		if len(skipped) > 0 {
			names := strings.Join(skipped[:min(len(skipped), maxBriefWords)], ", ")
			if more := len(skipped) - maxBriefWords; more > 0 {
				names += fmt.Sprintf(" and %d more", more)
			}
			msg += " Already there: " + names + "."
		}
		return msg, nil
	}
}

func removeTallyWords(words string) tallyChange {
	return func(t *store.Tally) (string, error) {
		list, err := parseWordList(words)
		if err != nil {
			return "", err
		}
		var removed []store.Word
		for _, w := range list {
			i := findWord(t.Words, w)
			if i < 0 {
				return "", userErrorf("**%s** isn't a word of **%s**. `"+adminCmd+" tally list` shows them.", escapeMarkdown(w), escapeMarkdown(t.Name))
			}
			removed = append(removed, t.Words[i])
			t.Words = slices.Delete(t.Words, i, i+1)
		}
		if len(t.Words) == 0 && len(t.Topic) == 0 {
			return "", userErrorf("That would leave **%s** with no words. To get rid of it, use `"+adminCmd+" tally delete`.", escapeMarkdown(t.Name))
		}
		return fmt.Sprintf("Removed %s from **%s**. It has %s.", wordsBrief(removed), escapeMarkdown(t.Name), pluralCount(len(t.Words), "word")), nil
	}
}

func setTallyReaction(reaction string) tallyChange {
	return func(t *store.Tally) (string, error) {
		if _, err := parseReaction(reaction); err != nil {
			return "", err
		}
		t.Reaction = strings.TrimSpace(reaction)
		return fmt.Sprintf("**%s** now reacts with %s.", escapeMarkdown(t.Name), t.Reaction), nil
	}
}

func setTallyHeader(text string) tallyChange {
	return func(t *store.Tally) (string, error) {
		t.Header = strings.TrimSpace(text)
		if t.Header == "" {
			return fmt.Sprintf("Cleared the leaderboard header of **%s**.", escapeMarkdown(t.Name)), nil
		}
		return fmt.Sprintf("The leaderboard of **%s** now starts with: %s", escapeMarkdown(t.Name), t.Header), nil
	}
}

func setTallyCooldown(duration string) tallyChange {
	return func(t *store.Tally) (string, error) {
		d, err := parseCooldown(duration)
		if err != nil {
			return "", err
		}
		t.Cooldown = d
		if d == 0 {
			return fmt.Sprintf("**%s** has no cooldown: every matching message counts.", escapeMarkdown(t.Name)), nil
		}
		return fmt.Sprintf("**%s** now counts a user's message only if their last counted one was at least %s ago.",
			escapeMarkdown(t.Name), formatDuration(d)), nil
	}
}

func setTallySkipURLs(skip bool) tallyChange {
	return func(t *store.Tally) (string, error) {
		t.SkipURLs = skip
		if skip {
			return fmt.Sprintf("Messages with a link no longer count for **%s**.", escapeMarkdown(t.Name)), nil
		}
		return fmt.Sprintf("Messages with a link count for **%s** too.", escapeMarkdown(t.Name)), nil
	}
}

func leaderboardHandler(st *store.Store, log *slog.Logger) handler.CommandHandler {
	return func(e *handler.CommandEvent) error {
		guildID := e.GuildID()
		if guildID == nil {
			return e.CreateMessage(errorMessage())
		}
		name := tallyName(e.SlashCommandInteractionData().String("tally"))
		settings, err := st.Settings(e.Ctx, *guildID)
		if err == nil {
			// Check the name first: once the reply is deferred, errors show in the channel.
			_, err = st.Tally(e.Ctx, *guildID, name)
			if errors.Is(err, store.ErrNotFound) {
				err = noSuchTally(name)
			}
		}
		if err != nil {
			return e.CreateMessage(failureReply(log, userCmd+" leaderboard", guildID.String(), err))
		}
		if !excludesRoles(settings, store.FeatureTallies) {
			msg, err := leaderboard(e.Ctx, st, log, *guildID, name, nil)
			if err != nil {
				return e.CreateMessage(failureReply(log, userCmd+" leaderboard", guildID.String(), err))
			}
			return e.CreateMessage(msg)
		}
		// Looking up members' roles can take longer than Discord waits for a reply.
		if err := e.DeferCreateMessage(false); err != nil {
			return err
		}
		msg, err := leaderboard(e.Ctx, st, log, *guildID, name, func(ctx context.Context, id snowflake.ID) ([]snowflake.ID, error) {
			ctx, cancel := context.WithTimeout(ctx, oneLookupTime)
			defer cancel()
			member, err := e.Client().Rest.GetMember(*guildID, id, rest.WithCtx(ctx))
			if rest.IsJSONErrorCode(err, rest.JSONErrorCodeUnknownMember) {
				return nil, nil
			}
			if err != nil {
				return nil, err
			}
			return member.RoleIDs, nil
		})
		if err != nil {
			msg = failureReply(log, userCmd+" leaderboard", guildID.String(), err)
		}
		_, err = e.UpdateInteractionResponse(discord.MessageUpdate{Content: &msg.Content, AllowedMentions: noMentions()})
		return err
	}
}

// excludesRoles reports whether some role is excluded from a feature.
func excludesRoles(s store.Settings, f store.Feature) bool {
	return slices.ContainsFunc(s.Exclusions, func(e store.Exclusion) bool {
		return e.Role != 0 && slices.Contains(e.Features, f)
	})
}

// roleLookup finds a member's roles; someone who left the server has none.
type roleLookup func(context.Context, snowflake.ID) ([]snowflake.ID, error)

// extraLookups is how many places after the top ones are looked at when roles are excluded, so one
// leaderboard makes at most leaderboardSize+extraLookups requests (spec section 5.4).
const extraLookups = 20

// lookupTime bounds all of one leaderboard's lookups together, and oneLookupTime each of them, so one
// that hangs leaves time for the rest.
const (
	lookupTime    = 10 * time.Second
	oneLookupTime = 3 * time.Second
)

// leaderboard loads and renders a tally's leaderboard, leaving out users excluded from tallies.
// lookup may be nil when no role is excluded. Someone whose roles can't be found stays on it.
func leaderboard(ctx context.Context, st *store.Store, log *slog.Logger, guildID snowflake.ID, name string, lookup roleLookup) (discord.MessageCreate, error) {
	t, err := st.Tally(ctx, guildID, name)
	if errors.Is(err, store.ErrNotFound) {
		return discord.MessageCreate{}, noSuchTally(name)
	}
	if err != nil {
		return discord.MessageCreate{}, err
	}
	settings, err := st.Settings(ctx, guildID)
	if err != nil {
		return discord.MessageCreate{}, err
	}
	limit := leaderboardSize
	for _, x := range settings.Exclusions {
		if x.User != 0 && slices.Contains(x.Features, store.FeatureTallies) {
			limit++
		}
	}
	byRole := lookup != nil && excludesRoles(settings, store.FeatureTallies)
	if byRole {
		limit += extraLookups
	}
	entries, err := st.Leaderboard(ctx, guildID, name, limit)
	if err != nil {
		return discord.MessageCreate{}, err
	}
	filtered := entries[:0]
	lookedUp, failed := 0, 0
	var firstErr error
	lookupCtx, cancel := context.WithTimeout(ctx, lookupTime)
	defer cancel()
	for _, entry := range entries {
		if settings.Excludes(entry.UserID, nil, store.FeatureTallies) {
			continue
		}
		if byRole {
			if lookedUp == leaderboardSize+extraLookups {
				break
			}
			lookedUp++
			roles, err := lookup(lookupCtx, entry.UserID)
			if err != nil {
				failed++
				firstErr = cmp.Or(firstErr, err)
			} else if settings.Excludes(entry.UserID, roles, store.FeatureTallies) {
				continue
			}
		}
		filtered = append(filtered, entry)
		if len(filtered) == leaderboardSize {
			break
		}
	}
	if failed > 0 {
		log.Warn("leaderboard: couldn't look up everyone's roles, showing them anyway",
			slog.String("guild_id", guildID.String()), slog.Int("people", failed), slog.Any("first_err", safeErr(firstErr)))
	}
	return leaderboardMessage(t, filtered), nil
}

// leaderboardMessage shows a tally's top users under its header, as written (or "<name> leaderboard"
// when it has none). Unlike other replies it is visible to the whole channel, since it's there to be
// shown off. Users appear as mentions, which show their names, but nobody is pinged.
func leaderboardMessage(t store.Tally, entries []store.LeaderboardEntry) discord.MessageCreate {
	var b strings.Builder
	if t.Header != "" {
		b.WriteString(t.Header)
	} else {
		b.WriteString(escapeMarkdown(t.Name) + " leaderboard")
	}
	if len(entries) == 0 {
		b.WriteString("\nNobody yet.")
	}
	for i, e := range entries {
		fmt.Fprintf(&b, "\n%d. <@%s> · %d", i+1, e.UserID, e.Count)
	}
	return discord.MessageCreate{
		Content:         b.String(),
		AllowedMentions: noMentions(),
	}
}

// tallyAutocomplete suggests the server's tally names that contain what was typed so far.
func tallyAutocomplete(st *store.Store, log *slog.Logger) handler.AutocompleteHandler {
	return func(e *handler.AutocompleteEvent) error {
		guildID := e.GuildID()
		if guildID == nil {
			return e.AutocompleteResult(nil)
		}
		tallies, err := st.Tallies(e.Ctx, *guildID)
		if err != nil {
			log.Error("tally autocomplete", slog.String("guild_id", guildID.String()), slog.Any("err", err))
			return e.AutocompleteResult(nil)
		}
		return e.AutocompleteResult(tallyChoices(tallies, e.Data.String("tally")))
	}
}

// tallyChoices are the autocomplete choices for typed: tally names containing it, in name
// order, at most maxAutocompleteChoices.
func tallyChoices(tallies []store.Tally, typed string) []discord.AutocompleteChoice {
	typed = tallyName(typed)
	choices := []discord.AutocompleteChoice{}
	for _, t := range tallies {
		if len(choices) == maxAutocompleteChoices {
			break
		}
		if strings.Contains(t.Name, typed) {
			choices = append(choices, discord.AutocompleteChoiceString{Name: t.Name, Value: t.Name})
		}
	}
	return choices
}
