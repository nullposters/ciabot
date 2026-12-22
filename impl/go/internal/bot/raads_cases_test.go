package bot

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"testing"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/snowflake/v2"

	"github.com/nullposters/ciabot/impl/go/internal/config"
	"github.com/nullposters/ciabot/impl/go/internal/store"
)

// The shared RAADS-R cases (see spec/cases/README.md).
const raadsCasesPath = "../../../../spec/cases/raads.json"

// raadsURL is CIABOT_RAADS_URL as the bot reads it at startup.
func raadsURL(value string) (string, error) {
	cfg, err := config.Load(func(name string) string {
		return map[string]string{config.EnvToken: "test-token", config.EnvRaadsURL: value}[name]
	})
	return cfg.RaadsURL, err
}

// TestSharedRaadsCases runs every case in spec/cases/raads.json.
func TestSharedRaadsCases(t *testing.T) {
	var cases struct {
		Version int `json:"version"`
		Cases   []struct {
			Name  string `json:"name"`
			Link  string `json:"link"`
			Steps []struct {
				Server    string          `json:"server"`
				User      string          `json:"user"`
				Command   string          `json:"command"`
				Score     json.RawMessage `json:"score"`
				Want      string          `json:"want"`
				Ephemeral bool            `json:"ephemeral"`
			} `json:"steps"`
		} `json:"cases"`
		Links []struct {
			Name    string `json:"name"`
			Value   string `json:"value"`
			Want    string `json:"want"`
			Invalid bool   `json:"invalid"`
		} `json:"links"`
		DataFiles []struct {
			Name    string         `json:"name"`
			Before  map[string]int `json:"before"`
			File    map[string]any `json:"file"`
			Want    map[string]int `json:"want"`
			Ignored []string       `json:"ignored"`
			Invalid bool           `json:"invalid"`
		} `json:"data_files"`
	}
	readCases(t, raadsCasesPath, &cases)
	if cases.Version != 1 {
		t.Fatalf("unsupported version %d", cases.Version)
	}
	if len(cases.Cases) == 0 || len(cases.Links) == 0 || len(cases.DataFiles) == 0 {
		t.Fatal("no cases")
	}
	ctx := context.Background()
	for _, c := range cases.Cases {
		t.Run(c.Name, func(t *testing.T) {
			link, err := raadsURL(c.Link)
			if err != nil {
				t.Fatal(err)
			}
			cmd := raadsCommands{st: openTestStore(t), log: slog.New(slog.DiscardHandler), link: link}
			for i, s := range c.Steps {
				got := cmd.answer(ctx, mustID(t, s.Server), mustID(t, s.User), s.Command, s.Score)
				if got.Content != s.Want {
					t.Errorf("step %d, %s: reply = %q, want %q", i, s.Command, got.Content, s.Want)
				}
				if ephemeral := got.Flags.Has(discord.MessageFlagEphemeral); ephemeral != s.Ephemeral {
					t.Errorf("step %d, %s: ephemeral = %t, want %t", i, s.Command, ephemeral, s.Ephemeral)
				}
				if m := got.AllowedMentions; m == nil || len(m.Parse)+len(m.Users)+len(m.Roles) > 0 || m.RepliedUser {
					t.Errorf("step %d, %s: the reply can ping: %+v", i, s.Command, m)
				}
			}
		})
	}
	for _, c := range cases.Links {
		t.Run("links/"+c.Name, func(t *testing.T) {
			got, err := raadsURL(c.Value)
			if (err != nil) != c.Invalid || got != c.Want {
				t.Errorf("link = %q, %v; want %q, invalid %t", got, err, c.Want, c.Invalid)
			}
		})
	}
	const guild = snowflake.ID(1)
	for _, c := range cases.DataFiles {
		t.Run("data_files/"+c.Name, func(t *testing.T) {
			st := openTestStore(t)
			for user, score := range c.Before {
				if err := st.SetRaads(ctx, guild, mustID(t, user), score); err != nil {
					t.Fatal(err)
				}
			}
			want := c.Want
			_, notes, err := importer{st: st, guildID: guild, content: mustJSON(t, c.File)}.apply(ctx, transferNow)
			if c.Invalid {
				want = c.Before
				if !errors.As(err, new(fileProblems)) {
					t.Errorf("err = %v, want the file refused", err)
				}
			} else if err != nil {
				t.Fatalf("the file was refused: %v", err)
			}
			var wantNotes []string
			if len(c.Ignored) > 0 {
				wantNotes = []string{ignoredNote(c.Ignored)}
			}
			if !slices.Equal(notes, wantNotes) {
				t.Errorf("notes = %q, want %q", notes, wantNotes)
			}
			if got := exportedRaads(t, st, guild); !maps.Equal(got, want) {
				t.Errorf("scores = %v, want %v", got, want)
			}
		})
	}
}

// exportedRaads are the scores in an export of the server's data.
func exportedRaads(t *testing.T, st *store.Store, guild snowflake.ID) map[string]int {
	t.Helper()
	out, err := dumpData(context.Background(), st, guild, transferNow)
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Raads []dataRaads `json:"raads"`
	}
	if err := json.Unmarshal(out, &file); err != nil {
		t.Fatalf("the export isn't JSON: %v\n%s", err, out)
	}
	if file.Raads == nil {
		t.Errorf("the export has no raads:\n%s", out)
	}
	got := map[string]int{}
	for _, r := range file.Raads {
		got[r.User] = r.Score
	}
	return got
}
