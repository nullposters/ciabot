package bot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/snowflake/v2"

	"github.com/nullposters/ciabot/impl/go/internal/config"
	"github.com/nullposters/ciabot/impl/go/internal/store"
)

const dossierCasesPath = "../../../../spec/cases/dossiers.json"

type interestCase struct {
	Name      string   `json:"name"`
	Interests []string `json:"interests"`
}

// TestSharedDossierCases runs every case in spec/cases/dossiers.json.
func TestSharedDossierCases(t *testing.T) {
	var cases struct {
		Version int                      `json:"version"`
		BuiltIn []store.InterestExamples `json:"built_in_interests"`
		Files   []json.RawMessage        `json:"files"`
		Closest []struct {
			interestCase
			Scores []float64 `json:"scores"`
			Want   *string   `json:"want"`
		} `json:"closest"`
		Invalid       []interestCase `json:"invalid_interests"`
		Valid         []interestCase `json:"valid_interests"`
		SettingsFiles []struct {
			Name       string              `json:"name"`
			Before     string              `json:"before"`
			File       string              `json:"file"`
			Invalid    bool                `json:"invalid"`
			Want       map[string]any      `json:"want"`
			LeftOut    []string            `json:"left_out"`
			ExamplesOf map[string][]string `json:"examples_of"`
		} `json:"settings_files"`
	}
	readCases(t, dossierCasesPath, &cases)
	if cases.Version != 1 {
		t.Fatalf("unsupported version %d", cases.Version)
	}

	var builtIn []store.InterestExamples
	for _, i := range store.BuiltInInterests() {
		builtIn = append(builtIn, store.InterestExamples{Interest: i.Name, Examples: i.Examples})
	}
	if !reflect.DeepEqual(builtIn, cases.BuiltIn) {
		t.Errorf("built-in interests = %v, want %v", builtIn, cases.BuiltIn)
	}

	for _, raw := range cases.Files {
		runDossierFileCase(t, raw)
	}
	for _, c := range cases.Closest {
		t.Run("closest/"+c.Name, func(t *testing.T) {
			got := closestInterest(c.Scores)
			switch {
			case c.Want == nil && got >= 0:
				t.Errorf("interest = %s, want none", c.Interests[got])
			case c.Want != nil && (got < 0 || c.Interests[got] != *c.Want):
				t.Errorf("interest = %d, want %s", got, *c.Want)
			}
		})
	}
	for want, list := range map[bool][]interestCase{false: cases.Invalid, true: cases.Valid} {
		for _, c := range list {
			t.Run("interests/"+c.Name, func(t *testing.T) {
				s := store.DefaultSettings()
				s.DossierInterests = c.Interests
				if err := s.Validate(); (err == nil) != want {
					t.Errorf("valid = %t (%v), want %t", err == nil, err, want)
				}
			})
		}
	}

	for _, c := range cases.SettingsFiles {
		t.Run("settings/"+c.Name, func(t *testing.T) {
			load := func(file string, cur store.Settings) (loadedSettings, error) {
				raw, err := readSettingsFile([]byte(file))
				if err != nil {
					return loadedSettings{}, err
				}
				return loadSettingsFile(raw, cur, nil)
			}
			cur := store.DefaultSettings()
			if c.Before != "" {
				before, err := load(c.Before, cur)
				if err != nil {
					t.Fatalf("before was refused: %v", err)
				}
				cur = before.settings
			}
			got, err := load(c.File, cur)
			if c.Invalid {
				if !errors.As(err, new(fileProblems)) {
					t.Errorf("error = %v, want the file refused", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("the file was refused: %v", err)
			}
			out, err := dumpSettings(got.settings, nil, "")
			if err != nil {
				t.Fatal(err)
			}
			var exported map[string]any
			if _, err := toml.Decode(string(out), &exported); err != nil {
				t.Fatal(err)
			}
			settings := asJSON(t, exported).(map[string]any)
			for key, want := range c.Want {
				if !reflect.DeepEqual(settings[key], want) {
					t.Errorf("%s = %v, want %v", key, settings[key], want)
				}
			}
			if !slices.Equal(got.leftOut, c.LeftOut) {
				t.Errorf("left out = %q, want %q", got.leftOut, c.LeftOut)
			}
			interests := got.settings.Interests()
			for name, want := range c.ExamplesOf {
				if i := store.FindInterest(interests, name); i < 0 || !slices.Equal(interests[i].Examples, want) {
					t.Errorf("examples of %s = %v, want %q", name, interests, want)
				}
			}
		})
	}
}

func runDossierFileCase(t *testing.T, raw json.RawMessage) {
	var c struct {
		Name        string   `json:"name"`
		Agent       string   `json:"agent"`
		DisplayName string   `json:"display_name"`
		Days        int      `json:"days_enlisted"`
		Interests   []string `json:"interests"`
		TopicModel  string   `json:"topic_model"`
		TopTally    []any    `json:"top_tally"`
		Want        string   `json:"want"`
		Totals      struct {
			Messages   int                  `json:"messages"`
			Scored     int                  `json:"scored"`
			Redactions int                  `json:"redactions"`
			Hours      map[string]int       `json:"hours"`
			Interests  map[string]int       `json:"interests"`
			Channels   map[snowflake.ID]int `json:"channels"`
			Replies    map[snowflake.ID]int `json:"replies"`
		} `json:"totals"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		t.Fatal(err)
	}
	t.Run("file/"+c.Name, func(t *testing.T) {
		v := enlistFileView{
			User: mustID(t, c.Agent), Name: c.DisplayName, Days: c.Days, ModelState: c.TopicModel,
			Interests: c.Interests,
			Totals: store.EnlistTotals{
				Messages: c.Totals.Messages, Scored: c.Totals.Scored, Redactions: c.Totals.Redactions,
				Interests: c.Totals.Interests, Channels: c.Totals.Channels, Replies: c.Totals.Replies,
			},
		}
		for _, i := range store.BuiltInInterests() {
			v.Interests = append(v.Interests, i.Name)
		}
		for hour, n := range c.Totals.Hours {
			h, err := strconv.Atoi(hour)
			if err != nil {
				t.Fatal(err)
			}
			v.Totals.Hours[h] = n
		}
		if len(c.TopTally) == 2 {
			v.TopTally, v.TopTallyCount = c.TopTally[0].(string), int(c.TopTally[1].(float64))
		}
		if got := v.render(); got != c.Want {
			t.Errorf("file:\n%s\nwant:\n%s", got, c.Want)
		}
	})
}

func TestEnlistFileCommasForAssociates(t *testing.T) {
	v := enlistFileView{Name: "a", Totals: store.EnlistTotals{Messages: 2000, Replies: map[snowflake.ID]int{5: 1204}}}
	if got := v.render(); !strings.Contains(got, "• Known associates: <@5> (1,204)\n") {
		t.Errorf("file:\n%s", got)
	}
}

// checkDossiers compares an export's dossiers with a shared case's, which may leave out totals.
func checkDossiers(t *testing.T, export []byte, want []any) {
	t.Helper()
	var got struct {
		Dossiers []any `json:"dossiers"`
	}
	if err := json.Unmarshal(export, &got); err != nil {
		t.Fatal(err)
	}
	normal := func(files []any) map[string]any {
		out := map[string]any{}
		for _, f := range files {
			f := f.(map[string]any)
			days := map[float64]any{}
			for _, d := range f["days"].([]any) {
				d := d.(map[string]any)
				days[d["day"].(float64)] = d["totals"]
			}
			out[f["user"].(string)] = []any{math.Floor(f["enlisted"].(float64)), days}
		}
		return out
	}
	if g, w := normal(got.Dossiers), normal(want); !reflect.DeepEqual(g, w) {
		t.Errorf("dossiers = %v, want %v", g, w)
	}
}

// --- recording ---

type enlistHarness struct {
	*harness
	st        *store.Store
	recorder  *enlistRecorder
	reactions *fakeReactions
	analyzer  *fakeAnalyzer
}

// newEnlistHarness is a pipeline that records, with testAuthor enlisted and dossiers on.
func newEnlistHarness(t *testing.T, ch channelInfo) *enlistHarness {
	h := &enlistHarness{harness: newHarness(t, ch), st: openTestStore(t), reactions: &fakeReactions{}}
	h.analyzer = &fakeAnalyzer{scores: map[string]float64{"pets": 0.6, "food": 0.6, "music": 0.2}}
	h.settings.s.DossiersEnabled = true
	h.recorder = &enlistRecorder{
		st: h.st, api: h.reactions, channels: h.p.channels, model: fakeModel(h.analyzer), now: h.p.now, log: h.p.log,
	}
	h.p.hooks = append(h.p.hooks, h.recorder.hook)
	if _, err := h.st.Enlist(t.Context(), testGuild, testAuthor, h.p.now()); err != nil {
		t.Fatal(err)
	}
	return h
}

// sent is a message sent at the harness's time.
func (h *enlistHarness) sent(content string) discord.Message {
	m := message(content)
	m.CreatedAt = h.p.now()
	return m
}

func (h *enlistHarness) totals(t *testing.T) store.EnlistTotals {
	t.Helper()
	f, err := h.st.EnlistFile(t.Context(), testGuild, testAuthor)
	if err != nil {
		t.Fatal(err)
	}
	return f.Totals(h.p.now())
}

func TestEnlistRecordsMessage(t *testing.T) {
	ch := allPerms()
	ch.ThreadID, ch.WebhookChannelID = testChannel, 777 // a thread of 777
	h := newEnlistHarness(t, ch)
	h.settings.s.Enabled = false // recording ignores it
	h.settings.s.DossierChannels = []snowflake.ID{777}
	m := h.sent("my cat sleeps")
	replied := snowflake.ID(5)
	m.Type = discord.MessageTypeReply
	m.MessageReference = &discord.MessageReference{MessageID: &replied}
	m.ReferencedMessage = &discord.Message{ID: replied, Author: discord.User{ID: 888}}
	h.run(m)
	h.run(m) // the gateway can deliver a message twice

	want := store.EnlistTotals{
		Messages: 1, Scored: 1, Interests: map[string]int{"food": 1}, // before pets in the list, so it wins the tie
		Channels: map[snowflake.ID]int{777: 1}, Replies: map[snowflake.ID]int{888: 1},
	}
	want.Hours[12] = 1
	if got := h.totals(t); !reflect.DeepEqual(got, want) {
		t.Errorf("totals = %+v, want %+v", got, want)
	}
}

func TestEnlistReplies(t *testing.T) {
	webhook := snowflake.ID(9)
	for name, to := range map[string]*discord.Message{
		"unknown":  nil,
		"a replay": {Author: discord.User{ID: webhook}, WebhookID: &webhook},
		"themself": {Author: discord.User{ID: testAuthor}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newEnlistHarness(t, allPerms())
			m := h.sent("same")
			replied := snowflake.ID(5)
			m.Type, m.MessageReference, m.ReferencedMessage = discord.MessageTypeReply, &discord.MessageReference{MessageID: &replied}, to
			h.run(m)
			if got := h.totals(t); got.Messages != 1 || len(got.Replies) != 0 || got.Scored != 0 {
				t.Errorf("totals = %+v, want an unscored message without a reply", got)
			}
		})
	}
}

func TestEnlistRecordsRedactionAndReactsToReplay(t *testing.T) {
	h := newEnlistHarness(t, allPerms())
	h.settings.s.DossierReactions = []store.InterestReaction{{Interest: "food", Reaction: "🧀"}}
	h.settings.s.ReactionsEnabled = false
	h.settings.s.Exclusions = []store.Exclusion{{User: testAuthor, Features: []store.Feature{store.FeatureReactions}}}
	out := h.run(h.sent("a bomb appeared"))
	if out.Replay == nil {
		t.Fatalf("not redacted: %+v\n%s", out, h.logs)
	}
	if got := h.totals(t); got.Redactions != 1 || got.Messages != 1 {
		t.Errorf("totals = %+v, want 1 redaction", got)
	}
	if want := []reacted{{testChannel, out.Replay.ID, apiEmoji("🧀")}}; !slices.Equal(h.reactions.got, want) {
		t.Errorf("reactions = %v, want %v", h.reactions.got, want)
	}
	if strings.Contains(h.logs.String(), "appeared") {
		t.Errorf("message text in the log:\n%s", h.logs)
	}
}

func TestEnlistModelNotReady(t *testing.T) {
	for name, change := range map[string]func(*enlistHarness){
		"off":  func(h *enlistHarness) { h.recorder.model = nil },
		"down": func(h *enlistHarness) { h.analyzer.down = true },
		"slow": func(h *enlistHarness) { h.analyzer.delay = time.Minute },
	} {
		t.Run(name, func(t *testing.T) {
			h := newEnlistHarness(t, allPerms())
			change(h)
			start := time.Now()
			if out := h.run(h.sent("a bomb appeared")); out.Replay == nil {
				t.Fatal("not redacted")
			}
			if took := time.Since(start); took > 10*topicTimeout {
				t.Errorf("recording took %v", took)
			}
			if got := h.totals(t); got.Messages != 1 || got.Redactions != 1 || got.Scored != 0 || len(got.Interests) != 0 {
				t.Errorf("totals = %+v, want an unscored redacted message", got)
			}
		})
	}
}

func TestEnlistDoesNotRecord(t *testing.T) {
	for name, change := range map[string]func(*enlistHarness){
		"dossiers off":     func(h *enlistHarness) { h.settings.s.DossiersEnabled = false },
		"another bot acts": func(h *enlistHarness) { h.p.acts = func(incoming) bool { return false } },
		"another channel":  func(h *enlistHarness) { h.settings.s.DossierChannels = []snowflake.ID{5} },
		"excluded": func(h *enlistHarness) {
			h.settings.s.Exclusions = []store.Exclusion{{User: testAuthor, Features: []store.Feature{store.FeatureDossiers}}}
		},
		"outside everything": func(h *enlistHarness) {
			h.settings.s.ChannelMode, h.settings.s.Channels, h.settings.s.ChannelsCover = store.ChannelsAllow, []snowflake.ID{5}, "everything"
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newEnlistHarness(t, allPerms())
			change(h)
			h.run(h.sent("my cat sleeps"))
			if got := h.totals(t); got.Messages != 0 {
				t.Errorf("recorded %+v", got)
			}
		})
	}
	t.Run("not enlisted", func(t *testing.T) {
		h := newEnlistHarness(t, allPerms())
		if _, err := h.st.DeleteEnlistFile(t.Context(), testGuild, testAuthor); err != nil {
			t.Fatal(err)
		}
		h.run(h.sent("my cat sleeps"))
		if n, err := h.st.EnlistedCount(t.Context(), testGuild); err != nil || n != 0 || len(h.analyzer.asked) != 0 {
			t.Errorf("%d files, %v; scored %v", n, err, h.analyzer.asked)
		}
	})
}

// --- commands ---

func enlistSetup(t *testing.T) (*enlistCommands, *store.Store, func(func(*store.Settings))) {
	t.Helper()
	st := openTestStore(t)
	set := func(change func(*store.Settings)) {
		t.Helper()
		_, err := st.UpdateSettings(t.Context(), testGuild, func(s *store.Settings) error { change(s); return nil })
		if err != nil {
			t.Fatal(err)
		}
	}
	set(func(s *store.Settings) { s.DossiersEnabled = true })
	now := func() time.Time { return transferNow }
	return &enlistCommands{st: st, log: slog.New(slog.DiscardHandler), now: now}, st, set
}

func wantRefused(t *testing.T, what string, err error) {
	t.Helper()
	if !errors.As(err, new(userError)) {
		t.Errorf("%s: error = %v, want it refused with a reason", what, err)
	}
}

func TestEnlistCommands(t *testing.T) {
	ctx := t.Context()
	c, st, set := enlistSetup(t)
	const role = snowflake.ID(66)
	who := enlistPerson{ID: 10, Name: "Agent *Ten*", Roles: []snowflake.ID{role}}

	_, err := c.forget(ctx, testGuild, who.ID)
	wantRefused(t, "forget without a file", err)
	_, noFile := c.view(ctx, testGuild, who)
	wantRefused(t, "view without a file", noFile)

	text, err := c.enlist(ctx, testGuild, who)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"never kept", "older than 90", "anyone in this server can read", "another bot account", "/cia dossier forget"} {
		if !strings.Contains(text, want) {
			t.Errorf("the enlist reply doesn't say %q:\n%s", want, text)
		}
	}
	if len([]rune(text)) > maxReplyLen {
		t.Error("the enlist reply is too long")
	}
	_, err = c.enlist(ctx, testGuild, who)
	wantRefused(t, "enlisting twice", err)

	totals := store.EnlistTotals{Messages: 3, Channels: map[snowflake.ID]int{20: 3}}
	file := store.EnlistFile{User: who.ID, Enlisted: transferNow.AddDate(0, 0, -20), Days: map[int64]store.EnlistTotals{store.EnlistDay(transferNow): totals}}
	if err := st.SetEnlistFile(ctx, testGuild, file); err != nil {
		t.Fatal(err)
	}
	view, err := c.view(ctx, testGuild, who)
	if err != nil || !strings.Contains(view, `AGENT \*TEN\*`) || !strings.Contains(view, "RESTRICTED") ||
		!strings.Contains(view, "not assessed (the topic model is off)") {
		t.Errorf("view = %v\n%s", err, view)
	}

	// Excluded, by their role: the same reply as for someone who never enlisted.
	set(func(s *store.Settings) {
		s.Exclusions = []store.Exclusion{{Role: role, Features: []store.Feature{store.FeatureDossiers}}}
	})
	if _, err := c.view(ctx, testGuild, who); err == nil || err.Error() != noFile.Error() {
		t.Errorf("view of an excluded person = %v, want %v", err, noFile)
	}
	_, err = c.enlist(ctx, testGuild, enlistPerson{ID: 11, Roles: []snowflake.ID{role}})
	wantRefused(t, "enlisting while excluded", err)

	set(func(s *store.Settings) { s.DossiersEnabled, s.Exclusions = false, nil })
	_, err = c.view(ctx, testGuild, who)
	wantRefused(t, "view while off", err)
	_, err = c.enlist(ctx, testGuild, enlistPerson{ID: 11})
	wantRefused(t, "enlisting while off", err)
	if _, err := c.forget(ctx, testGuild, who.ID); err != nil {
		t.Errorf("forget while off: %v", err)
	}
	if n, err := st.EnlistedCount(ctx, testGuild); err != nil || n != 0 {
		t.Errorf("%d files left, %v", n, err)
	}
}

func TestInterestChanges(t *testing.T) {
	s := store.DefaultSettings()
	do := func(change settingsChange) {
		t.Helper()
		if _, err := change(&s); err != nil {
			t.Fatal(err)
		}
		if err := s.Validate(); err != nil {
			t.Fatal(err)
		}
	}
	refuse := func(what string, change settingsChange) {
		t.Helper()
		c := s
		_, err := change(&c)
		wantRefused(t, what, err)
	}
	do(addInterest(" Zelda ", " hyrule ,, link  and ganon, hyrule", true))
	do(addInterest("elden ring", "", false))
	if want := []store.InterestExamples{{Interest: "Zelda", Examples: []string{"hyrule", "link and ganon"}}}; !reflect.DeepEqual(s.DossierExamples, want) {
		t.Errorf("examples = %v, want %v", s.DossierExamples, want)
	}
	refuse("one already there", addInterest("ZELDA", "", false))
	refuse("a built-in one", addInterest("Pets", "", false))
	refuse("no examples left", addInterest("new", " , ", true))
	refuse("examples of a built-in one", setInterestExamples("pets", "a", true))
	refuse("removing a built-in one", removeInterest("pets"))
	refuse("removing an unknown one", removeInterest("nope"))
	refuse("removing no reaction", setInterestReaction("zelda", "", false))
	refuse("an invalid reaction", setInterestReaction("zelda", "🧀🧀 !", true))

	do(setInterestReaction("PETS", "🐾", true))
	do(setInterestReaction("zelda", "🧀", true))
	if want := []store.InterestReaction{{Interest: "pets", Reaction: "🐾"}, {Interest: "Zelda", Reaction: "🧀"}}; !slices.Equal(s.DossierReactions, want) {
		t.Errorf("reactions = %v, want %v", s.DossierReactions, want)
	}
	if list := interestsList(s).Content; !strings.Contains(list, "link and ganon") || !strings.Contains(list, "🐾") {
		t.Errorf("list:\n%s", list)
	}
	do(setInterestExamples("zelda", "", false))
	do(setInterestExamples("zelda", "triforce", true))
	do(removeInterest("zelda"))
	if len(s.DossierExamples) != 0 || len(s.DossierReactions) != 1 || !slices.Equal(s.DossierInterests, []string{"elden ring"}) {
		t.Errorf("after removing: %+v", s)
	}

	do(addDossierChannel(5))
	refuse("a listed channel", addDossierChannel(5))
	refuse("an unlisted channel", removeDossierChannel(6))
	do(removeDossierChannel(5))
	if text := dossierChannelsText(s); text != "Dossiers record in every channel." {
		t.Errorf("channels: %s", text)
	}
}

// --- files ---

func TestDossierSettingsRoundTripInEveryMode(t *testing.T) {
	file := "format = 1\ndossiers_enabled = true\ndossier_interests = [\"Zelda\"]\ndossier_channels = [30, 20]\n" +
		"[[dossier_examples]]\ninterest = \"zelda\"\nexamples = [\"hyrule\"]\n" +
		"[[dossier_reactions]]\ninterest = \"Zelda\"\nreaction = \"🧀\"\n" +
		"[[dossier_reactions]]\ninterest = \"pets\"\nreaction = \"🐾\"\n"
	st := openTestStore(t)
	// An importer without data keys is a deployment in off or roster mode.
	im := importer{st: st, guildID: 1, name: "f", content: []byte(file), hasChannel: func(id snowflake.ID) bool { return id != 30 }}
	_, notes, err := im.apply(t.Context(), transferNow)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(notes, "\n"), "Left out 1 dossier channel") {
		t.Errorf("notes = %q", notes)
	}
	s, _ := serverState(t, st, 1)
	want := store.DefaultSettings()
	want.DossiersEnabled, want.DossierInterests, want.DossierChannels = true, []string{"Zelda"}, []snowflake.ID{20}
	want.DossierExamples = []store.InterestExamples{{Interest: "Zelda", Examples: []string{"hyrule"}}}
	want.DossierReactions = []store.InterestReaction{{Interest: "Zelda", Reaction: "🧀"}, {Interest: "pets", Reaction: "🐾"}}
	if !s.DossiersEnabled || !reflect.DeepEqual(asSettingsData(s, nil), asSettingsData(want, nil)) {
		t.Errorf("settings = %+v, want %+v", s, want)
	}
}

func TestDataFileDossiersFollowMode(t *testing.T) {
	ctx := t.Context()
	st := openTestStore(t)
	today := store.EnlistDay(transferNow)
	files := []store.EnlistFile{{User: 10, Enlisted: transferNow, Days: map[int64]store.EnlistTotals{
		today:      {Messages: 1, Channels: map[snowflake.ID]int{20: 1}},
		today - 90: {Messages: 5},
	}}}
	if _, err := st.ImportData(ctx, 1, store.DataImport{Files: files, ExactFiles: true}); err != nil {
		t.Fatal(err)
	}
	keys := dataKeys(config.DossiersEnlist)
	export, err := dumpData(ctx, st, 1, transferNow, keys...)
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"", config.DossiersRoster} {
		if out, err := dumpData(ctx, st, 1, transferNow, dataKeys(mode)...); err != nil || bytes.Contains(out, []byte("dossiers")) {
			t.Errorf("mode %q exports dossiers (%v)", mode, err)
		}
		d, err := loadDataFile(export, dataKeys(mode)...)
		if err != nil || d.files != nil || !slices.Contains(d.ignored, "dossiers") {
			t.Errorf("mode %q: files %v, ignored %q, %v", mode, d.files, d.ignored, err)
		}
	}
	im := importer{st: st, guildID: 2, name: "f", content: export, dataKeys: keys}
	if changes, _, err := im.preview(ctx, transferNow); err != nil || !slices.Contains(changes, "Dossiers: 1 file") {
		t.Errorf("preview = %q, %v", changes, err)
	}
	if _, _, err := im.apply(ctx, transferNow); err != nil {
		t.Fatal(err)
	}
	f, err := st.EnlistFile(ctx, 2, 10)
	if err != nil || len(f.Days) != 1 || f.Days[today].Messages != 1 {
		t.Errorf("imported file = %+v, %v, want only today", f, err)
	}
	m, err := exportMessage(ctx, st, 1, "server", true, transferNow, keys...)
	if err != nil || !strings.Contains(m.Content, "people's activity") || !strings.Contains(m.Content, "dossiers") {
		t.Errorf("export reply = %q, %v", m.Content, err)
	}
}

// Pruning runs in every mode, for both kinds of dossiers.
func TestPruneRunsInEveryMode(t *testing.T) {
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "prune.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	old := store.EnlistFile{User: 10, Enlisted: time.Now(), Days: map[int64]store.EnlistTotals{store.EnlistDay(time.Now()) - 90: {Messages: 1}}}
	if err := st.SetEnlistFile(t.Context(), 1, old); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	c := &dossierCollector{store: st, log: slog.New(slog.DiscardHandler)}
	go func() { defer close(done); c.prune(ctx) }()
	defer func() { cancel(); <-done }()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		f, err := st.EnlistFile(t.Context(), 1, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(f.Days) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the old day wasn't deleted")
		}
	}
}
