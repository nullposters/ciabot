package bot

import (
	"cmp"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/disgoorg/snowflake/v2"

	"github.com/nullposters/ciabot/impl/go/internal/store"
)

// The settings of opt-in dossiers in settings files (spec section 2.3). Every mode reads and
// writes them.

type fileInterestExamples struct {
	Interest string   `toml:"interest"`
	Examples []string `toml:"examples"`
}

type fileInterestReaction struct {
	Interest string `toml:"interest"`
	Reaction string `toml:"reaction"`
}

// addDossierSettings writes the dossier settings: channels ascending, and examples and reactions in
// the order of the server's interests.
func (d *settingsData) addDossierSettings(s store.Settings) {
	d.DossiersEnabled = s.DossiersEnabled
	d.DossierInterests = append([]string{}, s.DossierInterests...)
	d.DossierExamples = []fileInterestExamples{}
	d.DossierReactions = []fileInterestReaction{}
	d.DossierChannels = []int64{}
	for _, e := range s.DossierExamples {
		d.DossierExamples = append(d.DossierExamples, fileInterestExamples(e))
	}
	for _, r := range s.DossierReactions {
		d.DossierReactions = append(d.DossierReactions, fileInterestReaction(r))
	}
	for _, id := range s.DossierChannels {
		d.DossierChannels = append(d.DossierChannels, int64(id))
	}
	interests := s.Interests()
	place := func(name string) int { return store.FindInterest(interests, name) }
	slices.SortStableFunc(d.DossierExamples, func(a, b fileInterestExamples) int {
		return cmp.Compare(place(a.Interest), place(b.Interest))
	})
	slices.SortStableFunc(d.DossierReactions, func(a, b fileInterestReaction) int {
		return cmp.Compare(place(a.Interest), place(b.Interest))
	})
	slices.Sort(d.DossierChannels)
}

// dossierSetting reads one of the dossier settings into s. Examples and reactions keep the file's
// spelling of their interest until matchInterests.
func (r *fileReader) dossierSetting(key string, v any, s *store.Settings) {
	switch key {
	case "dossiers_enabled":
		r.boolean(key, v, &s.DossiersEnabled)
	case "dossier_interests":
		if names, ok := r.textList(key, v); ok {
			s.DossierInterests = names
		}
	case "dossier_channels":
		if ids, ok := r.ids(key, v, "a list of channel IDs"); ok {
			slices.Sort(ids)
			s.DossierChannels = ids
		}
	case "dossier_examples":
		tables, ok := r.tables(key, v, map[string]tableField{
			"interest": {isText, "text"}, "examples": {isList, "a list of text"},
		}, "interest", "examples")
		if !ok {
			return
		}
		s.DossierExamples = nil
		for i, t := range tables {
			if examples, ok := r.textList(fmt.Sprintf("%s[%d].examples", key, i+1), t["examples"]); ok {
				s.DossierExamples = append(s.DossierExamples, store.InterestExamples{Interest: t["interest"].(string), Examples: examples})
			}
		}
	case "dossier_reactions":
		tables, ok := r.tables(key, v, map[string]tableField{
			"interest": {isText, "text"}, "reaction": {isText, "text"},
		}, "interest", "reaction")
		if !ok {
			return
		}
		s.DossierReactions = nil
		for i, t := range tables {
			reaction := strings.TrimSpace(t["reaction"].(string))
			if _, err := parseReaction(reaction); err != nil {
				r.problem("`%s[%d].reaction`: %v", key, i+1, err)
				continue
			}
			s.DossierReactions = append(s.DossierReactions, store.InterestReaction{Interest: t["interest"].(string), Reaction: reaction})
		}
	}
}

// matchInterests spells the interest of each example and reaction entry, the file's or the server's
// own, as the server does. It leaves out entries for interests the server won't have after the
// import (spec section 2.3, step 6) and returns the keys that had any. Validation finds the entries
// that then break a rule.
func (r *fileReader) matchInterests(s *store.Settings) (leftOut []string) {
	interests := s.Interests()
	spelled := func(name *string) (gone bool) {
		i := store.FindInterest(interests, *name)
		if i >= 0 {
			*name = interests[i].Name
		}
		return i < 0
	}
	examples, reactions := []store.InterestExamples(nil), []store.InterestReaction(nil)
	for _, e := range s.DossierExamples {
		if !spelled(&e.Interest) {
			examples = append(examples, e)
		}
	}
	for _, e := range s.DossierReactions {
		if !spelled(&e.Interest) {
			reactions = append(reactions, e)
		}
	}
	if len(examples) < len(s.DossierExamples) {
		leftOut = append(leftOut, "dossier_examples")
	}
	if len(reactions) < len(s.DossierReactions) {
		leftOut = append(leftOut, "dossier_reactions")
	}
	s.DossierExamples, s.DossierReactions = examples, reactions
	return leftOut
}

// dropMissingDossierChannels leaves channels the server doesn't have out of an imported list, and
// returns a note saying so, or "".
func dropMissingDossierChannels(s *store.Settings, has func(snowflake.ID) bool) string {
	before := len(s.DossierChannels)
	s.DossierChannels = slices.DeleteFunc(s.DossierChannels, func(id snowflake.ID) bool { return !has(id) })
	missing := before - len(s.DossierChannels)
	if missing == 0 {
		return ""
	}
	note := fmt.Sprintf("Left out %s this server doesn't have", pluralCount(missing, "dossier channel"))
	if len(s.DossierChannels) == 0 {
		note += ", which empties the list: dossiers record in every channel"
	}
	return note + "."
}

// dossierSettingChanges lists what an import changes in the dossier lists.
func dossierSettingChanges(a, b settingsData) []string {
	var lines []string
	if !slices.Equal(a.DossierInterests, b.DossierInterests) {
		lines = append(lines, listChange("Dossier interests", a.DossierInterests, b.DossierInterests))
	}
	if !reflect.DeepEqual(a.DossierExamples, b.DossierExamples) {
		lines = append(lines, "Examples of dossier interests change.")
	}
	if !slices.Equal(a.DossierReactions, b.DossierReactions) {
		lines = append(lines, "Reactions for dossier interests change.")
	}
	if !slices.Equal(a.DossierChannels, b.DossierChannels) {
		show := func(ids []int64) string {
			if len(ids) == 0 {
				return "every channel"
			}
			return "only " + pluralCount(len(ids), "channel")
		}
		lines = append(lines, "Dossiers record in: "+show(a.DossierChannels)+" → "+show(b.DossierChannels))
	}
	return lines
}
