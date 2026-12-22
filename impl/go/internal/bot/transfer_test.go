package bot

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/disgoorg/snowflake/v2"

	"github.com/nullposters/ciabot/impl/go/internal/store"
)

var transferNow = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

// customServer gives a server settings and tallies that differ from the defaults everywhere.
func customServer(t *testing.T, st *store.Store, guild snowflake.ID) {
	t.Helper()
	err := st.ImportSettings(context.Background(), guild, func(s *store.Settings, ts *[]store.Tally) error {
		s.Enabled = false
		s.BaseChance, s.Escalation, s.MaxChance = 10, 5, 50
		s.BypassPrefix = "!!"
		s.Words = []store.Word{{Text: "nuke"}, {Text: "dirty bomb"}, {Text: "js", Mode: store.MatchSubstring}}
		s.Styles = []string{"[GONE]", "█"}
		s.ChannelMode, s.Channels = store.ChannelsDeny, []snowflake.ID{30, 10}
		s.EmbedsEnabled, s.EmbedsMode = false, store.EmbedsReply
		s.TrackingSticker, s.TrackingStickerChance, s.TrackingStickerCooldown = 70, 25, 3600
		s.EmbedFixes = []store.EmbedFix{{Site: "x.com", Host: "fixupx.com", KeepQuery: true, Upload: true}}
		*ts = []store.Tally{
			{Name: "food", Words: []store.Word{{Text: "pizza"}}, Reaction: "🍕", Header: "Hungry", Cooldown: time.Hour},
			{Name: "js", Words: []store.Word{{Text: "js", Mode: store.MatchSubstring}}, Reaction: "🇧🇦🇩", SkipURLs: true},
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func exportFiles(t *testing.T, st *store.Store, guild snowflake.ID, data bool) map[string][]byte {
	t.Helper()
	m, err := exportMessage(context.Background(), st, guild, "Test server", data, transferNow)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{}
	for _, f := range m.Files {
		raw, err := io.ReadAll(f.Reader)
		if err != nil {
			t.Fatal(err)
		}
		files[f.Name] = raw
	}
	return files
}

func importNow(t *testing.T, st *store.Store, guild snowflake.ID, content []byte) (done, notes []string) {
	t.Helper()
	im := importer{st: st, guildID: guild, name: "file", content: content}
	done, notes, err := im.apply(context.Background(), transferNow)
	if err != nil {
		t.Fatal(err)
	}
	return done, notes
}

func serverState(t *testing.T, st *store.Store, guild snowflake.ID) (store.Settings, []store.Tally) {
	t.Helper()
	s, err := st.Settings(context.Background(), guild)
	if err != nil {
		t.Fatal(err)
	}
	ts, err := st.Tallies(context.Background(), guild)
	if err != nil {
		t.Fatal(err)
	}
	return s, ts
}

func TestSettingsFileRoundTrip(t *testing.T) {
	st := openTestStore(t)
	customServer(t, st, 1)
	if _, err := st.EnsureGuild(context.Background(), 2); err != nil {
		t.Fatal(err)
	}
	files := exportFiles(t, st, 1, false)
	if len(files) != 1 || files[settingsFileName] == nil {
		t.Fatalf("files = %v, want only %s", slices.Collect(mapKeys(files)), settingsFileName)
	}
	file := files[settingsFileName]
	if !strings.HasPrefix(string(file), "# CIABot settings for Test server, exported 2026-12-01 12:00 UTC.\n") {
		t.Errorf("file doesn't start with its header:\n%s", file)
	}

	done, notes := importNow(t, st, 2, file)
	if len(notes) != 0 {
		t.Errorf("notes = %q, want none", notes)
	}
	if len(done) == 0 {
		t.Error("importing into a default server changed nothing")
	}
	wantS, wantT := serverState(t, st, 1)
	gotS, gotT := serverState(t, st, 2)
	slices.Sort(wantS.Channels)
	if !reflect.DeepEqual(gotS, wantS) {
		t.Errorf("settings = %+v, want %+v", gotS, wantS)
	}
	if !reflect.DeepEqual(gotT, wantT) {
		t.Errorf("tallies = %+v, want %+v", gotT, wantT)
	}

	// The same file again changes nothing.
	im := importer{st: st, guildID: 2, content: file}
	if changes, _, err := im.preview(context.Background(), transferNow); err != nil || len(changes) != 0 {
		t.Errorf("preview again = %q, %v; want no changes", changes, err)
	}
}

func TestSettingsImportKeepsAndDeletesCounts(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	customServer(t, st, 1)
	for _, name := range []string{"food", "js"} {
		if _, _, err := st.Increment(ctx, 1, name, 100, transferNow, 0); err != nil {
			t.Fatal(err)
		}
	}
	file := `format = 1
[[tallies]]
name = "js"
reaction = "🎉"
words = { word = ["javascript"] }
[[tallies]]
name = "cats"
reaction = "🐈"
words = { word = ["cat"] }
`
	im := importer{st: st, guildID: 1, content: []byte(file)}
	changes, _, err := im.preview(ctx, transferNow)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"Deleted tally **food**, with its counts", "Changed tally **js** (its counts stay)", "New tally **cats**"}
	if !slices.Equal(changes, want) {
		t.Errorf("changes = %q, want %q", changes, want)
	}
	importNow(t, st, 1, []byte(file))
	if counts, err := st.TallyCounts(ctx, 1, "js"); err != nil || len(counts) != 1 || counts[0].Count != 1 {
		t.Errorf("js counts = %v, %v; want the one count kept", counts, err)
	}
	if _, err := st.TallyCounts(ctx, 1, "food"); err == nil {
		t.Error("food still exists")
	}
	_, ts := serverState(t, st, 1)
	if len(ts) != 2 || ts[0].Name != "cats" || ts[1].Reaction != "🎉" {
		t.Errorf("tallies = %+v", ts)
	}
}

// Stored words keep the order they were added in, across modes, while a file lists them by mode:
// importing a server's own export still changes nothing.
func TestReimportingAnExportChangesNothing(t *testing.T) {
	st := openTestStore(t)
	mixed := []store.Word{{Text: "nuke"}, {Text: "js", Mode: store.MatchSubstring}, {Text: "bomb"}}
	err := st.ImportSettings(context.Background(), 1, func(s *store.Settings, ts *[]store.Tally) error {
		s.Words = mixed
		*ts = []store.Tally{{Name: "mixed", Words: mixed, Reaction: "👀"}}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	file := exportFiles(t, st, 1, false)[settingsFileName]
	im := importer{st: st, guildID: 1, content: file}
	if changes, _, err := im.preview(context.Background(), transferNow); err != nil || len(changes) != 0 {
		t.Errorf("preview = %q, %v; want no changes", changes, err)
	}

	// A word that moves within its mode is still a change.
	moved := strings.ReplaceAll(string(file), `"nuke", "bomb"`, `"bomb", "nuke"`)
	if moved == string(file) {
		t.Fatalf("the file doesn't list the words as expected:\n%s", file)
	}
	im.content = []byte(moved)
	changes, _, err := im.preview(context.Background(), transferNow)
	want := []string{"Trigger words: same ones, new order or spelling", "Changed tally **mixed** (its counts stay)"}
	if err != nil || !slices.Equal(changes, want) {
		t.Errorf("preview = %q, %v; want %q", changes, err, want)
	}
}

func TestSettingsImportDescribesChanges(t *testing.T) {
	st := openTestStore(t)
	if _, err := st.EnsureGuild(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	file := `format = 1
enabled = false
base_chance = 30
bypass_prefix = ""
styles = ["[GONE]"]
channel_mode = "allow"
channels = [10, 20, 30]
embed_fixes = [{ site = "x.com", host = "fixupx.com" }, { site = "example.com", host = "fixexample.com" }]
colour = "blue"
[words]
word = ["nuke"]
`
	im := importer{st: st, guildID: 1, content: []byte(file), hasChannel: func(id snowflake.ID) bool { return id != 20 }}
	changes, notes, err := im.preview(context.Background(), transferNow)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"Styles: 15 → 1 (1 added, 15 removed)",
		"No more embed fix for `instagram.com`",
		"No more embed fix for `twitter.com`",
		"No more embed fix for `tiktok.com`",
		"No more embed fix for `reddit.com`",
		"No more embed fix for `bsky.app`",
		"`enabled`: on → off",
		"`base_chance`: 20 → 30",
		"`bypass_prefix`: `>>` → empty",
		"Channel list: every channel → only 2 channels",
		"Embed fix for `x.com`: `fxtwitter.com` → `fixupx.com`",
		"New embed fix `example.com` → `fixexample.com` (fakes the query)",
		"Trigger words: 0 → 1 (1 added)",
	}
	if !slices.Equal(changes, want) {
		t.Errorf("changes = %q, want %q", changes, want)
	}
	wantNotes := []string{
		"Ignored, as this bot doesn't know them: `colour`.",
		"Left out 1 channel this server doesn't have.",
	}
	if !slices.Equal(notes, wantNotes) {
		t.Errorf("notes = %q, want %q", notes, wantNotes)
	}
}

func TestSettingsImportDropsEveryMissingChannel(t *testing.T) {
	st := openTestStore(t)
	im := importer{
		st: st, guildID: 1,
		content:    []byte("format = 1\nchannel_mode = \"deny\"\nchannels = [10]\n"),
		hasChannel: func(snowflake.ID) bool { return false },
	}
	_, notes, err := im.apply(context.Background(), transferNow)
	if err != nil {
		t.Fatal(err)
	}
	if want := "Left out 1 channel this server doesn't have, which empties the channel list: the agency works everywhere."; !slices.Contains(notes, want) {
		t.Errorf("notes = %q, want %q", notes, want)
	}
	if s, _ := serverState(t, st, 1); s.ChannelMode != store.ChannelsAll || len(s.Channels) != 0 {
		t.Errorf("channels = %q %v, want all", s.ChannelMode, s.Channels)
	}
}

func TestSettingsImportRefusesBadFiles(t *testing.T) {
	st := openTestStore(t)
	customServer(t, st, 1)
	for name, file := range map[string]string{
		"two problems": "format = 1\nenabled = 1\nmax_chance = 101\n",
		"26 tallies":   "format = 1\n" + strings.Repeat("[[tallies]]\nname = \"t\"\nreaction = \"🎉\"\nwords = { word = [\"x\"] }\n", 26),
		"bad reaction": "format = 1\n[[tallies]]\nname = \"a\"\nreaction = \"no\"\nwords = { word = [\"x\"] }\n",
		"bad host":     "format = 1\nembed_fixes = [{ site = \"x.com\", host = \"not a host\" }]\n",
		"too big":      "format = 1\n#" + strings.Repeat("x", maxSettingsFile),
		"not UTF-8":    "format = 1\nbypass_prefix = \"\xff\"\n",
	} {
		t.Run(name, func(t *testing.T) {
			before, beforeT := serverState(t, st, 1)
			_, _, err := importer{st: st, guildID: 1, content: []byte(file)}.apply(context.Background(), transferNow)
			if err == nil {
				t.Fatal("the file was accepted")
			}
			msg := importFailure(slog.New(slog.DiscardHandler), 1, err)
			if msg := *msg.Content; !strings.HasPrefix(msg, "Not imported, nothing changed:\n- ") {
				t.Errorf("reply = %q", msg)
			}
			after, afterT := serverState(t, st, 1)
			if !reflect.DeepEqual(before, after) || !reflect.DeepEqual(beforeT, afterT) {
				t.Error("a refused file changed the server")
			}
		})
	}
	_, _, err := importer{st: st, guildID: 1, content: []byte("format = 1\nenabled = 1\nmax_chance = 101\n")}.preview(context.Background(), transferNow)
	if problems, ok := err.(fileProblems); !ok || len(problems) != 2 {
		t.Errorf("err = %v, want both problems", err)
	}
}

func TestDataFileSizeLimit(t *testing.T) {
	smallest := `{"ciabot_data": 1, "pause": null, "tallies": []}`
	atLimit := smallest + strings.Repeat(" ", maxDataFile-len(smallest))
	if _, err := loadDataFile([]byte(atLimit)); err != nil {
		t.Errorf("a file of exactly %d bytes was refused: %v", maxDataFile, err)
	}
	_, err := loadDataFile([]byte(atLimit + " "))
	if problems, ok := err.(fileProblems); !ok || !slices.Equal(problems, fileProblems{"the file is over 8 MB"}) {
		t.Errorf("a file one byte over: err = %v, want it refused as over 8 MB", err)
	}
}

func TestDataFileRoundTrip(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	customServer(t, st, 1)
	customServer(t, st, 2)
	for _, user := range []snowflake.ID{300, 100} {
		if _, _, err := st.Increment(ctx, 1, "js", user, transferNow, 0); err != nil {
			t.Fatal(err)
		}
	}
	for user, score := range map[snowflake.ID]int{300: 240, 100: 0} {
		if err := st.SetRaads(ctx, 1, user, score); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.SetRaads(ctx, 2, 100, 50); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpdateSettings(ctx, 1, func(s *store.Settings) error {
		s.PausedForever = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	files := exportFiles(t, st, 1, true)
	data := files[dataFileName]
	want := `{
  "ciabot_data": 1,
  "pause": "forever",
  "tallies": [
    {"name":"food","counts":[]},
    {"name":"js","counts":[{"user":"100","count":1,"last":1796126400},{"user":"300","count":1,"last":1796126400}]}
  ],
  "raads": [
    {"user":"100","score":0},
    {"user":"300","score":240}
  ]
}
`
	if string(data) != want {
		t.Errorf("data file =\n%s\nwant\n%s", data, want)
	}
	if !isDataFile(data) || isDataFile(files[settingsFileName]) {
		t.Error("isDataFile can't tell the files apart")
	}

	im := importer{st: st, guildID: 2, content: data}
	changes, notes, err := im.preview(ctx, transferNow)
	if err != nil {
		t.Fatal(err)
	}
	wantChanges := []string{"Pause: none → until resumed", "Tally `js`: counts for 2 people replace the counts for 0 people", "RAADS-R scores: 1 added, 1 replaced"}
	if !slices.Equal(changes, wantChanges) || len(notes) != 0 {
		t.Errorf("preview = %q, %q; want %q", changes, notes, wantChanges)
	}
	importNow(t, st, 2, data)
	if got := exportFiles(t, st, 2, true)[dataFileName]; string(got) != want {
		t.Errorf("after import, data file =\n%s\nwant\n%s", got, want)
	}
	if changes, _, err := im.preview(ctx, transferNow); err != nil || len(changes) != 0 {
		t.Errorf("preview again = %q, %v; want no changes", changes, err)
	}
}

func TestDataImportNotes(t *testing.T) {
	st := openTestStore(t)
	customServer(t, st, 1)
	file := "\xef\xbb\xbf \n" + `{"ciabot_data": 1, "tallies": [{"name": "cats", "counts": []}], "dossiers": [], "colour": 1}`
	changes, notes, err := importer{st: st, guildID: 1, content: []byte(file)}.preview(context.Background(), transferNow)
	if err != nil {
		t.Fatal(err)
	}
	wantNotes := []string{
		"Skipped tally `cats`: this server has none by that name. Import the settings file first.",
		"Ignored, as this bot doesn't know them: `colour`, `dossiers`.",
	}
	if len(changes) != 0 || !slices.Equal(notes, wantNotes) {
		t.Errorf("preview = %q, %q; want no changes and %q", changes, notes, wantNotes)
	}
}

func TestExportWithDataSays(t *testing.T) {
	st := openTestStore(t)
	m, err := exportMessage(context.Background(), st, 1, "x", true, transferNow)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(m.Content, "import the settings file there first, then the data file") || !strings.Contains(m.Content, "activity and scores") {
		t.Errorf("content = %q", m.Content)
	}
	var raw map[string]any
	data, _ := io.ReadAll(m.Files[1].Reader)
	if err := json.Unmarshal(data, &raw); err != nil || raw["pause"] != nil {
		t.Errorf("data file = %s (%v), want no pause", data, err)
	}
}

func TestPendingImports(t *testing.T) {
	var p pendingImports
	id := p.add(pendingImport{userID: 1, expires: transferNow.Add(time.Minute)}, transferNow)
	if _, state := p.take(id, 2, transferNow); state != importGone {
		t.Error("someone else took the import")
	}
	if _, state := p.take(id, 1, transferNow); state != importReady {
		t.Error("its user couldn't take the import")
	}
	if _, state := p.take(id, 1, transferNow); state != importTaken {
		t.Error("the import was taken twice")
	}
	// It stays taken however long it runs, also when another import is added.
	late := transferNow.Add(2 * time.Minute)
	p.add(pendingImport{userID: 1, expires: late}, late)
	if _, state := p.take(id, 1, late); state != importTaken {
		t.Error("an import still running was dropped")
	}
	p.leave(id, importUnanswered)
	if _, state := p.take(id, 1, late); state != importUnanswered {
		t.Error("an import that ran without a reply was forgotten")
	}
	p.add(pendingImport{userID: 1, expires: late}, late)
	if _, ok := p.m[id]; ok {
		t.Error("an import that ran wasn't dropped once it expired")
	}
	id = p.add(pendingImport{userID: 1, expires: transferNow.Add(time.Minute)}, transferNow)
	if _, state := p.take(id, 1, transferNow.Add(2*time.Minute)); state != importGone {
		t.Error("an expired import was taken")
	}
}

func TestFitLines(t *testing.T) {
	lines := []string{strings.Repeat("a", 50), strings.Repeat("b", 50), strings.Repeat("c", 50)}
	if got, all := fitLines(lines, 1000); !all || !slices.Equal(got, lines) {
		t.Errorf("fitLines = %q, want all", got)
	}
	got, all := fitLines(lines, 100)
	if all || len(got) != 2 || got[1] != "…and 2 more, in the attached file" {
		t.Errorf("fitLines = %q", got)
	}
	preview := *importPreview("f", slices.Repeat([]string{strings.Repeat("x", 100)}, 50), nil, "id").Content
	if n := len([]rune(preview)); n > maxReplyLen || !strings.HasSuffix(preview, "**Cancel**.") {
		t.Errorf("preview is %d characters, or lost its last line", n)
	}
}

func mapKeys[V any](m map[string]V) func(func(string) bool) {
	return func(yield func(string) bool) {
		for k := range m {
			if !yield(k) {
				return
			}
		}
	}
}

func TestSettingsImportDropsMissingSticker(t *testing.T) {
	st := openTestStore(t)
	file := []byte("format = 1\ntracking_sticker = 70\ntracking_sticker_chance = 50\n")
	const note = "Left out the tracking sticker: it isn't one of this server's stickers."
	for _, tt := range []struct {
		has  func(snowflake.ID) bool
		want snowflake.ID
	}{
		{func(snowflake.ID) bool { return false }, 0},
		{func(id snowflake.ID) bool { return id == 70 }, 70},
		{nil, 70}, // not known
	} {
		im := importer{st: st, guildID: 1, content: file, hasSticker: tt.has}
		_, notes, err := im.apply(context.Background(), transferNow)
		if err != nil {
			t.Fatal(err)
		}
		if s, _ := serverState(t, st, 1); s.TrackingSticker != tt.want || s.TrackingStickerChance != 50 || slices.Contains(notes, note) != (tt.want == 0) {
			t.Errorf("sticker %d, chance %d, notes %q; want sticker %d", s.TrackingSticker, s.TrackingStickerChance, notes, tt.want)
		}
	}
	// A file without the key leaves the server's sticker alone, whatever the server has.
	im := importer{st: st, guildID: 1, content: []byte("format = 1\nenabled = false\n"), hasSticker: func(snowflake.ID) bool { return false }}
	if _, notes, err := im.apply(context.Background(), transferNow); err != nil || len(notes) != 0 {
		t.Errorf("notes %q, %v; want none", notes, err)
	}
	if s, _ := serverState(t, st, 1); s.TrackingSticker != 70 {
		t.Errorf("sticker = %d, want 70 kept", s.TrackingSticker)
	}
}
