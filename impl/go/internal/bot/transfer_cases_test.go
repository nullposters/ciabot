package bot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/disgoorg/snowflake/v2"

	"github.com/nullposters/ciabot/impl/go/internal/store"
)

// The shared settings file and data file cases (see spec/cases/README.md).
const (
	settingsFileCasesPath = "../../../../spec/cases/settings_file.json"
	dataFileCasesPath     = "../../../../spec/cases/data_file.json"
)

// plannedSettings are the settings of spec section 2.2 this bot hasn't built yet, with their
// issues. A settings file's key for one is ignored here, so a case whose file sets one is
// skipped, and their values in a case's want aren't checked. Remove a key when it's built.
var plannedSettings = map[string]string{
	"random_chance":             "#119",
	"random_word_chance":        "#119",
	"channels_cover":            "#119",
	"tallies_enabled":           "#119",
	"reactions_enabled":         "#119",
	"embeds_mode":               "#110",
	"tracking_sticker":          "#114",
	"tracking_sticker_chance":   "#123",
	"tracking_sticker_cooldown": "#123",
	"reactions":                 "#99",
	"exclusions":                "#135",
	"dossiers_enabled":          "#146",
	"dossier_interests":         "#146",
	"random_mode":               "#156",
}

func readCases(t *testing.T, path string, v any) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading shared cases: %v", err)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		t.Fatalf("parsing shared cases: %v", err)
	}
}

// asJSON is v as encoding/json reads it back, so values from TOML and JSON compare equal.
func asJSON(t *testing.T, v any) any {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// skipPlanned skips a case whose file sets a setting this bot hasn't built.
func skipPlanned(t *testing.T, raw map[string]any) {
	t.Helper()
	for key := range raw {
		if issue, ok := plannedSettings[key]; ok {
			t.Skipf("sets %s, planned in Go (%s)", key, issue)
		}
	}
}

// TestSharedSettingsFileCases runs every case in spec/cases/settings_file.json.
func TestSharedSettingsFileCases(t *testing.T) {
	var cases struct {
		Version int `json:"version"`
		Cases   []struct {
			Name    string `json:"name"`
			File    string `json:"file"`
			Invalid bool   `json:"invalid"`
			Want    *struct {
				Settings map[string]any `json:"settings"`
				Tallies  *[]any         `json:"tallies"`
				Ignored  []string       `json:"ignored"`
			} `json:"want"`
		} `json:"cases"`
	}
	readCases(t, settingsFileCasesPath, &cases)
	if cases.Version != 1 {
		t.Fatalf("unsupported version %d", cases.Version)
	}
	for _, c := range cases.Cases {
		t.Run(c.Name, func(t *testing.T) {
			if c.Invalid == (c.Want != nil) {
				t.Fatal("a case needs exactly one of invalid and want")
			}
			raw, err := readSettingsFile([]byte(c.File))
			if err == nil {
				skipPlanned(t, raw)
				var loaded loadedSettings
				loaded, err = loadSettingsFile(raw, store.DefaultSettings(), store.DefaultTallies())
				if err == nil && !c.Invalid {
					checkLoaded(t, loaded, c.Want.Settings, c.Want.Tallies, c.Want.Ignored)
				}
			}
			switch {
			case c.Invalid && err == nil:
				t.Error("the file was accepted, want it refused")
			case !c.Invalid && err != nil:
				t.Errorf("the file was refused: %v", err)
			case err != nil && !errors.As(err, new(fileProblems)):
				t.Errorf("error %v isn't fileProblems", err)
			}
		})
	}
}

// checkLoaded exports a loaded file, as a new server's, and checks it against a case's want.
func checkLoaded(t *testing.T, l loadedSettings, settings map[string]any, tallies *[]any, ignored []string) {
	t.Helper()
	ts := store.DefaultTallies()
	if l.hasTallies {
		ts = l.tallies
	}
	out, err := dumpSettings(l.settings, ts, "")
	if err != nil {
		t.Fatal(err)
	}
	var exported map[string]any
	if _, err := toml.Decode(string(out), &exported); err != nil {
		t.Fatalf("the export isn't TOML: %v\n%s", err, out)
	}
	got := asJSON(t, exported).(map[string]any)
	for key, want := range settings {
		if _, planned := plannedSettings[key]; planned {
			continue
		}
		if !reflect.DeepEqual(got[key], asJSON(t, want)) {
			t.Errorf("%s = %v, want %v", key, got[key], want)
		}
	}
	if tallies != nil && !reflect.DeepEqual(got["tallies"], asJSON(t, *tallies)) {
		t.Errorf("tallies = %v, want %v", got["tallies"], *tallies)
	}
	gotIgnored := slices.Sorted(slices.Values(l.ignored))
	if !slices.Equal(gotIgnored, ignored) {
		t.Errorf("ignored = %q, want %q", gotIgnored, ignored)
	}
}

type caseCount struct {
	User  string  `json:"user"`
	Count int     `json:"count"`
	Last  float64 `json:"last"`
}

// TestSharedDataFileCases runs every case in spec/cases/data_file.json, but those with dossiers,
// which this bot doesn't have yet (#146).
func TestSharedDataFileCases(t *testing.T) {
	type state struct {
		Pause    any                    `json:"pause"`
		Tallies  map[string][]caseCount `json:"tallies"`
		Dossiers []any                  `json:"dossiers"`
	}
	var cases struct {
		Version int `json:"version"`
		Imports []struct {
			Name   string         `json:"name"`
			Before map[string]any `json:"before"`
			File   map[string]any `json:"file"`
			Now    int64          `json:"now"`
			Want   struct {
				state
				Skipped []string `json:"skipped"`
				Ignored []string `json:"ignored"`
			} `json:"want"`
		} `json:"imports"`
		Invalid []struct {
			Name string         `json:"name"`
			File map[string]any `json:"file"`
			Text *string        `json:"text"`
		} `json:"invalid"`
	}
	readCases(t, dataFileCasesPath, &cases)
	if cases.Version != 1 {
		t.Fatalf("unsupported version %d", cases.Version)
	}
	ctx := context.Background()
	const guild = snowflake.ID(1)
	for _, c := range cases.Imports {
		t.Run(c.Name, func(t *testing.T) {
			_, before := c.Before["dossiers"]
			_, file := c.File["dossiers"]
			if before || file {
				t.Skip("dossiers, planned in Go (#146)")
			}
			st := openTestStore(t)
			seedDataCase(t, st, guild, c.Before)
			now := time.Unix(c.Now, 0)
			d, err := loadDataFile(mustJSON(t, c.File))
			if err != nil {
				t.Fatalf("the file was refused: %v", err)
			}
			var skipped []string
			for _, name := range d.names {
				if _, err := st.TallyCounts(ctx, guild, name); errors.Is(err, store.ErrNotFound) {
					skipped = append(skipped, name)
				}
			}
			if err := applyData(ctx, st, guild, d); err != nil {
				t.Fatal(err)
			}
			out, err := dumpData(ctx, st, guild, now)
			if err != nil {
				t.Fatal(err)
			}
			var got struct {
				Pause   any         `json:"pause"`
				Tallies []dataTally `json:"tallies"`
			}
			if err := json.Unmarshal(out, &got); err != nil {
				t.Fatalf("the export isn't JSON: %v\n%s", err, out)
			}
			if wantPause := floorTime(c.Want.Pause); !reflect.DeepEqual(got.Pause, wantPause) {
				t.Errorf("pause = %v, want %v", got.Pause, wantPause)
			}
			gotTallies := map[string][]caseCount{}
			for _, tally := range got.Tallies {
				counts := []caseCount{}
				for _, cnt := range tally.Counts {
					counts = append(counts, caseCount{cnt.User, cnt.Count, float64(cnt.Last)})
				}
				gotTallies[tally.Name] = counts
			}
			wantTallies := map[string][]caseCount{}
			for name, counts := range c.Want.Tallies {
				counts = slices.Clone(counts)
				for i := range counts {
					counts[i].Last = math.Floor(counts[i].Last)
				}
				slices.SortFunc(counts, func(a, b caseCount) int { return compareIDs(mustID(t, a.User), mustID(t, b.User)) })
				wantTallies[name] = counts
			}
			if !reflect.DeepEqual(gotTallies, wantTallies) {
				t.Errorf("tallies = %v, want %v", gotTallies, wantTallies)
			}
			slices.Sort(skipped)
			if !slices.Equal(skipped, c.Want.Skipped) && (len(skipped) > 0 || len(c.Want.Skipped) > 0) {
				t.Errorf("skipped = %q, want %q", skipped, c.Want.Skipped)
			}
			ignored := slices.Sorted(slices.Values(d.ignored))
			wantIgnored := slices.Sorted(slices.Values(c.Want.Ignored))
			if !slices.Equal(ignored, wantIgnored) && (len(ignored) > 0 || len(wantIgnored) > 0) {
				t.Errorf("ignored = %q, want %q", ignored, wantIgnored)
			}
		})
	}
	for _, c := range cases.Invalid {
		t.Run("invalid/"+c.Name, func(t *testing.T) {
			if _, ok := c.File["dossiers"]; ok {
				t.Skip("dossiers, planned in Go (#146)")
			}
			content := []byte(nil)
			if c.Text != nil {
				content = []byte(*c.Text)
			} else {
				content = mustJSON(t, c.File)
			}
			if _, err := loadDataFile(content); err == nil {
				t.Error("the file was accepted, want it refused")
			} else if !errors.As(err, new(fileProblems)) {
				t.Errorf("error %v isn't fileProblems", err)
			}
		})
	}
}

// seedDataCase gives the server exactly the tallies of a case's before, with their counts, and
// its pause.
func seedDataCase(t *testing.T, st *store.Store, guild snowflake.ID, before map[string]any) {
	t.Helper()
	ctx := context.Background()
	tallies, _ := before["tallies"].(map[string]any)
	err := st.ImportSettings(ctx, guild, func(_ *store.Settings, ts *[]store.Tally) error {
		*ts = []store.Tally{}
		for _, name := range sortedKeys(tallies) {
			*ts = append(*ts, store.Tally{Name: name, Words: []store.Word{{Text: name}}, Reaction: "👀"})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	seed := map[string]any{dataKind: dataFormat, "pause": before["pause"], "tallies": []any{}}
	for _, name := range sortedKeys(tallies) {
		seed["tallies"] = append(seed["tallies"].([]any), map[string]any{"name": name, "counts": tallies[name]})
	}
	d, err := loadDataFile(mustJSON(t, seed))
	if err != nil {
		t.Fatalf("the case's before isn't a valid data file: %v", err)
	}
	if err := applyData(ctx, st, guild, d); err != nil {
		t.Fatal(err)
	}
}

// floorTime rounds a time in Unix seconds down to the second: an implementation may keep
// times to the second (spec section 2.5).
func floorTime(v any) any {
	if f, ok := v.(float64); ok {
		return math.Floor(f)
	}
	return v
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func mustID(t *testing.T, s string) snowflake.ID {
	t.Helper()
	id, ok := userID(s)
	if !ok {
		t.Fatalf("bad user ID %q", s)
	}
	return id
}
