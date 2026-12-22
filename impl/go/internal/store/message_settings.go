package store

import (
	"fmt"
	"slices"

	"github.com/disgoorg/snowflake/v2"
)

type Feature string

const (
	FeatureRedaction Feature = "redaction"
	FeatureTallies   Feature = "tallies"
	FeatureEmbeds    Feature = "embeds"
	FeatureReactions Feature = "reactions"
	// FeatureDossiers keeps a person out of dossiers (spec section 2.4).
	FeatureDossiers Feature = "dossiers"
)

func Features() []Feature {
	return []Feature{FeatureRedaction, FeatureTallies, FeatureEmbeds, FeatureReactions, FeatureDossiers}
}

type ReactionRule struct {
	User     snowflake.ID `json:"user"`
	Reaction string       `json:"reaction"`
	Chance   int          `json:"chance"`
}

type Exclusion struct {
	User     snowflake.ID `json:"user,omitempty"`
	Role     snowflake.ID `json:"role,omitempty"`
	Features []Feature    `json:"features"`
}

const MaxReactionRules = 25
const MaxExclusions = 500

func (s Settings) Excludes(user snowflake.ID, roles []snowflake.ID, feature Feature) bool {
	for _, e := range s.Exclusions {
		if (e.User == user && e.User != 0 || e.Role != 0 && slices.Contains(roles, e.Role)) && slices.Contains(e.Features, feature) {
			return true
		}
	}
	return false
}

func (s Settings) validateMessageSettings() []error {
	var errs []error
	for _, setting := range []struct {
		name  string
		value int
	}{
		{"random_chance", s.RandomChance}, {"random_word_chance", s.RandomWordChance},
	} {
		if setting.value < 0 || setting.value > 10000 {
			errs = append(errs, fmt.Errorf("%s must be between 0 and 10000", setting.name))
		}
	}
	if s.RandomMode != "" && s.RandomMode != "words" && s.RandomMode != "keywords" {
		errs = append(errs, fmt.Errorf("random_mode must be words or keywords"))
	}
	if s.ChannelsCover != "" && s.ChannelsCover != "redaction" && s.ChannelsCover != "everything" {
		errs = append(errs, fmt.Errorf("channels_cover must be redaction or everything"))
	}
	if len(s.Reactions) > MaxReactionRules {
		errs = append(errs, fmt.Errorf("at most %d reaction rules", MaxReactionRules))
	}
	type reactionKey struct {
		user     snowflake.ID
		reaction string
	}
	reactions := map[reactionKey]bool{}
	for _, rule := range s.Reactions {
		key := reactionKey{rule.User, rule.Reaction}
		if rule.User == 0 || rule.Chance < 1 || rule.Chance > 100 || rule.Reaction == "" {
			errs = append(errs, fmt.Errorf("a reaction rule needs a user, a reaction and a chance from 1 to 100"))
		}
		if reactions[key] {
			errs = append(errs, fmt.Errorf("a user's reaction is listed twice"))
		}
		reactions[key] = true
	}
	if len(s.Exclusions) > MaxExclusions {
		errs = append(errs, fmt.Errorf("at most %d exclusions", MaxExclusions))
	}
	type target struct{ user, role snowflake.ID }
	exclusions := map[target]bool{}
	for _, e := range s.Exclusions {
		key := target{e.User, e.Role}
		if (e.User == 0) == (e.Role == 0) || len(e.Features) == 0 {
			errs = append(errs, fmt.Errorf("an exclusion needs one user or role and at least one feature"))
		}
		if exclusions[key] {
			errs = append(errs, fmt.Errorf("an exclusion is listed twice"))
		}
		exclusions[key] = true
		seen := map[Feature]bool{}
		for _, f := range e.Features {
			if seen[f] || !slices.Contains(Features(), f) {
				errs = append(errs, fmt.Errorf("invalid or duplicate exclusion feature %q", f))
			}
			seen[f] = true
		}
	}
	return errs
}
