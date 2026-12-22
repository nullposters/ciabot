package bot

import (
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
	rows, ok := r.tables("reactions", v, map[string]tableField{
		"user": {isInt, "a user ID"}, "reaction": {isText, "a reaction"}, "chance": {isInt, "a whole percent"},
	}, "user", "reaction")
	if !ok {
		return nil
	}
	var out []store.ReactionRule
	for i, row := range rows {
		id := row["user"].(int64)
		chance := int64(100)
		if v, ok := row["chance"].(int64); ok {
			chance = v
		}
		reaction := strings.TrimSpace(row["reaction"].(string))
		if id <= 0 {
			r.problem("reactions[%d]: user must be a non-zero ID", i+1)
			continue
		}
		if chance < 1 || chance > 100 {
			r.problem("reactions[%d]: chance must be 1 through 100", i+1)
			continue
		}
		if _, err := parseReaction(reaction); err != nil {
			r.problem("reactions[%d]: %s", i+1, err)
			continue
		}
		out = append(out, store.ReactionRule{User: snowflake.ID(id), Reaction: reaction, Chance: int(chance)})
	}
	return out
}

func (r *fileReader) exclusions(v any) []store.Exclusion {
	rows, ok := r.tables("exclusions", v, map[string]tableField{
		"user": {isInt, "a user ID"}, "role": {isInt, "a role ID"}, "features": {isList, "a list of features"},
	})
	if !ok {
		return nil
	}
	var out []store.Exclusion
	for i, row := range rows {
		user, hasUser := row["user"].(int64)
		role, hasRole := row["role"].(int64)
		if hasUser == hasRole || hasUser && user <= 0 || hasRole && role <= 0 {
			r.problem("exclusions[%d]: needs one non-zero user or role ID", i+1)
			continue
		}
		e := store.Exclusion{User: snowflake.ID(user), Role: snowflake.ID(role), Features: store.Features()}
		if raw, ok := row["features"]; ok {
			where := fmt.Sprintf("exclusions[%d].features", i+1)
			texts, ok := r.textList(where, raw)
			if !ok {
				continue
			}
			e.Features = nil
			if len(texts) == 1 && texts[0] == "everything" {
				e.Features = store.Features()
			} else {
				for _, f := range texts {
					e.Features = append(e.Features, store.Feature(f))
				}
			}
		}
		out = append(out, e)
	}
	return out
}

func filterExclusionRoles(s *store.Settings, guild snowflake.ID, has func(snowflake.ID) bool) int {
	before := len(s.Exclusions)
	s.Exclusions = slices.DeleteFunc(s.Exclusions, func(e store.Exclusion) bool {
		return e.Role != 0 && (e.Role == guild || has != nil && !has(e.Role))
	})
	return before - len(s.Exclusions)
}

func sameOptionalID(a, b *int64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}
