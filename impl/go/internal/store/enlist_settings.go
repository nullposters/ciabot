package store

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/disgoorg/snowflake/v2"
)

// The settings of the spec's opt-in dossiers (spec section 10). They are kept in every mode, so
// settings files and sync carry them between bots; only a bot in enlist mode acts on them.

// Limits of the dossier settings (spec section 2.2).
const (
	MaxInterests        = 20
	MaxInterestLen      = 40
	MaxInterestExamples = 8
	MaxInterestExample  = 100
	MaxDossierChannels  = 50
)

// Interest is what a message can be about, with the examples it is compared to.
type Interest struct {
	Name     string
	Examples []string
}

// InterestExamples are the examples of one of the server's own interests.
type InterestExamples struct {
	Interest string   `json:"interest"`
	Examples []string `json:"examples"`
}

// InterestReaction is the reaction messages about an interest get.
type InterestReaction struct {
	Interest string `json:"interest"`
	Reaction string `json:"reaction"`
}

// BuiltInInterests returns the interests every server has, in order (spec section 10.3).
func BuiltInInterests() []Interest {
	return []Interest{
		{"gaming", []string{"video games", "playing games", "gaming", "boss fight"}},
		{"music", []string{"music", "songs and albums", "concerts"}},
		{"movies and TV", []string{"movies", "tv shows", "watching a series"}},
		{"anime", []string{"anime", "manga"}},
		{"books", []string{"books", "reading a novel"}},
		{"food", []string{"food", "eating", "restaurants", "pasta and pizza"}},
		{"cooking", []string{"cooking", "recipes", "baking", "made dinner from scratch"}},
		{"sports", []string{"sports", "football match", "basketball game"}},
		{"fitness", []string{"working out", "gym", "running"}},
		{"programming", []string{"programming", "code", "software bugs"}},
		{"tech", []string{"computers", "phones and gadgets", "technology", "internet and vpn"}},
		{"AI", []string{"artificial intelligence", "chatbots", "machine learning"}},
		{"crypto", []string{"crypto", "bitcoin", "blockchain"}},
		{"money", []string{"money", "stocks and investing", "prices"}},
		{"work", []string{"work", "my job", "boss and coworkers"}},
		{"school", []string{"school", "homework", "exams"}},
		{"politics", []string{"politics", "elections", "government", "senate passed a bill"}},
		{"news", []string{"news", "current events"}},
		{"science", []string{"science", "physics", "biology"}},
		{"space", []string{"space", "rockets", "planets"}},
		{"conspiracy theories", []string{"conspiracy theories", "cover-up", "aliens"}},
		{"weather", []string{"weather", "rain", "forecast"}},
		{"travel", []string{"travel", "vacation", "flights"}},
		{"cars", []string{"cars", "driving"}},
		{"pets", []string{"pets", "cats", "dogs"}},
		{"memes", []string{"memes", "jokes"}},
		{"art", []string{"art", "drawing", "design"}},
		{"health", []string{"health", "doctor", "sleep", "feeling tired or sick"}},
		{"dating", []string{"dating", "relationships"}},
		{"languages", []string{"languages", "grammar", "translation"}},
		{"history", []string{"history", "ancient times", "wars"}},
	}
}

// Interests are the server's interests, built in first, then its own. One of its own without
// examples is its own example.
func (s Settings) Interests() []Interest {
	out := BuiltInInterests()
	for _, name := range s.DossierInterests {
		examples := []string{name}
		for _, e := range s.DossierExamples {
			if e.Interest == name {
				examples = e.Examples
			}
		}
		out = append(out, Interest{Name: name, Examples: examples})
	}
	return out
}

// FindInterest returns the index in interests of the one called name, in any case, or -1.
func FindInterest(interests []Interest, name string) int {
	name = strings.ToLower(name)
	return slices.IndexFunc(interests, func(i Interest) bool { return strings.ToLower(i.Name) == name })
}

func (s Settings) validateDossierSettings() []error {
	var errs []error
	add := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }
	phrase := func(what, text string, limit int) {
		switch {
		case strings.TrimSpace(text) == "":
			add("%s is empty", what)
		case strings.TrimSpace(text) != text:
			add("%s %q can't start or end with spaces", what, text)
		case utf8.RuneCountInString(text) > limit:
			add("%s %q is longer than %d characters", what, text, limit)
		}
	}

	if len(s.DossierInterests) > MaxInterests {
		add("at most %d dossier interests, got %d", MaxInterests, len(s.DossierInterests))
	}
	builtIn := BuiltInInterests()
	known := slices.Clone(builtIn)
	for _, name := range s.DossierInterests {
		phrase("dossier interest", name, MaxInterestLen)
		switch {
		case FindInterest(builtIn, name) >= 0:
			add("dossier interest %q is built in", name)
		case FindInterest(known, name) >= 0:
			add("dossier interest %q is listed twice", name)
		}
		known = append(known, Interest{Name: name})
	}

	seen := map[string]bool{}
	for _, e := range s.DossierExamples {
		if !slices.Contains(s.DossierInterests, e.Interest) {
			add("examples for %q, which isn't one of the server's own dossier interests", e.Interest)
		}
		if seen[e.Interest] {
			add("dossier interest %q has examples twice", e.Interest)
		}
		seen[e.Interest] = true
		if len(e.Examples) == 0 || len(e.Examples) > MaxInterestExamples {
			add("dossier interest %q needs 1 to %d examples, got %d", e.Interest, MaxInterestExamples, len(e.Examples))
		}
		for i, text := range e.Examples {
			phrase("dossier example", text, MaxInterestExample)
			if slices.Contains(e.Examples[:i], text) {
				add("dossier example %q is listed twice", text)
			}
		}
	}

	clear(seen)
	for _, r := range s.DossierReactions {
		if !slices.ContainsFunc(known, func(i Interest) bool { return i.Name == r.Interest }) {
			add("a reaction for %q, which isn't a dossier interest here", r.Interest)
		}
		if seen[r.Interest] {
			add("dossier interest %q has two reactions", r.Interest)
		}
		seen[r.Interest] = true
		if r.Reaction == "" || utf8.RuneCountInString(r.Reaction) > MaxReactionLen {
			add("the reaction for dossier interest %q isn't valid", r.Interest)
		}
	}

	if len(s.DossierChannels) > MaxDossierChannels {
		add("at most %d dossier channels, got %d", MaxDossierChannels, len(s.DossierChannels))
	}
	channels := map[snowflake.ID]bool{}
	for _, id := range s.DossierChannels {
		if id == 0 {
			errs = append(errs, errors.New("dossier channel ID is zero"))
		} else if channels[id] {
			add("dossier channel %s is listed twice", id)
		}
		channels[id] = true
	}
	return errs
}
