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
	"sync/atomic"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/snowflake/v2"

	"github.com/nullposters/ciabot/impl/go/internal/store"
)

// The shared sync cases (see spec/cases/README.md).
const syncCasesPath = "../../../../spec/cases/sync.json"

type syncCaseMessage struct {
	ID     string          `json:"id"`
	Author string          `json:"author"`
	File   json.RawMessage `json:"file"`
	Text   *string         `json:"text"`
}

// TestSharedSyncCases runs the cases of spec/cases/sync.json as a bot with the spec's opt-in
// dossiers.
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
				Dossiers any                    `json:"dossiers"`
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
	for _, c := range cases.Cases {
		t.Run(c.Name, func(t *testing.T) {
			st := openTestStore(t)
			seedDataCase(t, st, guild, c.Before)
			scored, _ := c.Before["raads"].(map[string]any)
			for user, score := range scored {
				if err := st.SetRaads(ctx, guild, mustID(t, user), int(score.(float64))); err != nil {
					t.Fatal(err)
				}
			}
			if counted, ok := c.Before["counted"].([]any); ok {
				for _, pair := range counted {
					p := pair.([]any)
					remembered(t, st, store.SeenMessage{Kind: store.SeenCount, Scope: p[0].(string), Message: mustID(t, p[1].(string))})
				}
			}
			if recorded, ok := c.Before["recorded"].([]any); ok {
				for _, id := range recorded {
					remembered(t, st, store.SeenMessage{Kind: store.SeenRecord, Message: mustID(t, id.(string))})
				}
			}
			s := &syncer{st: st, guild: guild, self: mustID(t, c.Self), dossiers: true, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
			for _, p := range c.Peers {
				s.peers = append(s.peers, mustID(t, p))
			}
			s.send = func(context.Context, string, []byte) (snowflake.ID, error) {
				t.Error("applying sync messages sent one")
				return 0, nil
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
				if err := s.apply(ctx, mustID(t, m.Author), mustID(t, m.ID), events, now); err != nil {
					t.Fatalf("applying message %s: %v", m.ID, err)
				}
			}
			if s.pending() {
				t.Error("applying sync messages left changes to send")
			}

			out, err := dumpData(ctx, st, guild, now, dataDossiers)
			if err != nil {
				t.Fatal(err)
			}
			var got struct {
				Pause    any         `json:"pause"`
				Tallies  []dataTally `json:"tallies"`
				Dossiers any         `json:"dossiers"`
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
			gotFiles, wantFiles := loadCaseFiles(t, got.Dossiers), loadCaseFiles(t, c.Want.Dossiers)
			if !reflect.DeepEqual(gotFiles, wantFiles) {
				t.Errorf("dossiers = %+v, want %+v", gotFiles, wantFiles)
			}
			scores, err := st.RaadsScores(ctx, guild)
			if err != nil {
				t.Fatal(err)
			}
			gotRaads := map[string]any{}
			for _, r := range scores {
				gotRaads[r.UserID.String()] = float64(r.Score)
			}
			if c.Want.Raads == nil {
				c.Want.Raads = map[string]any{}
			}
			if !reflect.DeepEqual(gotRaads, c.Want.Raads) {
				t.Errorf("RAADS-R scores = %v, want %v", gotRaads, c.Want.Raads)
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
}

// remembered makes a store remember a message, as if it had been counted.
func remembered(t *testing.T, st *store.Store, m store.SeenMessage) {
	t.Helper()
	err := st.ApplySync(t.Context(), syncTestGuild, func(tx *store.SyncTx) error { return tx.Remember(m) })
	if err != nil {
		t.Fatal(err)
	}
}

// loadCaseFiles reads dossiers as a data file has them, so ones that leave zeros out compare equal.
func loadCaseFiles(t *testing.T, dossiers any) map[snowflake.ID]store.EnlistFile {
	t.Helper()
	if dossiers == nil {
		dossiers = []any{}
	}
	d, err := loadDataFile(mustJSON(t, map[string]any{dataKind: dataFormat, "dossiers": dossiers}), dataDossiers)
	if err != nil {
		t.Fatal(err)
	}
	out := map[snowflake.ID]store.EnlistFile{}
	for _, f := range d.files {
		for day, totals := range f.Days {
			totals.Add(store.EnlistTotals{}) // no nil maps
			f.Days[day] = totals
		}
		out[f.User] = f
	}
	return out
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
			r := &syncRunner{act: c.Act, presences: true, info: info, self: func() snowflake.ID { return self }}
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
	// failures, when set, is how often the check still fails with something that passes.
	failures *atomic.Int32
	// lacks are roles and channels the server doesn't have.
	lacks []snowflake.ID
}

func (f fakeSyncInfo) hasRole(_, id snowflake.ID) bool    { return !slices.Contains(f.lacks, id) }
func (f fakeSyncInfo) hasChannel(_, id snowflake.ID) bool { return !slices.Contains(f.lacks, id) }

func (f fakeSyncInfo) syncChannel(context.Context, snowflake.ID) (snowflake.ID, string, bool) {
	if f.failures != nil && f.failures.Add(-1) >= 0 {
		return 0, "still loading", true
	}
	return f.guild, f.problem, false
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
