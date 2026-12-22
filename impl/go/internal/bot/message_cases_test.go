package bot

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/disgoorg/snowflake/v2"

	"github.com/nullposters/ciabot/impl/go/internal/match"
	"github.com/nullposters/ciabot/impl/go/internal/redact"
	"github.com/nullposters/ciabot/impl/go/internal/store"
)

type fixtureDraws struct {
	t     *testing.T
	draws []int
}

func (r *fixtureDraws) IntN(limit int) int {
	r.t.Helper()
	if len(r.draws) == 0 {
		r.t.Fatalf("unexpected IntN(%d)", limit)
	}
	draw := r.draws[0]
	r.draws = r.draws[1:]
	if draw < 0 || draw >= limit {
		r.t.Fatalf("draw %d outside IntN(%d)", draw, limit)
	}
	return draw
}

func TestSharedPersonReactionCases(t *testing.T) {
	var file struct {
		Version int
		Cases   []struct {
			Name    string
			Rules   []store.ReactionRule
			Tallies []string
			Author  snowflake.ID
			Draws   []int
			Want    []string
		}
		Invalid []struct {
			Name  string
			Rules []store.ReactionRule
		}
	}
	readCases(t, "../../../../spec/cases/reactions.json", &file)
	for _, c := range file.Cases {
		t.Run(c.Name, func(t *testing.T) {
			s := store.DefaultSettings()
			s.Reactions = c.Rules
			if err := s.Validate(); err != nil {
				t.Fatal(err)
			}
			m := message("a message")
			m.Author.ID = c.Author
			in := incoming{GuildID: testGuild, Message: m, settings: &s, spelled: new(bool)}
			for _, tally := range c.Tallies {
				parts, err := parseReaction(tally)
				if err != nil {
					t.Fatal(err)
				}
				claimSpelled(in, parts)
			}
			api := newTallyHarness().api
			rng := &fixtureDraws{t: t, draws: c.Draws}
			personalReactions(api, rng, slog.New(slog.DiscardHandler))(context.Background(), in, outcome{})
			var want []string
			for _, reaction := range c.Want {
				parts, err := parseReaction(reaction)
				if err != nil {
					t.Fatal(err)
				}
				for _, part := range parts {
					want = append(want, apiEmoji(part))
				}
			}
			var got []string
			for _, r := range api.got {
				got = append(got, r.Emoji)
			}
			if !slices.Equal(got, want) || len(rng.draws) != 0 {
				t.Errorf("got %v; want %v; %d draws left", got, want, len(rng.draws))
			}
		})
	}
	for _, c := range file.Invalid {
		t.Run(c.Name, func(t *testing.T) {
			s := store.DefaultSettings()
			s.Reactions = c.Rules
			if err := s.Validate(); err == nil {
				for _, r := range c.Rules {
					if _, err := parseReaction(r.Reaction); err != nil {
						return
					}
				}
				t.Error("invalid reactions accepted")
			}
		})
	}
}

func TestSharedExclusionCases(t *testing.T) {
	var file struct {
		Version int
		Cases   []struct {
			Name       string
			Exclusions []store.Exclusion
			Author     snowflake.ID
			Roles      []snowflake.ID
			Want       []store.Feature
		}
		Invalid []struct {
			Name       string
			Exclusions []store.Exclusion
		}
		Valid []struct {
			Name       string
			Exclusions []store.Exclusion
		}
	}
	readCases(t, "../../../../spec/cases/exclusions.json", &file)
	for _, c := range file.Cases {
		t.Run(c.Name, func(t *testing.T) {
			s := store.DefaultSettings()
			s.Exclusions = c.Exclusions
			var got []store.Feature
			for _, f := range store.Features() {
				if s.Excludes(c.Author, c.Roles, f) {
					got = append(got, f)
				}
			}
			slices.Sort(got)
			slices.Sort(c.Want)
			if !slices.Equal(got, c.Want) {
				t.Errorf("got %v, want %v", got, c.Want)
			}
		})
	}
	for _, c := range file.Invalid {
		t.Run(c.Name, func(t *testing.T) {
			s := store.DefaultSettings()
			s.Exclusions = c.Exclusions
			if err := s.Validate(); err == nil {
				t.Error("invalid exclusion accepted")
			}
		})
	}
	for _, c := range file.Valid {
		t.Run(c.Name, func(t *testing.T) {
			s := store.DefaultSettings()
			s.Exclusions = c.Exclusions
			if err := s.Validate(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestSharedBulkWordCases(t *testing.T) {
	var file struct {
		Version  int
		MaxWords int `json:"max_words"`
		Cases    []struct {
			Name, Input, Match string
			Fill               int
			Words              []store.Word
			Want               struct {
				Words                       []store.Word
				Added, Cut, Count, Repeated int
				AlreadyListed               int `json:"already_listed"`
				TooLong                     int `json:"too_long"`
				Last                        *string
			}
		}
	}
	readCases(t, "../../../../spec/cases/bulk_words.json", &file)
	if file.MaxWords != store.MaxWords {
		t.Fatal("different spec and store limits")
	}
	for _, c := range file.Cases {
		t.Run(c.Name, func(t *testing.T) {
			s := store.DefaultSettings()
			s.Words = append(s.Words, c.Words...)
			for i := range c.Fill {
				s.Words = append(s.Words, store.Word{Text: fmt.Sprintf("w%d", i+1)})
			}
			before := len(s.Words)
			msg, err := addBulkWords(c.Input, c.Match)(&s)
			if err != nil {
				t.Fatal(err)
			}
			if len(s.Words)-before != c.Want.Added {
				t.Errorf("%d added, want %d", len(s.Words)-before, c.Want.Added)
			}
			if c.Want.Words != nil && !slices.Equal(s.Words, c.Want.Words) {
				t.Errorf("%v, want %v", s.Words, c.Want.Words)
			}
			if c.Want.Count > 0 && len(s.Words) != c.Want.Count {
				t.Errorf("got %d words, want %d", len(s.Words), c.Want.Count)
			}
			if c.Want.Last != nil && !strings.Contains(msg, "**"+*c.Want.Last+"**") {
				t.Errorf("missing last word: %s", msg)
			}
			if c.Want.Cut > 0 && !strings.Contains(msg, fmt.Sprintf("%d cut off", c.Want.Cut)) {
				t.Errorf("missing cutoff: %s", msg)
			}
		})
	}
	t.Run("never take a partial phrase past the length cap", func(t *testing.T) {
		s := store.DefaultSettings()
		input := "first," + strings.Repeat(" ", maxBulkInput-9) + "partial"
		msg, err := addBulkWords(input, "word")(&s)
		if err != nil || len(s.Words) != 1 || s.Words[0].Text != "first" || !strings.Contains(msg, "1 cut off") {
			t.Fatalf("words %v, reply %q, error %v", s.Words, msg, err)
		}
	})
}

func TestSharedTopicTextAndKeywordCases(t *testing.T) {
	var file struct {
		Version          int
		Stopwords        []string
		DefaultThreshold int `json:"default_threshold"`
		Plain            []struct {
			Name, Text, Want string
			Scored           bool
		} `json:"plain_text"`
		Candidates []struct {
			Name, Text string
			Want       []struct {
				Key   string
				Spans []string
			}
		}
		KeywordRedact []struct {
			Name, Text      string
			Styles, Ranking []string
			Draws           []int
			Chances         *struct {
				Random int
				Word   int `json:"random_word"`
			}
			Want *string
		} `json:"keyword_redact"`
	}
	// Decode just the sections exercised here.
	readTopicCases(t, &file)
	if file.DefaultThreshold != store.DefaultTopicThreshold {
		t.Errorf("default threshold is %d, want %d", store.DefaultTopicThreshold, file.DefaultThreshold)
	}
	for _, c := range file.Plain {
		t.Run(c.Name, func(t *testing.T) {
			spans, plain := textForTopics(c.Text)
			if plain != c.Want || (len(spans) >= 2) != c.Scored {
				t.Errorf("%q, %d spans; want %q, scored %t", plain, len(spans), c.Want, c.Scored)
			}
		})
	}
	for _, c := range file.Candidates {
		t.Run(c.Name, func(t *testing.T) {
			spans, _ := textForTopics(c.Text)
			got := keywords(c.Text, spans)
			if len(got) != len(c.Want) {
				t.Fatalf("%v; want %v", got, c.Want)
			}
			for i, k := range got {
				var textSpans []string
				for _, s := range k.spans {
					textSpans = append(textSpans, c.Text[s.Start:s.End])
				}
				if k.key != c.Want[i].Key || !slices.Equal(textSpans, c.Want[i].Spans) {
					t.Errorf("%q %q; want %v", k.key, textSpans, c.Want[i])
				}
			}
		})
	}
	for _, c := range file.KeywordRedact {
		t.Run(c.Name, func(t *testing.T) {
			spans, _ := textForTopics(c.Text)
			candidates := keywords(c.Text, spans)
			var ranked [][]match.Match
			for _, key := range c.Ranking {
				for _, k := range candidates {
					if k.key == key {
						ranked = append(ranked, k.spans)
						break
					}
				}
			}
			s := store.DefaultSettings()
			if c.Chances != nil {
				s.RandomChance, s.RandomWordChance = c.Chances.Random, c.Chances.Word
			}
			rng := &fixtureDraws{t: t, draws: c.Draws}
			result := redact.Random(c.Text, s.RandomChance, s.RandomWordChance, c.Styles, rng, func() [][]match.Match { return ranked })
			want := c.Text
			if c.Want != nil {
				want = *c.Want
			}
			if result.Text != want || len(rng.draws) != 0 {
				t.Errorf("%q want %q; %d draws left", result.Text, want, len(rng.draws))
			}
		})
	}
}

func readTopicCases(t *testing.T, file any) {
	t.Helper()
	data, err := os.ReadFile("../../../../spec/cases/topics.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, file); err != nil {
		t.Fatal(err)
	}
}
