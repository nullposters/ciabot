package bot

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"math"
	"reflect"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/snowflake/v2"

	"github.com/nullposters/ciabot/impl/go/internal/store"
)

// The shared sync cases (see spec/cases/README.md).
const syncCasesPath = "../../../../spec/cases/sync.json"

// syncKept are the events this bot applies. It keeps no dossiers as spec section 10 describes
// them and doesn't sync RAADS-R scores yet, so record, dossier and raads events do nothing here.
var syncKept = []string{"count", "counts", "pause", "settings", "state"}

type syncCaseMessage struct {
	ID     string          `json:"id"`
	Author string          `json:"author"`
	File   json.RawMessage `json:"file"`
	Text   *string         `json:"text"`
}

// eventTypes are the types of the events in a case's messages.
func eventTypes(messages []syncCaseMessage) []string {
	var types []string
	for _, m := range messages {
		var file struct {
			Events []json.RawMessage `json:"events"`
		}
		if m.Text != nil || json.Unmarshal(m.File, &file) != nil {
			continue
		}
		for _, raw := range file.Events {
			var event struct {
				Type string `json:"type"`
			}
			if json.Unmarshal(raw, &event) == nil && event.Type != "" {
				types = append(types, event.Type)
			}
		}
	}
	return types
}

// TestSharedSyncCases runs the cases of spec/cases/sync.json, checking what this bot keeps: the
// pause, the tallies' counts and the settings. A case whose events are all about dossiers or
// RAADS-R scores is skipped.
func TestSharedSyncCases(t *testing.T) {
	var cases struct {
		Version int `json:"version"`
		Cases   []struct {
			Name     string            `json:"name"`
			Self     string            `json:"self"`
			Peers    []string          `json:"peers"`
			Now      int64             `json:"now"`
			Before   map[string]any    `json:"before"`
			Messages []syncCaseMessage `json:"messages"`
			Want     struct {
				Pause    any                    `json:"pause"`
				Tallies  map[string][]caseCount `json:"tallies"`
				Dossiers []any                  `json:"dossiers"`
				Raads    map[string]any         `json:"raads"`
				Settings map[string]any         `json:"settings"`
			} `json:"want"`
		} `json:"cases"`
		Acting []json.RawMessage `json:"acting"`
	}
	readCases(t, syncCasesPath, &cases)
	if cases.Version != 1 {
		t.Fatalf("unsupported version %d", cases.Version)
	}
	if len(cases.Cases) == 0 {
		t.Fatal("no cases")
	}
	ctx := context.Background()
	const guild = snowflake.ID(1)
	ran := 0
	for _, c := range cases.Cases {
		t.Run(c.Name, func(t *testing.T) {
			types := eventTypes(c.Messages)
			if len(types) > 0 && !slices.ContainsFunc(types, func(k string) bool { return slices.Contains(syncKept, k) }) {
				t.Skip("only dossier and RAADS-R events, which this bot doesn't sync")
			}
			ran++
			st := openTestStore(t)
			seedDataCase(t, st, guild, c.Before)
			if counted, ok := c.Before["counted"].([]any); ok {
				for _, pair := range counted {
					p := pair.([]any)
					if err := st.Remember(ctx, guild, store.SeenCount, p[0].(string), mustID(t, p[1].(string))); err != nil {
						t.Fatal(err)
					}
				}
			}
			s := &syncer{st: st, guild: guild, self: mustID(t, c.Self), log: slog.New(slog.NewTextHandler(io.Discard, nil))}
			for _, p := range c.Peers {
				s.peers = append(s.peers, mustID(t, p))
			}
			s.send = func(context.Context, string, []byte) error {
				t.Error("applying sync messages sent one")
				return nil
			}
			st.SetListener(s.changed)
			now := time.Unix(c.Now, 0)
			for _, m := range c.Messages {
				if !s.accepts(mustID(t, m.Author)) {
					continue
				}
				data := []byte(m.File)
				if m.Text != nil {
					data = []byte(*m.Text)
				}
				events, ok := s.read(data)
				if !ok {
					continue
				}
				if err := s.apply(ctx, mustID(t, m.ID), events, now); err != nil {
					t.Fatalf("applying message %s: %v", m.ID, err)
				}
			}
			if s.pending() {
				t.Error("applying sync messages left changes to send")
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
				for _, n := range tally.Counts {
					counts = append(counts, caseCount{n.User, n.Count, float64(n.Last)})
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
				if counts == nil {
					counts = []caseCount{}
				}
				wantTallies[name] = counts
			}
			if !reflect.DeepEqual(gotTallies, wantTallies) {
				t.Errorf("tallies = %v, want %v", gotTallies, wantTallies)
			}

			if len(c.Want.Settings) == 0 {
				return
			}
			settings, err := st.Settings(ctx, guild)
			if err != nil {
				t.Fatal(err)
			}
			tallies, err := st.Tallies(ctx, guild)
			if err != nil {
				t.Fatal(err)
			}
			file, err := dumpSettings(settings, tallies, "")
			if err != nil {
				t.Fatal(err)
			}
			var exported map[string]any
			if _, err := toml.Decode(string(file), &exported); err != nil {
				t.Fatalf("the export isn't TOML: %v\n%s", err, file)
			}
			gotSettings := asJSON(t, exported).(map[string]any)
			for key, want := range c.Want.Settings {
				if _, planned := plannedSettings[key]; planned {
					continue
				}
				if !reflect.DeepEqual(gotSettings[key], asJSON(t, want)) {
					t.Errorf("%s = %v, want %v", key, gotSettings[key], want)
				}
			}
		})
	}
	if ran == 0 {
		t.Error("every case was skipped")
	}
}

// TestSharedSyncActingCases runs the acting cases of spec/cases/sync.json (spec section 13.6).
func TestSharedSyncActingCases(t *testing.T) {
	var cases struct {
		Version int               `json:"version"`
		Cases   []json.RawMessage `json:"cases"`
		Acting  []struct {
			Name     string            `json:"name"`
			Self     string            `json:"self"`
			Act      bool              `json:"act"`
			Peers    []string          `json:"peers"`
			Statuses map[string]string `json:"statuses"`
			Message  string            `json:"message"`
			Want     *string           `json:"want"`
		} `json:"acting"`
	}
	readCases(t, syncCasesPath, &cases)
	if len(cases.Acting) == 0 {
		t.Fatal("no acting cases")
	}
	const guild = snowflake.ID(1)
	for _, c := range cases.Acting {
		t.Run(c.Name, func(t *testing.T) {
			self := mustID(t, c.Self)
			info := fakeSyncInfo{statuses: map[snowflake.ID]string{}}
			for user, status := range c.Statuses {
				info.statuses[mustID(t, user)] = status
			}
			r := &syncRunner{act: c.Act, presences: true, info: info}
			for _, p := range c.Peers {
				r.peers = append(r.peers, mustID(t, p))
			}
			r.sync.Store(&syncer{guild: guild, self: self})
			message := mustID(t, c.Message)

			// The pick itself, from this bot's point of view.
			var candidates []snowflake.ID
			if c.Act {
				candidates = append(candidates, self)
			}
			for _, p := range r.peers {
				if info.online(guild, p) {
					candidates = append(candidates, p)
				}
			}
			got, ok := actingBot(message, candidates)
			switch {
			case c.Want == nil && ok:
				t.Errorf("acting bot = %s, want none", got)
			case c.Want != nil && (!ok || got.String() != *c.Want):
				t.Errorf("acting bot = %s (found %t), want %s", got, ok, *c.Want)
			}

			// This bot acts on the message exactly when it is the one picked.
			acts := r.actsOn(incoming{GuildID: guild, Message: messageWithID(message)})
			if want := c.Want != nil && *c.Want == c.Self; acts != want {
				t.Errorf("this bot acts = %t, want %t", acts, want)
			}
			// Another server is never gated.
			if !r.actsOn(incoming{GuildID: guild + 1, Message: messageWithID(message)}) {
				t.Error("the bot left a message in another server alone")
			}
		})
	}
}

// fakeSyncInfo is a server where the bots have the given statuses.
type fakeSyncInfo struct {
	statuses map[snowflake.ID]string
	guild    snowflake.ID
	problem  string
}

func (f fakeSyncInfo) syncChannel(context.Context, snowflake.ID) (snowflake.ID, string) {
	return f.guild, f.problem
}

func (f fakeSyncInfo) online(_, userID snowflake.ID) bool { return f.statuses[userID] == "online" }

func (f fakeSyncInfo) guildOf(snowflake.ID) (snowflake.ID, bool) { return f.guild, f.guild != 0 }

// TestSyncScore pins the score to the spec's definition with a value worked out by hand.
func TestSyncScore(t *testing.T) {
	// SHA-256("1:2") starts with 673aeeb0 8cfbb00b.
	if got, want := strconv.FormatUint(syncScore(1, 2), 16), "673aeeb08cfbb00b"; got != want {
		t.Errorf("score = %s, want %s", got, want)
	}
}

func messageWithID(id snowflake.ID) discord.Message { return discord.Message{ID: id} }
