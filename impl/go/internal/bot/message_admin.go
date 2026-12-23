package bot

import (
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/handler"
	"github.com/disgoorg/snowflake/v2"

	"github.com/nullposters/ciabot/impl/go/internal/store"
)

const maxBulkInput = 6000

func choice(name, desc string, values ...string) discord.ApplicationCommandOptionString {
	o := discord.ApplicationCommandOptionString{Name: name, Description: desc}
	for _, v := range values {
		o.Choices = append(o.Choices, discord.ApplicationCommandOptionChoiceString{Name: v, Value: v})
	}
	return o
}

func requiredChoice(name, desc string, values ...string) discord.ApplicationCommandOptionString {
	o := choice(name, desc, values...)
	o.Required = true
	return o
}

func addBulkWords(input, mode string) settingsChange {
	return func(s *store.Settings) (string, error) {
		matchMode, err := tallyMatchMode(mode)
		if err != nil {
			return "", err
		}
		lengthCut, limitCut, long, repeated, existing, added := 0, 0, 0, 0, 0, 0
		var last string
		var seen []store.Word
		offset := 0
		for raw := range strings.SplitSeq(input, ",") {
			offset += utf8.RuneCountInString(raw)
			word := normalizeWord(raw)
			switch {
			case word == "":
			case offset > maxBulkInput:
				lengthCut++
			case utf8.RuneCountInString(word) > store.MaxWordLen:
				long++
			case findWord(seen, word) >= 0:
				repeated++
			default:
				entry := store.Word{Text: word, Mode: matchMode}
				seen = append(seen, entry)
				switch {
				case findWord(s.Words, word) >= 0:
					existing++
				case len(s.Words) >= store.MaxWords:
					limitCut++
				default:
					s.Words = append(s.Words, entry)
					last = word
					added++
				}
			}
			offset++
		}
		if len(seen)+lengthCut+long == 0 {
			return "", userErrorf("Give at least one word (several are comma-separated).")
		}
		how := "whole word"
		if matchMode == store.MatchSubstring {
			how = "substring"
		}
		msg := fmt.Sprintf("Added %d trigger words (%s). The list has %d.", added, how, len(s.Words))
		if last != "" {
			msg += fmt.Sprintf(" Last word added: **%s**.", escapeMarkdown(last))
		}
		if lengthCut > 0 {
			msg += fmt.Sprintf(" %d cut off by the %d-character input limit.", lengthCut, maxBulkInput)
		}
		if limitCut > 0 {
			msg += fmt.Sprintf(" %d cut off by the %d-word limit.", limitCut, store.MaxWords)
		}
		if long+repeated+existing > 0 {
			msg += fmt.Sprintf(" Skipped: %d too long, %d repeated, %d already listed.", long, repeated, existing)
		}
		return msg, nil
	}
}

// scopeReply says where the bot works with the current channel list and scope.
func scopeReply(s store.Settings) string {
	what := "redaction only: tallies, embed fixes and reactions work in every channel"
	if s.ChannelsCover == "everything" {
		what = "everything the bot does"
	}
	return "The channel list now covers " + what + ". " + channelSummary(s)
}

func ruleSub(name, desc string, opts ...discord.ApplicationCommandOption) discord.ApplicationCommandOptionSubCommand {
	return discord.ApplicationCommandOptionSubCommand{Name: name, Description: desc, Options: opts}
}

func reactionOptions() discord.ApplicationCommandOptionSubCommandGroup {
	user := discord.ApplicationCommandOptionUser{Name: "user", Description: "The person to react to", Required: true}
	reaction := discord.ApplicationCommandOptionString{Name: "reaction", Description: "An emoji or a word spelled with letter emoji", Required: true}
	optionalReaction := reaction
	optionalReaction.Required = false
	optionalReaction.Description = "Omit to remove all the user's reaction rules"
	return discord.ApplicationCommandOptionSubCommandGroup{Name: "reactions", Description: "Reactions to people", Options: []discord.ApplicationCommandOptionSubCommand{
		ruleSub("add", "Add a reaction or change its chance", user, reaction, discord.ApplicationCommandOptionInt{Name: "chance", Description: "Chance in percent (default 100)", MinValue: ptr(1), MaxValue: ptr(100)}),
		ruleSub("remove", "Remove a reaction rule", user, optionalReaction),
		ruleSub("list", "List reactions to people"),
	}}
}

func exclusionOptions() discord.ApplicationCommandOptionSubCommandGroup {
	who := discord.ApplicationCommandOptionMentionable{Name: "who", Description: "A user or role", Required: true}
	features := discord.ApplicationCommandOptionString{Name: "features", Description: "Comma-separated: redaction, tallies, embeds, reactions, dossiers, or everything"}
	return discord.ApplicationCommandOptionSubCommandGroup{Name: "exclude", Description: "Leave users or roles out of features", Options: []discord.ApplicationCommandOptionSubCommand{
		ruleSub("add", "Exclude a user or role", who, features),
		ruleSub("remove", "Restore features for a user or role", who, features),
		ruleSub("list", "List exclusions"),
	}}
}

func (a admin) messageRuleRoutes(r handler.Router) {
	for _, action := range []string{"add", "remove"} {
		r.Command("/reactions/"+action, a.mutate("reactions "+action, func(d discord.SlashCommandInteractionData, _ time.Time) settingsChange {
			return func(s *store.Settings) (string, error) {
				reaction := strings.TrimSpace(d.String("reaction"))
				if reaction != "" || action == "add" {
					if _, err := parseReaction(reaction); err != nil {
						return "", err
					}
				}
				user := d.Snowflake("user")
				i := slices.IndexFunc(s.Reactions, func(rule store.ReactionRule) bool { return rule.User == user && rule.Reaction == reaction })
				if action == "remove" {
					before := len(s.Reactions)
					s.Reactions = slices.DeleteFunc(s.Reactions, func(rule store.ReactionRule) bool {
						return rule.User == user && (reaction == "" || reaction == rule.Reaction)
					})
					removed := before - len(s.Reactions)
					if removed == 0 {
						return "", userErrorf("That reaction rule doesn't exist.")
					}
					return fmt.Sprintf("Removed %s for <@%s>.", pluralCount(removed, "reaction rule"), user), nil
				}
				chance := 100
				if v, ok := d.OptInt("chance"); ok {
					chance = v
				}
				rule := store.ReactionRule{User: user, Reaction: reaction, Chance: chance}
				if i < 0 {
					s.Reactions = append(s.Reactions, rule)
				} else {
					previous := s.Reactions[i].Chance
					s.Reactions[i] = rule
					return fmt.Sprintf("<@%s> %s: %d%% → %d%%", user, reaction, previous, chance), nil
				}
				return fmt.Sprintf("Reacting to <@%s> with %s, %d%% of the time.", user, reaction, chance), nil
			}
		}))
		r.Command("/exclude/"+action, func(e *handler.CommandEvent) error {
			guild := e.GuildID()
			if guild == nil {
				return e.CreateMessage(errorMessage())
			}
			d := e.SlashCommandInteractionData()
			who, _ := d.OptMentionable("who")
			target, err := exclusionFor(who, *guild)
			if err != nil {
				return e.CreateMessage(failureReply(a.log, adminCmd+" exclude "+action, guild.String(), err))
			}
			msg, err := applyChange(e.Ctx, a.st, *guild, changeExclusion(target, action == "add", d.String("features")))
			if err != nil {
				return e.CreateMessage(failureReply(a.log, adminCmd+" exclude "+action, guild.String(), err))
			}
			return e.CreateMessage(reply(msg))
		})
	}
	r.Command("/reactions/list", a.view("reactions list", func(s store.Settings) discord.MessageCreate {
		var lines []string
		for _, rule := range s.Reactions {
			lines = append(lines, fmt.Sprintf("<@%s> %s (%d%%)", rule.User, rule.Reaction, rule.Chance))
		}
		return ruleList("Reactions to people", "reactions.txt", lines)
	}))
	r.Command("/exclude/list", a.view("exclude list", func(s store.Settings) discord.MessageCreate {
		var lines []string
		for _, e := range s.Exclusions {
			lines = append(lines, exclusionTarget(e)+" "+featureNames(e.Features))
		}
		return ruleList("Exclusions", "exclusions.txt", lines)
	}))
}

// exclusionFor is the entry for the user or role a mod picked, without features yet.
func exclusionFor(who any, guild snowflake.ID) (store.Exclusion, error) {
	switch v := who.(type) {
	case discord.User:
		return store.Exclusion{User: v.ID}, nil
	case discord.ResolvedMember:
		return store.Exclusion{User: v.User.ID}, nil
	case discord.Role:
		if v.ID == guild {
			return store.Exclusion{}, userErrorf("The server's @everyone role can't be excluded.")
		}
		return store.Exclusion{Role: v.ID}, nil
	}
	return store.Exclusion{}, userErrorf("Pick a user or a role.")
}

// exclusionTarget is the entry's user or role as a mention.
func exclusionTarget(e store.Exclusion) string {
	if e.Role != 0 {
		return fmt.Sprintf("<@&%s>", e.Role)
	}
	return fmt.Sprintf("<@%s>", e.User)
}

// changeExclusion adds features to the target's entry, or takes them off it.
func changeExclusion(target store.Exclusion, add bool, input string) settingsChange {
	return func(s *store.Settings) (string, error) {
		features, err := parseExclusionFeatures(input)
		if err != nil {
			return "", err
		}
		i := slices.IndexFunc(s.Exclusions, func(v store.Exclusion) bool { return v.User == target.User && v.Role == target.Role })
		if i >= 0 {
			target.Features = slices.Clone(s.Exclusions[i].Features)
		}
		had := len(target.Features)
		if add {
			for _, f := range features {
				if !slices.Contains(target.Features, f) {
					target.Features = append(target.Features, f)
				}
			}
			if len(target.Features) == had {
				return "", userErrorf("%s is already left out of %s.", exclusionTarget(target), featureNames(features))
			}
		} else {
			target.Features = slices.DeleteFunc(target.Features, func(f store.Feature) bool { return slices.Contains(features, f) })
			if len(target.Features) == had {
				return "", userErrorf("%s isn't left out of %s.", exclusionTarget(target), featureNames(features))
			}
		}
		target.Features = sortedFeatures(target.Features)
		switch {
		case i < 0:
			s.Exclusions = append(s.Exclusions, target)
		case len(target.Features) == 0:
			s.Exclusions = slices.Delete(s.Exclusions, i, i+1)
		default:
			s.Exclusions[i] = target
		}
		if len(target.Features) == 0 {
			return exclusionTarget(target) + " is no longer left out of anything.", nil
		}
		return exclusionTarget(target) + " is now left out of: " + featureNames(target.Features) + ".", nil
	}
}

func parseExclusionFeatures(input string) ([]store.Feature, error) {
	input = strings.ToLower(strings.TrimSpace(input))
	if input == "" || input == "everything" {
		return store.Features(), nil
	}
	var out []store.Feature
	for item := range strings.SplitSeq(input, ",") {
		f := store.Feature(strings.TrimSpace(item))
		if !slices.Contains(store.Features(), f) {
			return nil, userErrorf("Unknown feature %q.", f)
		}
		if !slices.Contains(out, f) {
			out = append(out, f)
		}
	}
	return out, nil
}

// featureNames lists features, or says everything when it's all of them.
func featureNames(features []store.Feature) string {
	if len(features) == len(store.Features()) {
		return "everything"
	}
	var names []string
	for _, f := range features {
		names = append(names, string(f))
	}
	return strings.Join(names, ", ")
}

func ruleList(title, filename string, lines []string) discord.MessageCreate {
	if len(lines) == 0 {
		return reply("No " + strings.ToLower(title) + " configured.")
	}
	content := strings.Join(lines, "\n")
	msg := reply("**" + title + "**\n" + content)
	if utf8.RuneCountInString(msg.Content) > maxReplyLen {
		msg = reply("**" + title + "** (attached)")
		msg.Files = []*discord.File{{Name: filename, Reader: strings.NewReader(content)}}
	}
	return msg
}
