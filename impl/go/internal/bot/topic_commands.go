package bot

import (
	"cmp"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/handler"

	"github.com/nullposters/ciabot/impl/go/internal/dossiertopics"
	"github.com/nullposters/ciabot/impl/go/internal/match"
	"github.com/nullposters/ciabot/impl/go/internal/store"
)

// tallyTopicInput is the topic options of tally create.
type tallyTopicInput struct {
	examples  []string
	threshold int
	// given is whether there was a topic option, even one without any example in it.
	given bool
}

// errNoExamples refuses a topic without any example in it.
func errNoExamples() error {
	return userErrorf("Give at least one topic example (several are comma-separated).")
}

func tallyTopicFrom(d discord.SlashCommandInteractionData) tallyTopicInput {
	threshold, _ := d.OptInt("threshold")
	topic, given := d.OptString("topic")
	return tallyTopicInput{examples: topicExamples(topic), threshold: threshold, given: given}
}

func topicExamples(text string) []string {
	var out []string
	for raw := range strings.SplitSeq(text, ",") {
		if example := normalizeWord(raw); example != "" && !slices.Contains(out, example) {
			out = append(out, example)
		}
	}
	return out
}

// setTallyTopic changes a tally's topic, its threshold or both; with neither it removes the topic.
// state is the topic model's, for the reply.
func setTallyTopic(d discord.SlashCommandInteractionData, state string) tallyChange {
	examples, provided := d.OptString("examples")
	threshold, set := d.OptInt("threshold")
	return changeTopic(examples, provided, threshold, set, state)
}

func changeTopic(examples string, provided bool, threshold int, set bool, state string) tallyChange {
	return func(t *store.Tally) (string, error) {
		name := escapeMarkdown(t.Name)
		if !provided && !set {
			switch {
			case len(t.Topic) == 0:
				return "", userErrorf("**%s** has no topic.", name)
			case len(t.Words) == 0:
				return "", userErrorf("**%s** has no words, so it needs its topic. To get rid of it, use `"+adminCmd+" tally delete`.", name)
			}
			t.Topic = nil
			return fmt.Sprintf("Removed the topic of **%s**. It counts by its words.", name), nil
		}
		if provided {
			t.Topic = topicExamples(examples)
			if len(t.Topic) == 0 {
				return "", errNoExamples()
			}
		}
		if set {
			if len(t.Topic) == 0 {
				return "", userErrorf("**%s** has no topic yet: give `examples` too.", name)
			}
			t.TopicThreshold = threshold
		}
		return fmt.Sprintf("**%s** now counts messages about %s.%s", name, topicBrief(*t), topicNote(state)), nil
	}
}

// maxBriefTopic is how many characters of examples a confirmation shows, more or less: the rest of
// the reply has to fit in a message too. /cia-admin tally list shows them all.
const maxBriefTopic = 300

// topicSummary is a tally's whole topic, for the list of tallies.
func topicSummary(t store.Tally) string {
	return topicText(t, escapeMarkdown(strings.Join(t.Topic, ", ")))
}

// topicBrief is topicSummary short enough for a confirmation.
func topicBrief(t store.Tally) string {
	shown, n := escapeMarkdown(t.Topic[0]), 1
	for ; n < len(t.Topic); n++ {
		next := shown + ", " + escapeMarkdown(t.Topic[n])
		if utf8.RuneCountInString(next) > maxBriefTopic {
			return topicText(t, fmt.Sprintf("%s and %d more", shown, len(t.Topic)-n))
		}
		shown = next
	}
	return topicText(t, shown)
}

func topicText(t store.Tally, examples string) string {
	return fmt.Sprintf("%s (threshold %d%%)", examples, cmp.Or(t.TopicThreshold, store.DefaultTopicThreshold))
}

// topicNote warns that topics don't count while the model isn't ready.
func topicNote(state string) string {
	if state == "ready" {
		return ""
	}
	return " The topic model is " + state + ", so only words count until it's ready."
}

// tallyCriteria is what a tally counts, for a reply.
func tallyCriteria(t store.Tally) string {
	var parts []string
	if len(t.Words) > 0 {
		parts = append(parts, "with "+wordsBrief(t.Words))
	}
	if len(t.Topic) > 0 {
		parts = append(parts, "about "+topicBrief(t))
	}
	return strings.Join(parts, " or ")
}

// testTopicHandler shows a message's key words and its score on each topic (spec section 6.2).
func testTopicHandler(st *store.Store, log *slog.Logger, model *topicModel) handler.CommandHandler {
	return func(e *handler.CommandEvent) error {
		guild := e.GuildID()
		if guild == nil {
			return e.CreateMessage(errorMessage())
		}
		if err := e.DeferCreateMessage(true); err != nil {
			return err
		}
		respond := func(msg discord.MessageCreate) error {
			_, err := e.UpdateInteractionResponse(discord.MessageUpdate{Content: &msg.Content, AllowedMentions: noMentions()})
			return err
		}
		if state := model.state(e.Ctx); state != "ready" {
			return respond(reply("The topic model is " + state + ", so there's nothing to test."))
		}
		tallies, err := st.Tallies(e.Ctx, *guild)
		if err != nil {
			return respond(failureReply(log, adminCmd+" tally test", guild.String(), err))
		}
		text := e.SlashCommandInteractionData().String("text")
		spans, plain := textForTopics(text)
		candidates := keywords(text, spans)
		keys := make([]string, len(candidates))
		for i, c := range candidates {
			keys[i] = c.key
		}
		var topics []dossiertopics.Topic
		var scored []store.Tally
		var skipURLs []bool
		if len(spans) >= 2 {
			for _, t := range tallies {
				if len(t.Topic) > 0 {
					topics = append(topics, dossiertopics.Topic{Name: t.Name, Examples: t.Topic})
					scored = append(scored, t)
					skipURLs = append(skipURLs, t.SkipURLs && match.HasURL(text))
				}
			}
		}
		if len(keys) == 0 && len(topics) == 0 {
			if len(spans) < 2 {
				return respond(reply("**Keywords:** none\nThe message is too short to score topics."))
			}
			return respond(reply("**Keywords:** none\nNo tally here has a topic."))
		}
		result, ok := model.analyze(e.Ctx, plain, topics, keys)
		if !ok {
			return respond(reply("Topic analysis is busy or unavailable."))
		}
		var lines []string
		if len(result.Rank) > 0 {
			var ranked []string
			for _, i := range result.Rank[:min(5, len(result.Rank))] {
				span := candidates[i].spans[0]
				ranked = append(ranked, escapeMarkdown(text[span.Start:span.End]))
			}
			lines = append(lines, "**Keywords:** "+strings.Join(ranked, ", "))
		} else {
			lines = append(lines, "**Keywords:** none")
		}
		if len(spans) < 2 {
			lines = append(lines, "The message is too short to score topics.")
		}
		order := make([]int, len(topics))
		for i := range order {
			order[i] = i
		}
		slices.SortStableFunc(order, func(a, b int) int { return cmp.Compare(result.Scores[b], result.Scores[a]) })
		for _, i := range order {
			score := 100 * result.Scores[i]
			counts := "doesn't count"
			if topicCounts(result.Scores[i], scored[i]) && !skipURLs[i] {
				counts = "counts"
			}
			lines = append(lines, fmt.Sprintf("**%s:** %.0f%% · %s · threshold %d%%", escapeMarkdown(topics[i].Name), math.Round(score), counts, cmp.Or(scored[i].TopicThreshold, store.DefaultTopicThreshold)))
		}
		return respond(reply(strings.Join(lines, "\n")))
	}
}
