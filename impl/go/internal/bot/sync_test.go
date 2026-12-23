package bot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
	"github.com/gorilla/websocket"

	"github.com/nullposters/ciabot/impl/go/internal/store"
)

const (
	syncTestGuild   = snowflake.ID(1)
	syncTestSelf    = snowflake.ID(900000000000000001)
	syncTestPeer    = snowflake.ID(900000000000000002)
	syncTestChannel = snowflake.ID(77)
)

var syncTestNow = time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

type sentSync struct {
	text string
	file struct {
		Format int              `json:"ciabot_sync"`
		Server string           `json:"server"`
		Events []map[string]any `json:"events"`
	}
	body []byte
}

// newTestSyncer is a syncer over a real store with a "pets" tally, listening for changes. sent
// collects what it sends; fail, when set, makes sending fail.
func newTestSyncer(t *testing.T) (s *syncer, st *store.Store, sent *[]sentSync, fail *error) {
	t.Helper()
	st = openTestStore(t)
	ctx := context.Background()
	if err := st.CreateTally(ctx, syncTestGuild, store.Tally{Name: "pets", Words: []store.Word{{Text: "cat"}}, Reaction: "🐾"}); err != nil {
		t.Fatal(err)
	}
	sent, fail = new([]sentSync), new(error)
	s = &syncer{
		st: st, guild: syncTestGuild, self: syncTestSelf, peers: []snowflake.ID{syncTestPeer},
		log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		send: func(_ context.Context, text string, body []byte) (snowflake.ID, error) {
			if *fail != nil {
				return 0, *fail
			}
			m := sentSync{text: text, body: body}
			if err := json.Unmarshal(body, &m.file); err != nil {
				t.Errorf("sent a sync.json that isn't JSON: %v", err)
			}
			*sent = append(*sent, m)
			return snowflake.ID(8999 + len(*sent)), nil // as applySent numbers them
		},
	}
	st.SetListener(s.changed)
	return s, st, sent, fail
}

func TestSyncSendsChanges(t *testing.T) {
	s, st, sent, _ := newTestSyncer(t)
	ctx := context.Background()

	// Changes in another server are nobody else's business.
	if _, err := st.UpdateSettings(ctx, syncTestGuild+1, func(x *store.Settings) error { x.BaseChance = 50; return nil }); err != nil {
		t.Fatal(err)
	}
	if s.pending() {
		t.Fatal("a change in another server is waiting to be sent")
	}

	// A setting changed twice, a pause, and two counted messages around them.
	for _, chance := range []int{30, 40} {
		if _, err := st.UpdateSettings(ctx, syncTestGuild, func(x *store.Settings) error { x.BaseChance = chance; return nil }); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := st.Increment(ctx, syncTestGuild, "pets", 42, syncTestNow, 500); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpdateSettings(ctx, syncTestGuild, func(x *store.Settings) error { x.PausedForever = true; return nil }); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.Increment(ctx, syncTestGuild, "pets", 43, syncTestNow, 501); err != nil {
		t.Fatal(err)
	}
	if err := st.ResetTally(ctx, syncTestGuild, "pets"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.Increment(ctx, syncTestGuild, "pets", 44, syncTestNow, 502); err != nil {
		t.Fatal(err)
	}

	// The settings go in a message of their own, before the counts of a tally they may have made.
	if !s.flush(ctx, syncTestNow) || len(*sent) != 2 {
		t.Fatalf("sent %d messages, want 2", len(*sent))
	}
	first := (*sent)[0].file.Events
	if len(first) != 1 || first[0]["type"] != "settings" {
		t.Fatalf("the first message = %v, want the settings", first)
	}
	// Each event carries the value at the time of sending.
	if file := first[0]["file"].(string); !strings.Contains(file, "base_chance = 40") || !strings.Contains(file, `name = "pets"`) {
		t.Errorf("settings event's file:\n%s", file)
	}
	m := (*sent)[1]
	if m.text != "CIABot sync: 5 changes" || m.file.Format != 1 || m.file.Server != "1" {
		t.Errorf("message %q, format %d, server %q", m.text, m.file.Format, m.file.Server)
	}
	var types []string
	for _, e := range m.file.Events {
		types = append(types, e["type"].(string))
	}
	// Counted messages first, then each thing once, in the order it was first set.
	if got, want := strings.Join(types, " "), "count count count pause counts"; got != want {
		t.Fatalf("events = %s, want %s", got, want)
	}
	if e := m.file.Events[0]; e["tally"] != "pets" || e["user"] != "42" || e["message"] != "500" || e["at"] != float64(syncTestNow.Unix()) {
		t.Errorf("count event = %v", e)
	}
	if got := m.file.Events[3]["pause"]; got != "forever" {
		t.Errorf("pause = %v, want forever", got)
	}
	counts := m.file.Events[4]["counts"].([]any)
	if len(counts) != 1 || counts[0].(map[string]any)["user"] != "44" {
		t.Errorf("counts = %v, want only user 44's", counts)
	}

	// What this bot sent applies to itself without changing anything or being sent again.
	events, ok := s.read(m.body)
	if !ok {
		t.Fatal("this bot can't read its own sync.json")
	}
	if err := s.apply(ctx, syncTestSelf, 9000, events, syncTestNow); err != nil {
		t.Fatal(err)
	}
	got, err := st.TallyCounts(ctx, syncTestGuild, "pets")
	if err != nil || len(got) != 1 || got[0].Count != 1 {
		t.Errorf("counts after applying its own message = %+v, err %v", got, err)
	}
	if s.pending() || !s.flush(ctx, syncTestNow) || len(*sent) != 2 {
		t.Errorf("applying a sync message sent another: %d sent", len(*sent))
	}
}

func TestSyncSendsOneChange(t *testing.T) {
	s, st, sent, _ := newTestSyncer(t)
	ctx := context.Background()
	if err := st.DeleteTally(ctx, syncTestGuild, "pets"); err != nil {
		t.Fatal(err)
	}
	// Counts of a tally that is gone by the time of sending need no event.
	s.changed(syncTestGuild, store.Change{Kind: store.ChangeCounts, Tally: "pets"})
	if !s.flush(ctx, syncTestNow) || len(*sent) != 1 {
		t.Fatalf("sent %d messages, want 1", len(*sent))
	}
	if m := (*sent)[0]; m.text != "CIABot sync: 1 change" || len(m.file.Events) != 1 || m.file.Events[0]["type"] != "settings" {
		t.Errorf("message %q with events %v", m.text, m.file.Events)
	}
	if strings.Contains((*sent)[0].file.Events[0]["file"].(string), "[[tallies]]") {
		t.Error("the settings of a server without tallies list some")
	}
}

func TestSyncRetriesFailedSends(t *testing.T) {
	s, st, sent, fail := newTestSyncer(t)
	ctx := context.Background()
	*fail = errors.New("discord is down")
	if _, _, err := st.Increment(ctx, syncTestGuild, "pets", 42, syncTestNow, 500); err != nil {
		t.Fatal(err)
	}
	if s.flush(ctx, syncTestNow) || !s.pending() {
		t.Fatal("a failed send didn't keep the message for later")
	}
	if _, _, err := st.Increment(ctx, syncTestGuild, "pets", 43, syncTestNow, 501); err != nil {
		t.Fatal(err)
	}
	*fail = nil
	if !s.flush(ctx, syncTestNow) || s.pending() {
		t.Fatal("the retry didn't send everything")
	}
	// The failed message goes first, as it was.
	if len(*sent) != 2 || (*sent)[0].file.Events[0]["message"] != "500" || (*sent)[1].file.Events[0]["message"] != "501" {
		t.Errorf("sent %+v", *sent)
	}
}

func TestSyncSplitsLongMessages(t *testing.T) {
	s, _, sent, _ := newTestSyncer(t)
	for i := range maxSyncEvents + 1 {
		s.changed(syncTestGuild, store.Change{Kind: store.ChangeCount, Tally: "pets", User: 42, Message: snowflake.ID(1000 + i), At: syncTestNow})
	}
	if !s.flush(context.Background(), syncTestNow) || len(*sent) != 2 {
		t.Fatalf("sent %d messages, want 2", len(*sent))
	}
	if a, b := len((*sent)[0].file.Events), len((*sent)[1].file.Events); a != maxSyncEvents || b != 1 {
		t.Errorf("events per message = %d, %d", a, b)
	}
}

// syncFile is a sync.json for the test server holding events.
func syncFile[E any](t *testing.T, events ...E) []byte {
	t.Helper()
	return mustJSON(t, map[string]any{"ciabot_sync": 1, "server": "1", "events": events})
}

func TestSyncSkipsWhatThisBotDoesNotKeep(t *testing.T) {
	s, st, _, _ := newTestSyncer(t)
	ctx := context.Background()
	message := snowflake.New(syncTestNow.Add(-time.Hour)).String()
	events, ok := s.read(syncFile[any](t,
		map[string]any{"type": "record", "user": "42", "message": message, "words": 5},
		map[string]any{"type": "dossier", "user": "42", "enlisted": nil},
		map[string]any{"type": "raads", "user": "42", "score": 241},
		map[string]any{"type": "raads", "user": "42"},
		map[string]any{"type": "from-the-future"},
		map[string]any{"type": "count", "tally": "nope", "user": "42", "message": message, "at": syncTestNow.Unix()},
		map[string]any{"type": "count", "tally": "pets", "user": "0", "message": message, "at": syncTestNow.Unix()},
		map[string]any{"type": "pause", "pause": "sometimes"},
		map[string]any{"type": "settings", "file": "format = 1\nbase_chance = 500\n"},
		"not an event",
		map[string]any{"type": "count", "tally": "pets", "user": "42", "message": message, "at": syncTestNow.Unix()},
	))
	if !ok {
		t.Fatal("the file wasn't read")
	}
	// The wrong events are skipped, and the last one still counts.
	if err := s.apply(ctx, syncTestPeer, 9000, events, syncTestNow); err != nil {
		t.Fatal(err)
	}
	counts, err := st.TallyCounts(ctx, syncTestGuild, "pets")
	if err != nil || len(counts) != 1 || counts[0].UserID != 42 || counts[0].Count != 1 {
		t.Errorf("counts = %+v, err %v", counts, err)
	}
	if settings, _ := st.Settings(ctx, syncTestGuild); settings.BaseChance != store.DefaultSettings().BaseChance || settings.Paused(syncTestNow) {
		t.Errorf("an invalid event changed the settings: %+v", settings)
	}
	if scores, err := st.RaadsScores(ctx, syncTestGuild); err != nil || len(scores) != 0 {
		t.Errorf("invalid scores were saved: %v, %v", scores, err)
	}
}

func TestSyncStateFromAnotherBot(t *testing.T) {
	s, st, _, _ := newTestSyncer(t)
	ctx := context.Background()
	st.SetListener(nil) // from before sync: nothing newer than the push waits to be sent
	if err := st.CreateTally(ctx, syncTestGuild, store.Tally{Name: "old", Words: []store.Word{{Text: "old"}}, Reaction: "👀"}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"pets", "old"} {
		if _, _, err := st.Increment(ctx, syncTestGuild, name, 42, syncTestNow, 0); err != nil {
			t.Fatal(err)
		}
	}
	const dossierUser, dossierChannel snowflake.ID = 101, 102
	if _, err := st.ActivateDossiers(ctx, syncTestGuild, store.DossierSettings{
		Channels: []snowflake.ID{dossierChannel}, ShareChannel: dossierChannel,
	}, []snowflake.ID{dossierUser}, syncTestNow.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RecordDossierActivity(ctx, store.DossierActivity{
		Guild: syncTestGuild, User: dossierUser, Channel: dossierChannel, Message: snowflake.New(syncTestNow), Sent: syncTestNow,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetRaads(ctx, syncTestGuild, 42, 9); err != nil {
		t.Fatal(err)
	}
	st.SetListener(s.changed)
	// The sender's state has dossiers, which this bot doesn't keep, a tally counted by topic, and no
	// "old" tally.
	state := map[string]any{
		"type": "state",
		"settings": "format = 1\nbase_chance = 33\n\n[[tallies]]\nname = \"pets\"\nreaction = \"🐾\"\nwords = { word = [\"cat\"] }\n\n" +
			"[[tallies]]\nname = \"vibes\"\nreaction = \"✨\"\ntopic = [\"good vibes\"]\ntopic_threshold = 60\n",
		"data": map[string]any{
			"ciabot_data": 1,
			"pause":       "forever",
			"tallies":     []any{map[string]any{"name": "vibes", "counts": []any{map[string]any{"user": "7", "count": 4, "last": 1700000000}}}},
			"dossiers":    []any{map[string]any{"user": "7", "enlisted": 1700000000, "days": []any{}}},
			"raads":       []any{map[string]any{"user": "7", "score": 120}},
		},
	}
	events, _ := s.read(syncFile(t, state))
	if err := s.apply(ctx, syncTestPeer, 9000, events, syncTestNow); err != nil {
		t.Fatal(err)
	}
	dossier, err := st.ReadDossier(ctx, syncTestGuild, dossierUser, []snowflake.ID{dossierChannel}, syncTestNow)
	if err != nil || dossier.Messages != 1 {
		t.Fatalf("peer push changed the native dossier: %+v (%v)", dossier, err)
	}
	if n, err := st.EnlistedCount(ctx, syncTestGuild); err != nil || n != 0 {
		t.Errorf("a bot without opt-in dossiers saved %d, %v", n, err)
	}
	if scores, err := st.RaadsScores(ctx, syncTestGuild); err != nil || len(scores) != 1 || scores[0] != (store.RaadsScore{UserID: 7, Score: 120}) {
		t.Errorf("scores = %v, %v, want only the sender's", scores, err)
	}
	settings, _ := st.Settings(ctx, syncTestGuild)
	if settings.BaseChance != 33 || !settings.PausedForever {
		t.Errorf("settings = chance %d, paused forever %t", settings.BaseChance, settings.PausedForever)
	}
	tallies, _ := st.Tallies(ctx, syncTestGuild)
	if len(tallies) != 2 || tallies[0].Name != "pets" || tallies[1].Name != "vibes" {
		t.Fatalf("tallies = %+v", tallies)
	}
	if v := tallies[1]; len(v.Topic) != 1 || v.TopicThreshold != 60 || len(v.Words) != 0 {
		t.Errorf("the topic tally = %+v", v)
	}
	if pets, _ := st.TallyCounts(ctx, syncTestGuild, "pets"); len(pets) != 0 {
		t.Errorf("pets, which the data leaves out, kept its counts: %+v", pets)
	}
	if vibes, _ := st.TallyCounts(ctx, syncTestGuild, "vibes"); len(vibes) != 1 || vibes[0].Count != 4 {
		t.Errorf("vibes = %+v", vibes)
	}

	// Nothing older than the state applies after it, and what this bot then sends keeps the topic.
	older, _ := s.read(syncFile(t, map[string]any{"type": "pause", "pause": nil}))
	if err := s.apply(ctx, syncTestPeer, 8000, older, syncTestNow); err != nil {
		t.Fatal(err)
	}
	if settings, _ := st.Settings(ctx, syncTestGuild); !settings.PausedForever {
		t.Error("an event older than the state applied")
	}
	e, err := s.event(ctx, store.Change{Kind: store.ChangeSettings}, syncTestNow)
	if err != nil || !strings.Contains(e["file"].(string), `topic = ["good vibes"]`) || !strings.Contains(e["file"].(string), "topic_threshold = 60") {
		t.Errorf("this bot's settings event lost the topic (err %v):\n%v", err, e["file"])
	}
}

// Another bot may have saved a time past the latest one this bot takes. Its counts still have to match.
func TestSyncCapsLateTimes(t *testing.T) {
	const late, latest = 1796126400000, 253402300799
	counts := []any{map[string]any{"user": "7", "count": 4, "last": late}}
	day := store.EnlistDay(syncTestNow)
	days := []any{map[string]any{"day": day, "totals": map[string]any{"messages": 2}}}
	for name, event := range map[string][]map[string]any{
		"counts and dossier": {
			{"type": "counts", "tally": "pets", "counts": counts},
			{"type": "dossier", "user": "7", "enlisted": late, "days": days},
		},
		"dossier without days": {
			{"type": "counts", "tally": "pets", "counts": counts},
			{"type": "dossier", "user": "7", "enlisted": late},
		},
		"state": {{
			"type":     "state",
			"settings": "format = 1\n[[tallies]]\nname = \"pets\"\nreaction = \"🐾\"\nwords = { word = [\"cat\"] }\n",
			"data": map[string]any{
				"ciabot_data": 1, "tallies": []any{map[string]any{"name": "pets", "counts": counts}},
				"dossiers": []any{map[string]any{"user": "7", "enlisted": late, "days": days}},
			},
		}},
	} {
		t.Run(name, func(t *testing.T) {
			s, st, _, _ := newTestSyncer(t)
			s.dossiers = true
			events, _ := s.read(syncFile(t, event...))
			if err := s.apply(t.Context(), syncTestPeer, 9000, events, syncTestNow); err != nil {
				t.Fatal(err)
			}
			if got, err := st.TallyCounts(t.Context(), syncTestGuild, "pets"); err != nil || len(got) != 1 || got[0].Count != 4 || got[0].Last.Unix() != latest {
				t.Errorf("counts = %+v, %v", got, err)
			}
			if f, err := st.EnlistFile(t.Context(), syncTestGuild, 7); err != nil || f.Enlisted.Unix() != latest {
				t.Errorf("dossier = %+v, %v", f, err)
			}
		})
	}
}

// fakeSyncAPI is a sync channel: its messages, oldest first, and what was posted to it.
type fakeSyncAPI struct {
	messages []discord.Message
	posted   []discord.MessageCreate
	err      error
}

func (f *fakeSyncAPI) GetMessages(_ snowflake.ID, _, _, after snowflake.ID, limit int, _ ...rest.RequestOpt) ([]discord.Message, error) {
	if f.err != nil {
		return nil, f.err
	}
	var out []discord.Message
	if after == 0 { // the newest
		for i := len(f.messages) - 1; i >= 0 && len(out) < limit; i-- {
			out = append(out, f.messages[i])
		}
		return out, nil
	}
	for _, m := range f.messages {
		if m.ID > after && len(out) < limit {
			out = append(out, m)
		}
	}
	// Discord returns a page newest first.
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, nil
}

func (f *fakeSyncAPI) CreateMessage(_ snowflake.ID, m discord.MessageCreate, _ ...rest.RequestOpt) (*discord.Message, error) {
	f.posted = append(f.posted, m)
	return &discord.Message{}, nil
}

// syncChannelMessage is a message in the sync channel with a sync.json whose content the fake
// fetch serves from its URL.
func syncChannelMessage(id, author snowflake.ID, name string) discord.Message {
	return discord.Message{
		ID: id, ChannelID: syncTestChannel, Author: discord.User{ID: author},
		Attachments: []discord.Attachment{{Filename: name, URL: fmt.Sprintf("https://cdn.test/%d", id), Size: 100}},
	}
}

func newTestRunner(t *testing.T, api *fakeSyncAPI, files map[string][]byte) (*syncRunner, *syncer, *store.Store) {
	t.Helper()
	s, st, _, _ := newTestSyncer(t)
	r := &syncRunner{
		channel: syncTestChannel, peers: s.peers, act: true, presences: true,
		self: func() snowflake.ID { return syncTestSelf },
		st:   st, api: api, info: fakeSyncInfo{guild: syncTestGuild},
		fetch: func(_ context.Context, url string, _ int) ([]byte, error) {
			data, ok := files[url]
			if !ok {
				return nil, errors.New("fetch failed")
			}
			return data, nil
		},
		now: func() time.Time { return syncTestNow }, log: s.log,
		synced: &syncedGuild{}, wake: make(chan struct{}, 1),
	}
	return r, s, st
}

func countEvent(message snowflake.ID) map[string]any {
	return map[string]any{"type": "count", "tally": "pets", "user": "42", "message": message.String(), "at": syncTestNow.Unix()}
}

func TestSyncReadsTheChannel(t *testing.T) {
	recent := snowflake.New(syncTestNow.Add(-time.Hour))
	api := &fakeSyncAPI{messages: []discord.Message{syncChannelMessage(recent+100, syncTestPeer, syncFileName)}}
	files := map[string][]byte{}
	file := func(m discord.Message, events ...map[string]any) {
		files[m.Attachments[0].URL] = syncFile(t, events...)
	}
	file(api.messages[0], countEvent(recent+1))
	r, s, st := newTestRunner(t, api, files)
	ctx := context.Background()
	pets := func() int {
		t.Helper()
		counts, err := st.TallyCounts(ctx, syncTestGuild, "pets")
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, c := range counts {
			n += c.Count
		}
		return n
	}

	// The first time, nothing already in the channel applies.
	r.read(ctx, s)
	if got := pets(); got != 0 {
		t.Fatalf("a message from before sync was set up applied: count %d", got)
	}

	stranger := syncChannelMessage(recent+200, 555, syncFileName)
	other := syncChannelMessage(recent+300, syncTestPeer, "notes.json")
	chat := discord.Message{ID: recent + 400, Author: discord.User{ID: syncTestPeer}, Content: "hello"}
	peer := syncChannelMessage(recent+500, syncTestPeer, syncFileName)
	own := syncChannelMessage(recent+600, syncTestSelf, syncFileName)
	wrong := syncChannelMessage(recent+700, syncTestPeer, syncFileName)
	file(stranger, countEvent(recent+2))
	file(other, countEvent(recent+3))
	file(peer, countEvent(recent+4))
	file(own, countEvent(recent+5))
	files[wrong.Attachments[0].URL] = []byte(`{"ciabot_sync": 1, "server": "2", "events": []}`)
	api.messages = append(api.messages, stranger, other, chat, peer, own, wrong)

	r.read(ctx, s)
	if got := pets(); got != 2 {
		t.Errorf("count = %d, want 2: the peer's and this bot's own", got)
	}
	if cursor, _, _ := st.SyncCursor(ctx, syncTestGuild); cursor != wrong.ID {
		t.Errorf("cursor = %d, want %d", cursor, wrong.ID)
	}
	// Reading again changes nothing.
	r.read(ctx, s)
	if got := pets(); got != 2 {
		t.Errorf("count after reading again = %d, want 2", got)
	}
}

func TestSyncRetriesThenSkipsAMessageItCannotFetch(t *testing.T) {
	recent := snowflake.New(syncTestNow.Add(-time.Hour))
	api := &fakeSyncAPI{}
	files := map[string][]byte{}
	r, s, st := newTestRunner(t, api, files)
	ctx := context.Background()
	r.read(ctx, s) // an empty channel: the cursor starts at zero

	broken := syncChannelMessage(recent+100, syncTestPeer, syncFileName)
	good := syncChannelMessage(recent+200, syncTestPeer, syncFileName)
	files[good.Attachments[0].URL] = syncFile(t, countEvent(recent+1))
	api.messages = []discord.Message{broken, good}

	// A busy channel asks for a read all the time: that doesn't use up the tries.
	now := syncTestNow
	r.now = func() time.Time { return now }
	for ; now.Before(syncTestNow.Add(syncGiveUpAfter)); now = now.Add(time.Second) {
		r.read(ctx, s)
		if counts, _ := st.TallyCounts(ctx, syncTestGuild, "pets"); len(counts) != 0 {
			t.Fatalf("after %s, a later message applied before the one that failed", now.Sub(syncTestNow))
		}
	}
	now = now.Add(syncRetryMost)
	r.read(ctx, s)
	if counts, _ := st.TallyCounts(ctx, syncTestGuild, "pets"); len(counts) != 1 {
		t.Errorf("after giving up on the broken message, the next one didn't apply: %+v", counts)
	}
}

func TestSyncRunStartsAndStops(t *testing.T) {
	api := &fakeSyncAPI{}
	r, _, st := newTestRunner(t, api, nil)
	st.SetListener(nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := r.start(ctx)
	deadline := time.Now().Add(5 * time.Second)
	for r.synced.in(syncTestGuild) == nil {
		if time.Now().After(deadline) {
			t.Fatal("sync didn't start")
		}
		time.Sleep(5 * time.Millisecond)
	}
	// A change made just before shutdown still goes out.
	if _, _, err := st.Increment(context.Background(), syncTestGuild, "pets", 42, syncTestNow, 500); err != nil {
		t.Fatal(err)
	}
	cancel()
	<-done
	if len(api.posted) != 1 || len(api.posted[0].Files) != 1 || api.posted[0].Files[0].Name != syncFileName {
		t.Fatalf("posted %+v", api.posted)
	}
	if m := api.posted[0]; m.AllowedMentions == nil || m.Content != "CIABot sync: 1 change" {
		t.Errorf("posted message = %+v", m)
	}
	if r.synced.in(syncTestGuild) != nil || r.sync.Load() != nil {
		t.Error("sync still looks running after it stopped")
	}
}

func TestSyncDoesNotRunWithABadChannel(t *testing.T) {
	api := &fakeSyncAPI{}
	r, _, _ := newTestRunner(t, api, nil)
	r.info = fakeSyncInfo{guild: syncTestGuild, problem: "@everyone can see it"}
	<-r.start(context.Background())
	if r.sync.Load() != nil || r.synced.in(syncTestGuild) != nil {
		t.Error("sync runs through a channel that failed its checks")
	}
	// The bot then acts on everything, as one that doesn't sync.
	if !r.actsOn(incoming{GuildID: syncTestGuild, Message: messageWithID(5)}) {
		t.Error("the bot left a message alone though it isn't syncing")
	}
}

func TestActsOnWhileStartingAndWithoutPresences(t *testing.T) {
	in := incoming{GuildID: syncTestGuild, Message: messageWithID(5)}
	elsewhere := incoming{GuildID: syncTestGuild + 1, Message: messageWithID(5)}

	// Before sync runs, a bot that never takes a turn already leaves the synced server alone.
	self := func() snowflake.ID { return syncTestSelf }
	idle := &syncRunner{act: false, channel: syncTestChannel, info: fakeSyncInfo{guild: syncTestGuild}}
	if idle.actsOn(in) || !idle.actsOn(elsewhere) {
		t.Error("a bot with CIABOT_SYNC_ACT=false: wrong servers gated while starting")
	}
	active := &syncRunner{act: true, channel: syncTestChannel, info: fakeSyncInfo{guild: syncTestGuild}}
	if !active.actsOn(in) {
		t.Error("a bot that takes turns left a message alone before sync ran")
	}

	// The bots take turns before sync runs as they do after.
	peerOnline := fakeSyncInfo{guild: syncTestGuild, statuses: map[snowflake.ID]string{syncTestPeer: "online"}}
	starting := &syncRunner{act: true, presences: true, channel: syncTestChannel, peers: []snowflake.ID{syncTestPeer}, info: peerOnline, self: self}
	for id := snowflake.ID(1); id <= 50; id++ {
		bot, _ := actingBot(id, []snowflake.ID{syncTestSelf, syncTestPeer})
		if got := starting.actsOn(incoming{GuildID: syncTestGuild, Message: messageWithID(id)}); got != (bot == syncTestSelf) {
			t.Fatalf("before sync ran, the bot acts on message %d = %t, but it is %s's", id, got, bot)
		}
	}

	// Without the Presence Intent every peer counts as offline: this bot acts on everything.
	online := fakeSyncInfo{guild: syncTestGuild, statuses: map[snowflake.ID]string{syncTestPeer: "online"}}
	blind := &syncRunner{act: true, presences: false, peers: []snowflake.ID{syncTestPeer}, info: online}
	blind.sync.Store(&syncer{guild: syncTestGuild, self: syncTestSelf})
	for id := snowflake.ID(1); id <= 50; id++ {
		if !blind.actsOn(incoming{GuildID: syncTestGuild, Message: messageWithID(id)}) {
			t.Fatalf("without presences, the bot left message %d to a peer", id)
		}
	}
}

func TestSyncChannelProblem(t *testing.T) {
	needed := discord.PermissionViewChannel | discord.PermissionSendMessages | discord.PermissionAttachFiles | discord.PermissionReadMessageHistory
	for _, c := range []struct {
		name           string
		everyone, self discord.Permissions
		known          bool
		want           string
	}{
		{"private, bot has everything", 0, needed, true, ""},
		{"private, bot's permissions unknown", 0, 0, false, ""},
		{"everyone can see it", discord.PermissionViewChannel, needed, true, "@everyone can see it"},
		{"bot can't attach", 0, needed.Remove(discord.PermissionAttachFiles), true, "Attach Files"},
		{"bot can't read history", 0, needed.Remove(discord.PermissionReadMessageHistory), true, "Read Message History"},
	} {
		got := syncChannelProblem(c.everyone, c.self, c.known)
		if (c.want == "") != (got == "") || !strings.Contains(got, c.want) {
			t.Errorf("%s: problem = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestEveryonePermissions(t *testing.T) {
	const guild = snowflake.ID(1)
	deny := discord.PermissionOverwrites{discord.RolePermissionOverwrite{RoleID: guild, Deny: discord.PermissionViewChannel}}
	otherRole := discord.PermissionOverwrites{discord.RolePermissionOverwrite{RoleID: 2, Deny: discord.PermissionViewChannel}}
	allow := discord.PermissionOverwrites{discord.RolePermissionOverwrite{RoleID: guild, Allow: discord.PermissionViewChannel}}
	for _, c := range []struct {
		name       string
		role       discord.Permissions
		overwrites discord.PermissionOverwrites
		sees       bool
	}{
		{"the role sees, the channel says nothing", discord.PermissionViewChannel, nil, true},
		{"the channel denies it", discord.PermissionViewChannel, deny, false},
		{"the channel denies another role", discord.PermissionViewChannel, otherRole, true},
		{"the role can't see, the channel allows it", 0, allow, true},
		{"the role can't see anything", 0, nil, false},
		{"everyone is an administrator", discord.PermissionAdministrator, deny, true},
	} {
		if got := everyonePermissions(c.role, c.overwrites, guild).Has(discord.PermissionViewChannel); got != c.sees {
			t.Errorf("%s: sees the channel = %t, want %t", c.name, got, c.sees)
		}
	}
}

func TestDisallowedIntents(t *testing.T) {
	refused := fmt.Errorf("gateway: %w", &websocket.CloseError{Code: 4014, Text: "Disallowed intent(s)."})
	if !disallowedIntents(refused) {
		t.Error("close code 4014 isn't taken as a refused intent")
	}
	for _, err := range []error{nil, errors.New("boom"), &websocket.CloseError{Code: 4004}} {
		if disallowedIntents(err) {
			t.Errorf("%v is taken as a refused intent", err)
		}
	}
}

func TestPipelineLeavesMessagesToTheActingBot(t *testing.T) {
	h := newHarness(t, allPerms())
	hooked := 0
	h.p.hooks = append(h.p.hooks, func(context.Context, incoming, outcome) { hooked++ })
	acts := false
	h.p.acts = func(incoming) bool { return acts }

	h.run(message("the bomb"))
	if hooked != 0 || len(h.outcomes) != 0 {
		t.Fatalf("the bot handled a message that was another bot's: %d hooks ran", hooked)
	}
	acts = true
	h.run(message("the bomb"))
	if hooked != 1 {
		t.Errorf("hooks ran %d times on this bot's message, want 1", hooked)
	}
}

// A settings event carries the embed and sticker settings, and a sticker the server doesn't have
// becomes none, as in an import. When Discord can't say, the sticker stays.
func TestSyncCarriesStickerSettings(t *testing.T) {
	ctx := context.Background()
	from, fromStore, sent, _ := newTestSyncer(t)
	if _, err := fromStore.UpdateSettings(ctx, syncTestGuild, func(x *store.Settings) error {
		x.EmbedsMode, x.TrackingSticker, x.TrackingStickerChance, x.TrackingStickerCooldown = store.EmbedsReply, 70, 25, 3600
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !from.flush(ctx, syncTestNow) || len(*sent) != 1 {
		t.Fatalf("sent %d messages, want 1", len(*sent))
	}
	for has, want := range map[bool]snowflake.ID{true: 70, false: 0} {
		to, toStore, _, _ := newTestSyncer(t)
		to.hasSticker = func(_ context.Context, id snowflake.ID) bool { return has && id == 70 }
		events, ok := to.read((*sent)[0].body)
		if !ok {
			t.Fatal("the message isn't readable")
		}
		if err := to.apply(ctx, syncTestPeer, snowflake.New(syncTestNow), events, syncTestNow); err != nil {
			t.Fatal(err)
		}
		got, err := toStore.Settings(ctx, syncTestGuild)
		if err != nil {
			t.Fatal(err)
		}
		if got.EmbedsMode != store.EmbedsReply || got.TrackingSticker != want || got.TrackingStickerChance != 25 || got.TrackingStickerCooldown != 3600 {
			t.Errorf("has the sticker: %t: settings = %+v, want sticker %d", has, got, want)
		}
	}
}

func (f *fakeSyncAPI) GetStickers(snowflake.ID, ...rest.RequestOpt) ([]discord.Sticker, error) {
	return nil, nil
}

func (f *roleAPI) GetStickers(snowflake.ID, ...rest.RequestOpt) ([]discord.Sticker, error) {
	return nil, nil
}
