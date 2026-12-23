package bot

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/disgoorg/snowflake/v2"
	"github.com/nullposters/ciabot/impl/go/internal/store"
)

type fileReaction struct {
	User     int64  `toml:"user"`
	Reaction string `toml:"reaction"`
	Chance   int    `toml:"chance"`
}

type fileExclusion struct {
	User     *int64          `toml:"user,omitempty"`
	Role     *int64          `toml:"role,omitempty"`
	Features []store.Feature `toml:"features"`
}

func (r *fileReader) reactions(v any) []store.ReactionRule {
	rows := r.tables("reactions", v, map[string]tableField{
		"user": {isInt, "a user ID"}, "reaction": {isText, "a reaction"}, "chance": {isInt, "a whole percent"},
	}, "user", "reaction")
	var out []store.ReactionRule
	for i, row := range rows {
		id, valid := row["user"].(int64)
		if valid && id <= 0 {
			r.problem("reactions[%d]: user must be a non-zero ID", i+1)
			valid = false
		}
		chance := int64(100)
		if v, ok := row["chance"].(int64); ok {
			chance = v
		}
		if chance < 1 || chance > 100 {
			r.problem("reactions[%d]: chance must be 1 through 100", i+1)
			chance = 100
		}
		reaction, hasReaction := row["reaction"].(string)
		reaction = strings.TrimSpace(reaction)
		if hasReaction {
			if _, err := parseReaction(reaction); err != nil {
				r.problem("reactions[%d]: %s", i+1, err)
			}
		}
		if valid && reaction != "" { // kept with a problem too, so a repeat is found
			out = append(out, store.ReactionRule{User: snowflake.ID(id), Reaction: reaction, Chance: int(chance)})
		}
	}
	r.atMost("reaction rules", len(rows), len(out), store.MaxReactionRules)
	return out
}

func (r *fileReader) exclusions(v any) []store.Exclusion {
	rows := r.tables("exclusions", v, map[string]tableField{
		"user": {isInt, "a user ID"}, "role": {isInt, "a role ID"}, "features": {isList, "a list of features"},
	})
	var out []store.Exclusion
	for i, row := range rows {
		if row == nil {
			continue
		}
		user, isUser := row["user"].(int64)
		role, isRole := row["role"].(int64)
		valid := isUser || isRole
		switch {
		case (row["user"] == nil) == (row["role"] == nil) || isUser && user <= 0 || isRole && role <= 0:
			r.problem("exclusions[%d]: needs one non-zero user or role ID", i+1)
			valid = false
		case isRole && r.guild != 0 && snowflake.ID(role) == r.guild:
			r.problem("exclusions[%d]: the server's @everyone role can't be excluded", i+1)
			valid = false
		}
		features := store.Features()
		if raw, ok := row["features"]; ok && isList(raw) {
			if read, ok := r.features(fmt.Sprintf("exclusions[%d].features", i+1), raw); ok {
				features = read
			}
		}
		if valid { // kept when only its features have a problem, so a repeat is found
			out = append(out, store.Exclusion{User: snowflake.ID(user), Role: snowflake.ID(role), Features: features})
		}
	}
	r.atMost("exclusions", len(rows), len(out), store.MaxExclusions)
	return out
}

// features reads an exclusion's features, in the spec's order.
func (r *fileReader) features(where string, v any) ([]store.Feature, bool) {
	texts, ok := r.textList(where, v)
	if ok && len(texts) == 0 {
		r.problem("`%s` needs at least one feature", where)
		return nil, false
	}
	var out []store.Feature
	for _, text := range texts {
		f := store.Feature(text)
		switch {
		case !slices.Contains(store.Features(), f):
			r.problem("`%s` has %q, which isn't a feature", where, text)
			ok = false
		case slices.Contains(out, f):
			r.problem("`%s` has %s twice", where, f)
			ok = false
		default:
			out = append(out, f)
		}
	}
	return sortedFeatures(out), ok
}

// sortedFeatures is a copy of features in the order the spec lists them (section 2.3).
func sortedFeatures(features []store.Feature) []store.Feature {
	features = slices.Clone(features)
	slices.SortStableFunc(features, func(a, b store.Feature) int {
		return cmp.Compare(slices.Index(store.Features(), a), slices.Index(store.Features(), b))
	})
	return features
}

// reactionChanges and exclusionChanges list what an import changes in the reaction rules and the
// exclusions: the entries it removes, and the ones it adds or changes.
func reactionChanges(before, after []store.ReactionRule) (gone, changed []string) {
	type target struct {
		user     snowflake.ID
		reaction string
	}
	return entryChanges(before, after,
		func(r store.ReactionRule) target { return target{r.User, r.Reaction} },
		func(a, b store.ReactionRule) bool { return a == b },
		entryTexts[store.ReactionRule]{
			added: func(r store.ReactionRule) string {
				return fmt.Sprintf("New reaction to <@%s>: %s (%d%%)", r.User, r.Reaction, r.Chance)
			},
			removed: func(r store.ReactionRule) string {
				return fmt.Sprintf("No more reaction to <@%s> with %s", r.User, r.Reaction)
			},
			changed: func(old, r store.ReactionRule) string {
				return fmt.Sprintf("Reaction to <@%s> with %s: %d%% → %d%%", r.User, r.Reaction, old.Chance, r.Chance)
			},
			order: "Reaction rules: new order",
		})
}

func exclusionChanges(before, after []store.Exclusion) (gone, changed []string) {
	return entryChanges(before, after, exclusionTarget,
		func(a, b store.Exclusion) bool {
			return a.User == b.User && a.Role == b.Role && slices.Equal(sortedFeatures(a.Features), sortedFeatures(b.Features))
		},
		entryTexts[store.Exclusion]{
			added: func(e store.Exclusion) string {
				return fmt.Sprintf("New exclusion: %s is left out of %s", exclusionTarget(e), featureNames(e.Features))
			},
			removed: func(e store.Exclusion) string {
				return fmt.Sprintf("No more exclusion of %s from %s", exclusionTarget(e), featureNames(e.Features))
			},
			changed: func(old, e store.Exclusion) string {
				return fmt.Sprintf("Exclusion of %s: %s → %s", exclusionTarget(e), featureNames(old.Features), featureNames(e.Features))
			},
			loses: func(old, e store.Exclusion) bool { return losesAny(old.Features, e.Features) },
			order: "Exclusions: new order",
		})
}

func filterExclusionRoles(s *store.Settings, guild snowflake.ID, has func(snowflake.ID) bool) int {
	before := len(s.Exclusions)
	s.Exclusions = slices.DeleteFunc(s.Exclusions, func(e store.Exclusion) bool {
		return e.Role != 0 && (e.Role == guild || has != nil && !has(e.Role))
	})
	return before - len(s.Exclusions)
}
