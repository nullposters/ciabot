package bot

import (
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/disgoorg/snowflake/v2"

	"github.com/nullposters/ciabot/impl/go/internal/store"
)

// Text that's awkward in TOML, in a comparison or on a line.
var awkwardTexts = []string{
	"plain", "with \"quotes\"", `back\slash`, `'''`, `"""`, "tab\tin", "line\nbreak", "bell\x07", "del\x7f", "Ünï", "日本語",
	"# not a comment", "[words]", "ОСЁЛ", "ΣΑΣ", "ſharp", "İstanbul", "🎉 party", "a = 1", "=", "{", "zero\u200bwidth", "nul\x00",
}

// randomServer is valid settings and tallies, as commands or older versions could have stored them.
func randomServer(rng *rand.Rand) (store.Settings, []store.Tally) {
	flip := func() bool { return rng.IntN(2) == 0 }
	some := func(max int) int { return rng.IntN(max + 1) }
	// texts are different ones, in random order.
	texts := func(n int, ok func(string) bool) []string {
		var out []string
		seen := map[string]bool{}
		for _, i := range rng.Perm(len(awkwardTexts)) {
			text := normalizeWord(awkwardTexts[i])
			if len(out) < n && text != "" && !seen[store.FoldWord(text)] && ok(text) {
				out = append(out, text)
				seen[store.FoldWord(text)] = true
			}
		}
		return out
	}
	any := func(string) bool { return true }
	words := func(n int) []store.Word {
		out := []store.Word{}
		for _, text := range texts(n, any) {
			out = append(out, store.Word{Text: text, Mode: []store.MatchMode{"", store.MatchWord, store.MatchSubstring}[rng.IntN(3)]})
		}
		return out
	}
	ids := func(n int) []snowflake.ID {
		var out []snowflake.ID
		for _, i := range rng.Perm(20)[:n] {
			out = append(out, snowflake.ID(1000+i))
		}
		return out
	}
	reactions := []string{"🍕", "🇧🇦🇩", "<:dotnet:77>", "👀"}
	reaction := func() string { return reactions[rng.IntN(len(reactions))] }

	s := store.DefaultSettings()
	s.Enabled, s.TalliesEnabled, s.ReactionsEnabled, s.EmbedsEnabled, s.DossiersEnabled = flip(), flip(), flip(), flip(), flip()
	s.BaseChance = some(100)
	s.MaxChance = s.BaseChance + some(100-s.BaseChance)
	s.Escalation = some(100)
	s.RandomChance, s.RandomWordChance = some(10000), some(10000)
	s.RandomMode = []string{"", "words", "keywords"}[rng.IntN(3)]
	s.ChannelsCover = []string{"", "redaction", "everything"}[rng.IntN(3)]
	s.EmbedsMode = []string{store.EmbedsReply, store.EmbedsReplace}[rng.IntN(2)]
	s.BypassPrefix = []string{"", ">>", `"\`, "a b"}[rng.IntN(4)]
	s.Words = words(some(8))
	if styles := texts(1+some(5), any); flip() {
		s.Styles = styles
	}
	s.ChannelMode = []store.ChannelMode{store.ChannelsAll, store.ChannelsAllow, store.ChannelsDeny}[rng.IntN(3)]
	if s.Channels = ids(some(5)); len(s.Channels) == 0 {
		s.ChannelMode = store.ChannelsAll // as clearing the list does
	}
	s.TrackingSticker = snowflake.ID(some(2))
	s.TrackingStickerChance, s.TrackingStickerCooldown = 1+some(99), some(90000)
	if flip() {
		s.EmbedFixes = []store.EmbedFix{{Site: "example.com", Host: "fix.example.org", KeepQuery: flip(), Upload: flip()}}
	}
	for i, user := range ids(some(4)) {
		s.Reactions = append(s.Reactions, store.ReactionRule{User: user, Reaction: reactions[i], Chance: 1 + some(99)})
	}
	for _, id := range ids(some(5)) {
		features := store.Features()
		rng.Shuffle(len(features), func(i, j int) { features[i], features[j] = features[j], features[i] })
		e := store.Exclusion{User: id, Features: features[:1+some(len(features)-1)]}
		if flip() {
			e.User, e.Role = 0, id
		}
		s.Exclusions = append(s.Exclusions, e)
	}
	s.DossierInterests = []string{"Cheese", "knots & ropes"}[:some(2)]
	for _, i := range rng.Perm(len(s.DossierInterests)) {
		name := s.DossierInterests[i]
		s.DossierExamples = append(s.DossierExamples, store.InterestExamples{Interest: name, Examples: []string{"one of " + name}})
		if flip() {
			s.DossierReactions = append(s.DossierReactions, store.InterestReaction{Interest: name, Reaction: reaction()})
		}
	}
	s.DossierChannels = ids(some(4))

	tallies := []store.Tally{}
	for _, name := range []string{"a", "b-2", "c_3"}[:some(3)] {
		t := store.Tally{
			Name: name, Words: words(some(4)), Reaction: reaction(), SkipURLs: flip(),
			Cooldown: time.Duration(some(9999)) * time.Second, TopicThreshold: some(100),
		}
		if flip() {
			t.Header = texts(1, any)[0]
		}
		if flip() || len(t.Words) == 0 {
			t.Topic = texts(1+some(3), any)
		}
		tallies = append(tallies, t)
	}
	return s, tallies
}

// Exporting a server and importing the file changes nothing, whatever valid settings it has, and
// gives another server the same export.
func TestAnyExportImportsWithoutChanges(t *testing.T) {
	st := openTestStore(t)
	for seed := range uint64(300) {
		s, tallies := randomServer(rand.New(rand.NewPCG(seed, 246)))
		if err := s.Validate(); err != nil {
			t.Fatalf("seed %d made invalid settings: %v", seed, err)
		}
		if slices.ContainsFunc(tallies, func(t store.Tally) bool { return t.Validate() != nil }) {
			t.Fatalf("seed %d made an invalid tally", seed)
		}
		file, err := dumpSettings(s, tallies, "")
		if err != nil {
			t.Fatal(err)
		}
		raw, err := readSettingsFile(file)
		if err != nil {
			t.Fatalf("seed %d: the export can't be read: %v\n%s", seed, err, file)
		}
		im := importer{st: st, guildID: importGuild}
		loaded, notes, err := im.load(raw, s, tallies)
		if err != nil {
			t.Fatalf("seed %d: the export is refused: %v\n%s", seed, err, file)
		}
		if changes := describeSettingsImport(s, tallies, loaded); len(changes)+len(notes) != 0 {
			t.Fatalf("seed %d: importing the export says %q, %q\n%s", seed, changes, notes, file)
		}
		other, _, err := im.load(raw, store.DefaultSettings(), store.DefaultTallies())
		if err != nil {
			t.Fatal(err)
		}
		if again, err := dumpSettings(other.settings, other.tallies, ""); err != nil || string(again) != string(file) {
			t.Fatalf("seed %d: another server's export after the import =\n%s\nwant\n%s", seed, again, file)
		}
	}
}
