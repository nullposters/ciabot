package bot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	disgobot "github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/cache"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/handler"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"

	"github.com/nullposters/ciabot/impl/go/internal/store"
)

// fakeReplies records how a handler replied: the kind of each response, and what it said.
type fakeReplies struct {
	rest.Rest
	mu      sync.Mutex
	kinds   []string
	updates []discord.MessageUpdate
	creates []discord.MessageCreate
	// fail makes a kind of response fail while it's set.
	fail map[string]error
}

func (f *fakeReplies) UpdateInteractionResponse(_ snowflake.ID, _ string, m discord.MessageUpdate, _ ...rest.RequestOpt) (*discord.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.fail["edit"]; err != nil {
		return nil, err
	}
	f.kinds = append(f.kinds, "edit")
	f.updates = append(f.updates, m)
	return &discord.Message{}, nil
}

func (f *fakeReplies) GetStickers(snowflake.ID, ...rest.RequestOpt) ([]discord.Sticker, error) {
	return nil, nil
}

func (f *fakeReplies) respond(kind discord.InteractionResponseType, data discord.InteractionResponseData, _ ...rest.RequestOpt) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch kind {
	case discord.InteractionResponseTypeDeferredCreateMessage, discord.InteractionResponseTypeDeferredUpdateMessage:
		if err := f.fail["defer"]; err != nil {
			return err
		}
		f.kinds = append(f.kinds, "defer")
	case discord.InteractionResponseTypeUpdateMessage:
		if err := f.fail["update"]; err != nil {
			return err
		}
		f.kinds = append(f.kinds, "update")
		f.updates = append(f.updates, data.(discord.MessageUpdate))
	case discord.InteractionResponseTypeCreateMessage:
		f.kinds = append(f.kinds, "create")
		f.creates = append(f.creates, data.(discord.MessageCreate))
	}
	return nil
}

func (f *fakeReplies) last(t *testing.T) discord.MessageUpdate {
	t.Helper()
	if len(f.updates) == 0 {
		t.Fatalf("no reply was shown, only %q", f.kinds)
	}
	return f.updates[len(f.updates)-1]
}

func (f *fakeReplies) generic() *events.GenericEvent {
	return events.NewGenericEvent(&disgobot.Client{Rest: f, Caches: cache.New()}, 0, 0)
}

const (
	importGuild = snowflake.ID(1)
	importMod   = snowflake.ID(2)
)

// testMember is a member as an interaction has them.
func testMember(perms discord.Permissions, roles ...string) map[string]any {
	return map[string]any{
		"user": map[string]any{"id": importMod.String(), "username": "mod"}, "roles": append([]string{}, roles...), "permissions": perms,
	}
}

// commandEvent is a /cia-admin subcommand run by member.
func (f *fakeReplies) commandEvent(t *testing.T, member map[string]any, sub string, options []any, resolved map[string]any) *handler.CommandEvent {
	t.Helper()
	raw := mustJSON(t, map[string]any{
		"id": "10", "application_id": "11", "type": 2, "token": "t", "guild_id": importGuild.String(), "member": member,
		"data": map[string]any{
			"id": "12", "name": adminCommandName, "type": 1, "resolved": resolved,
			"options": []any{map[string]any{"name": sub, "type": 1, "options": options}},
		},
	})
	var i discord.ApplicationCommandInteraction
	if err := json.Unmarshal(raw, &i); err != nil {
		t.Fatal(err)
	}
	return &handler.CommandEvent{Ctx: t.Context(), ApplicationCommandInteractionCreate: &events.ApplicationCommandInteractionCreate{
		GenericEvent: f.generic(), ApplicationCommandInteraction: i, Respond: f.respond,
	}}
}

// pressEvent is member pressing a button of the pending import id.
func (f *fakeReplies) pressEvent(t *testing.T, member map[string]any, id string) *handler.ComponentEvent {
	t.Helper()
	raw := mustJSON(t, map[string]any{
		"id": "10", "application_id": "11", "type": 3, "token": "t", "guild_id": importGuild.String(), "member": member,
		"data": map[string]any{"component_type": 2, "custom_id": "x"},
	})
	var i discord.ComponentInteraction
	if err := json.Unmarshal(raw, &i); err != nil {
		t.Fatal(err)
	}
	return &handler.ComponentEvent{
		Ctx: t.Context(), Vars: map[string]string{"id": id},
		ComponentInteractionCreate: &events.ComponentInteractionCreate{GenericEvent: f.generic(), ComponentInteraction: i, Respond: f.respond},
	}
}

func testAdmin(st *store.Store, file string) admin {
	a := newAdmin(st, slog.New(slog.DiscardHandler), "")
	a.now = func() time.Time { return transferNow }
	a.fetch = func(context.Context, string, int) ([]byte, error) { return []byte(file), nil }
	return a
}

// importPending runs /cia-admin import by member, and returns the preview and the import's ID.
func importPending(t *testing.T, a admin, member map[string]any) (discord.MessageUpdate, string) {
	t.Helper()
	f := &fakeReplies{}
	attached := map[string]any{"attachments": map[string]any{"9": map[string]any{"id": "9", "filename": "f.toml", "size": 1, "url": "u"}}}
	option := map[string]any{"name": "file", "type": 11, "value": "9"}
	if err := a.importFile(f.commandEvent(t, member, "import", []any{option}, attached)); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.kinds, []string{"defer", "edit"}) {
		t.Fatalf("responses = %q", f.kinds)
	}
	for id := range a.pending.m {
		return f.last(t), id
	}
	t.Fatalf("nothing is pending: %s", *f.last(t).Content)
	return discord.MessageUpdate{}, ""
}

// attached reads a reply's only file.
func attached(t *testing.T, files []*discord.File) string {
	t.Helper()
	if len(files) != 1 {
		t.Fatalf("%d files, want 1", len(files))
	}
	raw, err := io.ReadAll(files[0].Reader)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// checkAttachments checks the request bodies m makes, for an edit and for a response: Discord only
// attaches the uploaded files they list, and drops the message's other files.
func checkAttachments(t *testing.T, m discord.MessageUpdate, files int) {
	t.Helper()
	edit, err := m.ToBody()
	if err != nil {
		t.Fatal(err)
	}
	response, err := discord.InteractionResponse{Type: discord.InteractionResponseTypeUpdateMessage, Data: m}.ToBody()
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]string, files)
	for i := range ids {
		ids[i] = fmt.Sprintf(`{"id":%d}`, i)
	}
	want := `"attachments":[` + strings.Join(ids, ",") + `]`
	for name, body := range map[string]any{"edit": edit, "response": response} {
		var raw string
		if parts, ok := body.(*discord.MultipartBuffer); ok {
			raw = parts.Buffer.String()
		} else {
			raw = string(mustJSON(t, body))
		}
		if !strings.Contains(raw, want) || strings.Count(raw, `name="files[`) != files {
			t.Errorf("the body of the %s doesn't have %s and %d files:\n%.2000s", name, want, files, raw)
		}
	}
}

func checkLength(t *testing.T, content string) {
	t.Helper()
	if n := utf8.RuneCountInString(content); n > maxReplyLen {
		t.Errorf("the reply is %d characters, more than Discord takes", n)
	}
}

func TestLongImportListsEverythingInAFile(t *testing.T) {
	st := openTestStore(t)
	err := st.ImportSettings(t.Context(), importGuild, func(_ *store.Settings, ts *[]store.Tally) error {
		*ts = []store.Tally{{Name: "gone_tally", Words: []store.Word{{Text: "x"}}, Reaction: "👀"}}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var file, wantIgnored strings.Builder
	file.WriteString("format = 1\nenabled = false\n")
	for i := range 80 {
		key := fmt.Sprintf("unknown_key_number_%02d", i)
		fmt.Fprintf(&file, "%s = 1\n", key)
		fmt.Fprintf(&wantIgnored, "`%s`", key)
		if i < 79 {
			wantIgnored.WriteString(", ")
		}
	}
	for i := range 25 {
		fmt.Fprintf(&file, "[[tallies]]\nname = \"a_tally_with_quite_a_long_name%02d\"\nreaction = \"🎉\"\nwords = { word = [\"x\"] }\n", i)
	}
	a := testAdmin(st, file.String())
	preview, id := importPending(t, a, testMember(discord.PermissionManageMessages))
	f := &fakeReplies{}
	if err := a.confirmImport(f.pressEvent(t, testMember(discord.PermissionManageMessages), id)); err != nil {
		t.Fatal(err)
	}
	for name, m := range map[string]discord.MessageUpdate{"preview": preview, "result": f.last(t)} {
		t.Run(name, func(t *testing.T) {
			checkLength(t, *m.Content)
			shown := strings.Split(*m.Content, "\n")
			if len(shown) < 3 || shown[1] != "- Deleted tally **gone\\_tally**, with its counts" {
				t.Errorf("the deletion isn't first: %q", shown)
			}
			if !strings.Contains(*m.Content, "more, in the attached file") {
				t.Errorf("the reply doesn't point to its file: %q", *m.Content)
			}
			all := attached(t, m.Files)
			if !strings.Contains(all, "\n- Deleted tally **gone_tally**, with its counts\n- `enabled`: on → off\n") {
				t.Errorf("the file doesn't start with the changes:\n%s", all)
			}
			for i := range 25 {
				if want := fmt.Sprintf("- New tally **a_tally_with_quite_a_long_name%02d**\n", i); !strings.Contains(all, want) {
					t.Errorf("the file lacks %q", want)
				}
			}
			if want := "Ignored, as this bot doesn't know them: " + wantIgnored.String() + "."; !strings.Contains(all, want) {
				t.Errorf("the file doesn't list every ignored key:\n%s", all)
			}
			checkAttachments(t, m, 1)
		})
	}
	if !strings.HasSuffix(*preview.Content, "**Cancel**.") || len(*preview.Components) != 1 {
		t.Error("the preview lost its buttons or what they do")
	}
	if len(*f.last(t).Components) != 0 {
		t.Error("the result keeps the preview's buttons")
	}
}

// A short reply takes the place of a preview that had a file.
func TestShortImportReplyDropsThePreviewsFile(t *testing.T) {
	checkAttachments(t, importReply([]string{"short"}, nil, "", ""), 0)
}

func TestImportSaysWhenEntriesThatStayAreReordered(t *testing.T) {
	rule := func(user snowflake.ID, reaction string) store.ReactionRule {
		return store.ReactionRule{User: user, Reaction: reaction, Chance: 100}
	}
	a, b, c := rule(5, "🇧🇦🇩"), rule(5, "👀"), rule(6, "👀")
	const moved, added, removed = "Reaction rules: new order", "New reaction to <@6>: 👀 (100%)", "No more reaction to <@6> with 👀"
	for name, tt := range map[string]struct {
		before, after []store.ReactionRule
		want          []string
	}{
		"only the order": {[]store.ReactionRule{a, b}, []store.ReactionRule{b, a}, []string{moved}},
		"and a new one":  {[]store.ReactionRule{a, b}, []store.ReactionRule{b, a, c}, []string{added, moved}},
		"and one gone":   {[]store.ReactionRule{a, c, b}, []store.ReactionRule{b, a}, []string{removed, moved}},
		"new one first":  {[]store.ReactionRule{a, b}, []store.ReactionRule{c, a, b}, []string{added}},
		"first one gone": {[]store.ReactionRule{c, a, b}, []store.ReactionRule{a, b}, []string{removed}},
	} {
		t.Run(name, func(t *testing.T) {
			old, now := store.DefaultSettings(), store.DefaultSettings()
			old.Reactions, now.Reactions = tt.before, tt.after
			if got := describeSettingsImport(old, nil, loadedSettings{settings: now}); !slices.Equal(got, tt.want) {
				t.Errorf("changes = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestImportListsPartialLossesAsDeletions(t *testing.T) {
	old, now := store.DefaultSettings(), store.DefaultSettings()
	old.Exclusions = []store.Exclusion{
		{User: 3, Features: []store.Feature{store.FeatureRedaction}},
		{User: 4, Features: []store.Feature{store.FeatureRedaction, store.FeatureTallies}},
	}
	now.Exclusions = []store.Exclusion{
		{User: 3, Features: []store.Feature{store.FeatureRedaction, store.FeatureTallies}},
		{User: 4, Features: []store.Feature{store.FeatureTallies}},
	}
	old.DossierInterests = []string{"cheese", "tea"}
	now.DossierInterests = old.DossierInterests
	old.DossierExamples = []store.InterestExamples{{Interest: "cheese", Examples: []string{"a"}}, {Interest: "tea", Examples: []string{"b", "c"}}}
	now.DossierExamples = []store.InterestExamples{{Interest: "cheese", Examples: []string{"a", "d"}}, {Interest: "tea", Examples: []string{"b"}}}
	now.Enabled = false
	got := describeSettingsImport(old, nil, loadedSettings{settings: now})
	want := []string{
		"Exclusion of <@4>: redaction, tallies → tallies",
		"Examples of interest **tea**: 2 → 1 (1 removed)",
		"`enabled`: on → off",
		"Exclusion of <@3>: redaction → redaction, tallies",
		"Examples of interest **cheese**: 1 → 2 (1 added)",
	}
	if !slices.Equal(got, want) {
		t.Errorf("changes =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestDataImportListsDeletionsFirst(t *testing.T) {
	cur := store.ServerData{Counts: map[string][]store.TallyCount{
		"js": {{UserID: 5, Count: 1, Last: transferNow}}, "pets": {{UserID: 6, Count: 2, Last: transferNow}},
	}}
	d, err := loadDataFile([]byte(`{"ciabot_data": 1, "pause": "forever", "tallies": [
{"name": "js", "counts": [{"user": "5", "count": 3, "last": 1}]}, {"name": "pets", "counts": []}]}`))
	if err != nil {
		t.Fatal(err)
	}
	got, _ := describeData(cur, d, transferNow)
	if len(got) != 3 || got[0] != "Tally `pets`: its counts for 1 person are cleared" {
		t.Errorf("changes = %q, want the cleared counts first", got)
	}
}

func TestImportListsDeletionsFirst(t *testing.T) {
	old, now := store.DefaultSettings(), store.DefaultSettings()
	old.Reactions = []store.ReactionRule{{User: 1, Reaction: "🧀", Chance: 50}, {User: 2, Reaction: "🍕", Chance: 50}}
	now.Reactions = []store.ReactionRule{{User: 2, Reaction: "🍕", Chance: 60}}
	old.Exclusions = []store.Exclusion{{User: 3, Features: []store.Feature{store.FeatureTallies}}}
	now.Exclusions = []store.Exclusion{{Role: 4, Features: []store.Feature{store.FeatureRedaction}}}
	old.DossierInterests, now.DossierInterests = []string{"cheese"}, []string{"cheese"}
	old.DossierReactions = []store.InterestReaction{{Interest: "cheese", Reaction: "🧀"}}
	old.EmbedFixes, now.EmbedFixes = old.EmbedFixes[:1], nil
	now.Enabled = false
	old.ChannelMode, old.Channels = store.ChannelsDeny, []snowflake.ID{7}
	old.DossierChannels, now.DossierChannels = []snowflake.ID{8, 9}, []snowflake.ID{8}
	old.Words, now.Styles = []store.Word{{Text: "nuke"}}, append(store.DefaultStyles(), "[NEW]")
	got := describeSettingsImport(old, store.DefaultTallies(), loadedSettings{settings: now, hasTallies: true})
	want := []string{
		"Deleted tally **js**, with its counts",
		"No more reaction to <@1> with 🧀",
		"No more exclusion of <@3> from tallies",
		"Channel list: all but 1 channel → every channel",
		"No more reaction for interest **cheese** (🧀)",
		"Dossiers record in: only 2 channels → only 1 channel",
		"No more embed fix for `instagram.com`",
		"Trigger words: 1 → 0 (1 removed)",
		"`enabled`: on → off",
		"Reaction to <@2> with 🍕: 50% → 60%",
		"New exclusion: <@&4> is left out of redaction",
		"Styles: 15 → 16 (1 added)",
	}
	if !slices.Equal(got, want) {
		t.Errorf("changes =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestRefusedChangeAlwaysGetsAReply(t *testing.T) {
	var long, repeated []error
	for i := range 100 {
		long = append(long, fmt.Errorf("redaction_style number %d is wrong", i))
		repeated = append(repeated, errors.New("word is empty"))
	}
	m := failureReply(slog.New(slog.DiscardHandler), "x", "1", rejected(errors.Join(long...)))
	checkLength(t, m.Content)
	if !strings.HasPrefix(m.Content, "Not saved:\n- redaction\\_style number 0 is wrong\n") {
		t.Errorf("reply = %q", m.Content)
	}
	all := attached(t, m.Files)
	if strings.Count(all, "\n- redaction_style number ") != 100 {
		t.Errorf("the file doesn't list every problem:\n%s", all)
	}

	m = failureReply(slog.New(slog.DiscardHandler), "x", "1", rejected(errors.Join(repeated...)))
	if m.Content != "Not saved: word is empty." || len(m.Files) != 0 {
		t.Errorf("reply = %q, want the problem once", m.Content)
	}

	m = failureReply(slog.New(slog.DiscardHandler), "x", "1", userErrorf("%s", strings.Repeat("x", 3000)))
	checkLength(t, m.Content)
	if m.Content == "" || attached(t, m.Files) != strings.Repeat("x", 3000)+"\n" {
		t.Errorf("one long line: reply = %q", m.Content)
	}

	problems := make(fileProblems, 100)
	for i := range problems {
		problems[i] = fmt.Sprintf("problem number %d of the file", i)
	}
	u := importFailure(slog.New(slog.DiscardHandler), 1, problems)
	checkLength(t, *u.Content)
	if all := attached(t, u.Files); strings.Count(all, "\n- problem number ") != 100 {
		t.Errorf("the file doesn't list every problem:\n%s", all)
	}
}

func TestSettingsFileListsAllProblemsAtOnce(t *testing.T) {
	file := `format = 1
enabled = 1
base_chance = "x"
max_chance = 10
bypass_prefix = "` + strings.Repeat("p", 11) + `"
styles = ["a` + "`" + `", 3]
reactions = [{ user = 1, reaction = "no emoji", chance = 200 }]
exclusions = [{ user = 1, features = ["everything", "tallies", "tallies"] }, { role = 1 }, {}]
[words]
word = ["a", "A", " "]
[[tallies]]
name = "BAD NAME"
cooldown = -1
words = { word = 3 }
[[tallies]]
name = "ok"
reaction = "🎉"
`
	raw, err := readSettingsFile([]byte(file))
	if err != nil {
		t.Fatal(err)
	}
	_, err = loadServerSettingsFile(raw, store.DefaultSettings(), store.DefaultTallies(), importGuild)
	var problems fileProblems
	if !errors.As(err, &problems) {
		t.Fatalf("err = %v", err)
	}
	got := strings.Join(problems, "\n")
	for _, want := range []string{
		"`enabled` must be true or false",
		"`base_chance` must be a whole percent",
		"bypass prefix is longer than 10 characters",
		"`styles` must be a list of text",
		"can't contain a backtick",
		"reactions[1]: chance must be 1 through 100",
		"reactions[1]: That doesn't look like an emoji",
		"`exclusions[1].features` has \"everything\", which isn't a feature",
		"`exclusions[1].features` has tallies twice",
		"exclusions[2]: the server's @everyone role can't be excluded",
		"exclusions[3]: needs one non-zero user or role ID",
		`word "A" is listed twice`,
		"`words.word` has a blank word",
		"`tallies[1]` needs `reaction`",
		"`tallies[1].words.word` must be a list of text",
		"cooldown must be 0 to",
		"tally name ",
		"tally ok: a tally needs at least one word",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("problems lack %q", want)
		}
	}
	// What couldn't be read mustn't look like more problems.
	for _, not := range []string{"is below base chance", "a tally needs a reaction", "bad name: a tally needs at least one word"} {
		if strings.Contains(got, not) {
			t.Errorf("problems have %q, which isn't in the file", not)
		}
	}
	if t.Failed() {
		t.Logf("problems:\n%s", got)
	}
}

// A repeat is found next to an entry's own problem, and that problem makes no other.
func TestSettingsFileFindsRepeatsOfBrokenEntries(t *testing.T) {
	for name, tt := range map[string]struct {
		file string
		want []string
	}{
		"reactions": {`reactions = [{ user = 1, reaction = "🎉" }, { user = 1, reaction = "🎉", chance = 0 }]`,
			[]string{"reactions[2]: chance must be 1 through 100", "a user's reaction is listed twice"}},
		"exclusions": {`exclusions = [{ user = 1 }, { user = 1, features = ["bogus"] }]`,
			[]string{"`exclusions[2].features` has \"bogus\", which isn't a feature", "an exclusion is listed twice"}},
		"embed fixes": {`embed_fixes = [{ site = "a.com", host = "b.com" }, { site = "a.com" }]`,
			[]string{"`embed_fixes[2]` needs `host`", "embed-fix site a.com is listed twice"}},
		"interest reactions": {"dossier_interests = ['tea']\ndossier_reactions = [{ interest = 'tea', reaction = '🎉' }, { interest = 'tea' }]",
			[]string{"`dossier_reactions[2]` needs `reaction`", `dossier interest "tea" has two reactions`}},
		"interest examples": {"dossier_interests = ['tea']\ndossier_examples = [{ interest = 'tea', examples = ['a'] }, { interest = 'tea', examples = 3 }]",
			[]string{"`dossier_examples[2].examples` must be a list of text", `dossier interest "tea" has examples twice`}},
	} {
		t.Run(name, func(t *testing.T) {
			raw, err := readSettingsFile([]byte("format = 1\n" + tt.file))
			if err != nil {
				t.Fatal(err)
			}
			_, err = loadSettingsFile(raw, store.DefaultSettings(), nil)
			var problems fileProblems
			if !errors.As(err, &problems) || !slices.Equal(problems, tt.want) {
				t.Errorf("problems = %q, want %q", problems, tt.want)
			}
		})
	}
}

func TestAttachedListFitsInAnUpload(t *testing.T) {
	problems := slices.Repeat(fileProblems{strings.Repeat("ж", 1000)}, 2*maxListFile/2000)
	all := attached(t, importFailure(slog.New(slog.DiscardHandler), 1, problems).Files)
	if len(all) > 9*1024*1024 || !utf8.ValidString(all) || !strings.HasSuffix(all, "too long for a file.\n") {
		t.Errorf("the file has %d bytes and ends with %q", len(all), all[len(all)-60:])
	}
}

func TestDataFileListsAllProblemsAtOnce(t *testing.T) {
	file := `{"ciabot_data": 1, "pause": "soon",
"tallies": [
  {"name": "Bad Name", "counts": [{"user": 5, "count": 0, "last": "x"}, {"user": "7", "count": 1}]},
  {"name": "js", "counts": [{"user": "7", "count": 1, "last": 1}, {"user": "7", "count": 1, "last": 1}]},
  {"counts": 3}],
"raads": [{"user": "0", "score": 999}, {"user": "8"}],
"dossiers": [{"user": "x", "enlisted": -1, "days": [{"day": 1.5, "totals": {"messages": -1, "hours": [1]}}]}]}`
	_, err := loadDataFile([]byte(file), dataDossiers)
	var problems fileProblems
	if !errors.As(err, &problems) {
		t.Fatalf("err = %v", err)
	}
	places := []string{
		"`pause` must be", "`tallies[0].name` must be", "`tallies[0].counts[0].user` must be",
		"`tallies[0].counts[0].count` must be", "`tallies[0].counts[0].last` must be", "`tallies[0].counts[1]` needs `last`",
		"`tallies[1]` counts user 7 twice", "`tallies[2]` needs `name`", "`tallies[2].counts` must be",
		"`raads[0].user` must be", "`raads[0].score` must be", "`raads[1]` needs `score`",
		"`dossiers[0].user` must be", "`dossiers[0].enlisted` must be", "`dossiers[0].days[0].day` must be",
		"`dossiers[0].days[0].totals.messages` must be", "`dossiers[0].days[0].totals.hours` must be",
	}
	for _, want := range places {
		if !slices.ContainsFunc(problems, func(p string) bool { return strings.HasPrefix(p, want) }) {
			t.Errorf("problems lack %q", want)
		}
	}
	if len(problems) != len(places) {
		t.Errorf("%d problems, want %d:\n%s", len(problems), len(places), strings.Join(problems, "\n"))
	}
}

func TestTimesThatCantBeSavedAreRefused(t *testing.T) {
	const ok, tooLate = "253402300799", "253402300800" // the last second of 9999, and the next one
	for name, file := range map[string]string{
		"pause":    `{"ciabot_data": 1, "pause": %s}`,
		"last":     `{"ciabot_data": 1, "tallies": [{"name": "js", "counts": [{"user": "5", "count": 1, "last": %s}]}]}`,
		"enlisted": `{"ciabot_data": 1, "dossiers": [{"user": "5", "enlisted": %s, "days": []}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			// A time in milliseconds is the usual mistake.
			for _, at := range []string{tooLate, "1796126400000", "1e300"} {
				_, err := loadDataFile(fmt.Appendf(nil, file, at), dataDossiers)
				if !errors.As(err, new(fileProblems)) || !strings.Contains(err.Error(), "up to the year 9999") {
					t.Errorf("%s: err = %v, want it refused", at, err)
				}
			}
			d, err := loadDataFile(fmt.Appendf(nil, file, ok), dataDossiers)
			if err != nil {
				t.Fatal(err)
			}
			st := openTestStore(t)
			if _, err := st.EnsureGuild(t.Context(), importGuild); err != nil {
				t.Fatal(err)
			}
			if _, _, err := applyData(t.Context(), st, importGuild, d, transferNow); err != nil {
				t.Fatalf("the last time that's accepted can't be saved: %v", err)
			}
			out, err := dumpData(t.Context(), st, importGuild, transferNow, dataDossiers)
			if err != nil || !bytes.Contains(out, []byte(ok)) {
				t.Errorf("export = %s, %v; want the time in it", out, err)
			}
		})
	}
}

// Imports used to save later times, which must not make the server's own export unusable.
func TestSavedLateTimesAreCapped(t *testing.T) {
	const latest = 253402300799
	late := time.Unix(1796126400000, 0) // milliseconds, read as seconds
	st := openTestStore(t)
	if _, err := st.EnsureGuild(t.Context(), importGuild); err != nil {
		t.Fatal(err)
	}
	_, err := st.ImportData(t.Context(), importGuild, store.DataImport{
		Counts: map[string][]store.TallyCount{"js": {{UserID: 5, Count: 3, Last: late}}},
		Files:  []store.EnlistFile{{User: 5, Enlisted: late}},
	})
	if err != nil {
		t.Fatal(err)
	}
	file, err := dumpData(t.Context(), st, importGuild, transferNow, dataDossiers)
	if err != nil {
		t.Fatal(err)
	}
	im := importer{st: st, guildID: importGuild, content: file, dataKeys: []dataKey{dataDossiers}}
	if changes, _, err := im.preview(t.Context(), transferNow); err != nil || len(changes) != 0 {
		t.Errorf("importing its own export: %q, %v; want no changes\n%s", changes, err, file)
	}

	s := &syncer{st: st, guild: importGuild, dossiers: true}
	counts, _, err := s.event(t.Context(), store.Change{Kind: store.ChangeCounts, Tally: "js"}, transferNow)
	if err != nil || counts["counts"].([]dataCount)[0].Last != latest {
		t.Errorf("counts event = %v, %v", counts, err)
	}
	dossier, _, err := s.event(t.Context(), store.Change{Kind: store.ChangeDossier, User: 5}, transferNow)
	if err != nil || dossier["enlisted"] != int64(latest) {
		t.Errorf("dossier event = %v, %v", dossier, err)
	}
}

// In a zone ahead of UTC, the last accepted second is already in the year 10000, which can't be saved.
func TestFileTimesAreInUTC(t *testing.T) {
	at, ok := unixTime(json.Number("253402300799"))
	if !ok || at.Location() != time.UTC {
		t.Errorf("unixTime = %v, %v; want it in UTC", at, ok)
	}
}

func TestExportTooBigToImportSaysSo(t *testing.T) {
	st := openTestStore(t)
	err := st.ImportSettings(t.Context(), importGuild, func(s *store.Settings, _ *[]store.Tally) error {
		for i := range store.MaxWords {
			s.Words = append(s.Words, store.Word{Text: fmt.Sprintf("%04d%s", i, strings.Repeat("語", store.MaxWordLen-4))})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	const warning = "**The settings file can't be imported as it is:** it's "
	for _, data := range []bool{false, true} {
		m, err := exportMessage(t.Context(), st, importGuild, "x", data, transferNow)
		if err != nil {
			t.Fatal(err)
		}
		if raw, _ := io.ReadAll(m.Files[0].Reader); len(raw) > maxSettingsFile {
			// what the warning is about
			if _, err := readSettingsFile(raw); err == nil {
				t.Error("the file can be imported")
			}
		} else {
			t.Fatalf("the file is only %d bytes", len(raw))
		}
		if !strings.Contains(m.Content, warning) || !strings.Contains(m.Content, "at most 256 KB") {
			t.Errorf("data %v: content = %q, want a warning", data, m.Content)
		}
		checkLength(t, m.Content)
	}
	if m, err := exportMessage(t.Context(), st, 5, "x", true, transferNow); err != nil || strings.Contains(m.Content, "can't be imported") {
		t.Errorf("a small export: content = %q, %v; want no warning", m.Content, err)
	}
}

func TestExportDefersItsReply(t *testing.T) {
	f := &fakeReplies{}
	option := map[string]any{"name": "data", "type": 5, "value": true}
	a := testAdmin(openTestStore(t), "")
	if err := a.export(f.commandEvent(t, testMember(discord.PermissionManageMessages), "export", []any{option}, nil)); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.kinds, []string{"defer", "edit"}) {
		t.Errorf("responses = %q, want the reply deferred before the files are made", f.kinds)
	}
	checkAttachments(t, f.last(t), 2)
}

func TestConfirmChecksPermissionsAgain(t *testing.T) {
	manage := discord.PermissionManageMessages
	for name, tt := range map[string]struct {
		before, after map[string]any
		want          bool
	}{
		"still a mod":                  {testMember(manage), testMember(manage), true},
		"lost Manage Messages":         {testMember(manage, "7"), testMember(0, "7"), false},
		"let in by a role":             {testMember(0, "7"), testMember(0, "7", "8"), true},
		"lost the role":                {testMember(0, "7", "8"), testMember(0, "8"), false},
		"lost the role, now an admin":  {testMember(0, "7"), testMember(discord.PermissionAdministrator), true},
		"administrator implies manage": {testMember(discord.PermissionAdministrator), testMember(0), false},
	} {
		t.Run(name, func(t *testing.T) {
			st := openTestStore(t)
			a := testAdmin(st, "format = 1\nenabled = false\n")
			_, id := importPending(t, a, tt.before)
			f := &fakeReplies{}
			if err := a.confirmImport(f.pressEvent(t, tt.after, id)); err != nil {
				t.Fatal(err)
			}
			s, _ := serverState(t, st, importGuild)
			if imported := !s.Enabled; imported != tt.want {
				t.Errorf("imported = %v, want %v", imported, tt.want)
			}
			if refused := strings.Contains(*f.last(t).Content, "no longer allowed"); refused == tt.want {
				t.Errorf("reply = %q", *f.last(t).Content)
			}
		})
	}
}

func TestConfirmSaysWhenTheServerChanged(t *testing.T) {
	const said = "The server changed after the preview"
	for name, tt := range map[string]struct {
		file   string
		change func(*testing.T, *store.Store)
		want   string
	}{
		"nothing changed": {"format = 1\nenabled = false\n", func(*testing.T, *store.Store) {}, "Imported **f.toml**:\n- `enabled`: on → off"},
		"settings": {"format = 1\nbase_chance = 30\n", func(t *testing.T, st *store.Store) {
			if _, err := st.UpdateSettings(t.Context(), importGuild, func(s *store.Settings) error { s.BaseChance = 25; return nil }); err != nil {
				t.Fatal(err)
			}
		}, "- `base_chance`: 25 → 30"},
		"counts": {`{"ciabot_data": 1, "tallies": [{"name": "js", "counts": [{"user": "5", "count": 9, "last": 1}]}]}`, func(t *testing.T, st *store.Store) {
			if _, _, err := st.Increment(t.Context(), importGuild, "js", 6, transferNow, 0); err != nil {
				t.Fatal(err)
			}
		}, "- Tally `js`: counts for 1 person replace the counts for 1 person"},
	} {
		t.Run(name, func(t *testing.T) {
			st := openTestStore(t)
			if _, err := st.EnsureGuild(t.Context(), importGuild); err != nil {
				t.Fatal(err)
			}
			a := testAdmin(st, tt.file)
			_, id := importPending(t, a, testMember(discord.PermissionManageMessages))
			tt.change(t, st)
			f := &fakeReplies{}
			if err := a.confirmImport(f.pressEvent(t, testMember(discord.PermissionManageMessages), id)); err != nil {
				t.Fatal(err)
			}
			got := *f.last(t).Content
			if !strings.Contains(got, tt.want) || strings.Contains(got, said) != (name != "nothing changed") {
				t.Errorf("reply = %q, want it with %q", got, tt.want)
			}
		})
	}
}

func TestImportButtonsActOnce(t *testing.T) {
	st := openTestStore(t)
	a := testAdmin(st, "format = 1\nenabled = false\n")
	member := testMember(discord.PermissionManageMessages)
	_, id := importPending(t, a, member)
	f := &fakeReplies{}
	presses := make([]*handler.ComponentEvent, 8)
	for i := range presses {
		presses[i] = f.pressEvent(t, member, id)
	}
	var wg sync.WaitGroup
	for _, e := range presses {
		wg.Go(func() {
			if err := a.confirmImport(e); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if len(f.updates) != 1 || !strings.HasPrefix(*f.last(t).Content, "Imported **f.toml**:") {
		t.Errorf("%d replies, last %q; want only the import's", len(f.updates), *f.last(t).Content)
	}
	// Cancel after Import mustn't say that nothing changed.
	if err := a.cancelImport(f.pressEvent(t, member, id)); err != nil {
		t.Fatal(err)
	}
	if len(f.updates) != 1 {
		t.Errorf("cancel after import replied %q", *f.last(t).Content)
	}
	if err := a.cancelImport(f.pressEvent(t, member, "unknown")); err != nil || !strings.HasPrefix(*f.last(t).Content, "This import has expired.") {
		t.Errorf("cancel: %v, %q", err, *f.last(t).Content)
	}
}

// While Import can't be acknowledged, nothing is saved and either button can be pressed again.
func TestImportPressThatCantBeAcknowledged(t *testing.T) {
	broken := errors.New("unknown interaction")
	member := testMember(discord.PermissionManageMessages)
	for name, tt := range map[string]struct {
		again func(admin, *handler.ComponentEvent) error
		want  string
		saved bool
	}{
		"import again": {admin.confirmImport, "Imported **f.toml**:", true},
		"cancel":       {admin.cancelImport, "Not imported. Nothing changed.", false},
	} {
		t.Run(name, func(t *testing.T) {
			st := openTestStore(t)
			a := testAdmin(st, "format = 1\nenabled = false\n")
			_, id := importPending(t, a, member)
			f := &fakeReplies{fail: map[string]error{"defer": broken}}
			if err := a.confirmImport(f.pressEvent(t, member, id)); !errors.Is(err, broken) {
				t.Fatalf("err = %v, want the failed acknowledgement", err)
			}
			if s, _ := serverState(t, st, importGuild); !s.Enabled {
				t.Error("the import was saved without a reply")
			}
			f.fail = nil
			if err := tt.again(a, f.pressEvent(t, member, id)); err != nil {
				t.Fatal(err)
			}
			if got := *f.last(t).Content; !strings.HasPrefix(got, tt.want) {
				t.Errorf("reply = %q, want %q", got, tt.want)
			}
			if s, _ := serverState(t, st, importGuild); s.Enabled == tt.saved {
				t.Errorf("saved = %v, want %v", !s.Enabled, tt.saved)
			}
		})
	}
}

// When a reply that takes the buttons away can't be sent, they still get an answer.
func TestButtonsLeftByAFailedReplyAnswer(t *testing.T) {
	broken := errors.New("bad gateway")
	member := testMember(discord.PermissionManageMessages)
	const ran = "This import already ran."
	for name, tt := range map[string]struct {
		fail  string
		first func(admin, *handler.ComponentEvent) error
		by    map[string]any
		// afterImport and afterCancel are the replies to the next press.
		afterImport, afterCancel string
	}{
		"import":            {"edit", admin.confirmImport, member, ran, ran},
		"cancel":            {"update", admin.cancelImport, member, "Imported **f.toml**:", "Not imported. Nothing changed."},
		"no longer allowed": {"update", admin.confirmImport, testMember(0), "Imported **f.toml**:", "Not imported. Nothing changed."},
	} {
		for button, press := range map[string]func(admin, *handler.ComponentEvent) error{"import": admin.confirmImport, "cancel": admin.cancelImport} {
			t.Run(name+", then "+button, func(t *testing.T) {
				a := testAdmin(openTestStore(t), "format = 1\nenabled = false\n")
				_, id := importPending(t, a, member)
				f := &fakeReplies{fail: map[string]error{tt.fail: broken}}
				if err := tt.first(a, f.pressEvent(t, tt.by, id)); !errors.Is(err, broken) {
					t.Fatalf("err = %v, want the failed reply", err)
				}
				f.fail = nil
				if err := press(a, f.pressEvent(t, member, id)); err != nil {
					t.Fatal(err)
				}
				want := tt.afterImport
				if button == "cancel" {
					want = tt.afterCancel
				}
				if got := *f.last(t).Content; !strings.HasPrefix(got, want) {
					t.Errorf("reply = %q, want %q", got, want)
				}
			})
		}
	}
}

func TestExclusionFeaturesInFiles(t *testing.T) {
	st := openTestStore(t)
	reversed := store.Features()
	slices.Reverse(reversed)
	err := st.ImportSettings(t.Context(), importGuild, func(s *store.Settings, _ *[]store.Tally) error {
		s.Exclusions = []store.Exclusion{{User: 5, Features: reversed}}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	file := exportFiles(t, st, importGuild, false)[settingsFileName]
	var names []string
	for _, f := range store.Features() {
		names = append(names, fmt.Sprintf("%q", string(f)))
	}
	if want := "features = [" + strings.Join(names, ", ") + "]"; !bytes.Contains(file, []byte(want)) {
		t.Errorf("the export lacks %s:\n%s", want, file)
	}
	if changes, _, err := (importer{st: st, guildID: importGuild, content: file}).preview(t.Context(), transferNow); err != nil || len(changes) != 0 {
		t.Errorf("importing the export: %q, %v; want no changes", changes, err)
	}
	for _, entry := range []string{
		`{ user = 5, features = ["everything"] }`, `{ user = 5, features = ["Tallies"] }`, `{ user = 5, features = [] }`,
		`{ role = 1, features = ["tallies"] }`, // @everyone: the server's own ID
	} {
		im := importer{st: st, guildID: importGuild, content: []byte("format = 1\nexclusions = [" + entry + "]\n"), hasRole: func(snowflake.ID) bool { return true }}
		if _, _, err := im.preview(t.Context(), transferNow); !errors.As(err, new(fileProblems)) {
			t.Errorf("%s: err = %v, want it refused", entry, err)
		}
	}
}

func TestPlainTextUndoesEscapeMarkdown(t *testing.T) {
	for _, s := range []string{"a_b*c", `back\slash`, `\_`, "tail\\", "~~x~~ |y| > z", "plain", "[x](y) #1 - 2"} {
		if got := plainText(escapeMarkdown(s)); got != s {
			t.Errorf("plainText(escapeMarkdown(%q)) = %q", s, got)
		}
	}
	if got := plainText("`a\\_b` c\\_d"); got != "`a\\_b` c_d" {
		t.Errorf("plainText changed what's in backticks: %q", got)
	}
}
