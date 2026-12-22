package bot

import (
	"cmp"
	"fmt"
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
		s.DossierInterests, _ = r.textList(key, v)
	case "dossier_channels":
		s.DossierChannels = r.ids(key, v, "a list of channel IDs")
		slices.Sort(s.DossierChannels)
	case "dossier_examples":
		tables := r.tables(key, v, map[string]tableField{
			"interest": {isText, "text"}, "examples": {isList, "a list of text"},
		}, "interest", "examples")
		s.DossierExamples = nil
		for i, t := range tables {
			examples, ok := []string(nil), false
			if isList(t["examples"]) {
				examples, ok = r.textList(fmt.Sprintf("%s[%d].examples", key, i+1), t["examples"])
			}
			if !ok && len(examples) == 0 {
				examples = []string{"x"} // for the checks of the whole list: the problem is recorded
			}
			if interest, isName := t["interest"].(string); isName {
				s.DossierExamples = append(s.DossierExamples, store.InterestExamples{Interest: interest, Examples: examples})
			}
		}
	case "dossier_reactions":
		tables := r.tables(key, v, map[string]tableField{
			"interest": {isText, "text"}, "reaction": {isText, "text"},
		}, "interest", "reaction")
		s.DossierReactions = nil
		for i, t := range tables {
			reaction, ok := t["reaction"].(string)
			if reaction = strings.TrimSpace(reaction); ok {
				if _, err := parseReaction(reaction); err != nil {
					r.problem("`%s[%d].reaction`: %v", key, i+1, err)
					ok = false
				}
			}
			if !ok {
				reaction = "x" // for the checks of the whole list: the problem is recorded
			}
			if interest, isName := t["interest"].(string); isName {
				s.DossierReactions = append(s.DossierReactions, store.InterestReaction{Interest: interest, Reaction: reaction})
			}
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

// dossierSettingChanges lists what an import changes in the dossier lists: the examples and
// reactions it removes, and everything else.
func dossierSettingChanges(a, b settingsData) (gone, lines []string) {
	entries := func(g, changed []string) { gone, lines = append(gone, g...), append(lines, changed...) }
	if !slices.Equal(a.DossierInterests, b.DossierInterests) {
		entries(splitListChange("Dossier interests", a.DossierInterests, b.DossierInterests))
	}
	examplesOf := func(e fileInterestExamples) string {
		return "Examples of interest **" + escapeMarkdown(e.Interest) + "**"
	}
	entries(entryChanges(a.DossierExamples, b.DossierExamples,
		func(e fileInterestExamples) string { return e.Interest },
		func(a, b fileInterestExamples) bool {
			return a.Interest == b.Interest && slices.Equal(a.Examples, b.Examples)
		},
		entryTexts[fileInterestExamples]{
			added:   func(e fileInterestExamples) string { return listChange(examplesOf(e), nil, e.Examples) },
			removed: func(e fileInterestExamples) string { return listChange(examplesOf(e), e.Examples, nil) },
			changed: func(old, e fileInterestExamples) string { return listChange(examplesOf(e), old.Examples, e.Examples) },
			loses:   func(old, e fileInterestExamples) bool { return losesAny(old.Examples, e.Examples) },
			order:   "Examples of interests: new order",
		}))
	entries(entryChanges(a.DossierReactions, b.DossierReactions,
		func(r fileInterestReaction) string { return r.Interest },
		func(a, b fileInterestReaction) bool { return a == b },
		entryTexts[fileInterestReaction]{
			added: func(r fileInterestReaction) string {
				return fmt.Sprintf("New reaction for interest **%s**: %s", escapeMarkdown(r.Interest), r.Reaction)
			},
			removed: func(r fileInterestReaction) string {
				return fmt.Sprintf("No more reaction for interest **%s** (%s)", escapeMarkdown(r.Interest), r.Reaction)
			},
			changed: func(old, r fileInterestReaction) string {
				return fmt.Sprintf("Reaction for interest **%s**: %s → %s", escapeMarkdown(r.Interest), old.Reaction, r.Reaction)
			},
			order: "Reactions for interests: new order",
		}))
	if !slices.Equal(a.DossierChannels, b.DossierChannels) {
		show := func(ids []int64) string {
			if len(ids) == 0 {
				return "every channel"
			}
			return "only " + pluralCount(len(ids), "channel")
		}
		line := []string{"Dossiers record in: " + show(a.DossierChannels) + " → " + show(b.DossierChannels)}
		if losesAny(a.DossierChannels, b.DossierChannels) {
			entries(line, nil)
		} else {
			entries(nil, line)
		}
	}
	return gone, lines
}
