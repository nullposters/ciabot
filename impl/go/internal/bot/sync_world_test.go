package bot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"

	"github.com/nullposters/ciabot/impl/go/internal/store"
)

// A second simulation, for what TestSyncSimulation leaves out: the runner's reading and its whole
// loop, clean restarts, changes made before sync runs, messages that can't be fetched for a while or
// by their sender ever, hours going by, and people counted more than once. It only looks at the end,
// when every bot must hold what the channel says by section 13.4 of the spec.

const worldBots = 3

type worldMessage struct {
	id     snowflake.ID
	author int
	body   []byte
	// noFetch is the bot that can't fetch it, until the time fetchable. -1 for none.
	noFetch   int
	fetchable time.Time
}

type syncWorld struct {
	// mu guards the world and its bots' fields once several loops run.
	mu   sync.Mutex
	t    *testing.T
	rng  *rand.Rand
	now  func() time.Time
	seq  int
	bots [worldBots]*worldBot
	// channel is the sync channel. unfetchable makes some of its messages hard to fetch.
	channel     []*worldMessage
	unfetchable bool
	steps       []string
}

type worldBot struct {
	w     *syncWorld
	index int
	path  string
	st    *store.Store
	r     *syncRunner
	s     *syncer // nil when the runner's own loop runs
	// works is how many sends go through, and page how many messages a read gets. arrives is whether
	// a failed send arrives anyway. during runs in each send.
	works, page int
	arrives     bool
	during      func()
}

func worldID(i int) snowflake.ID { return syncTestSelf + snowflake.ID(i) }

func (w *syncWorld) note(format string, args ...any) {
	w.steps = append(w.steps, w.now().Format("02T15:04:05 ")+fmt.Sprintf(format, args...))
}

func (w *syncWorld) check(err error) {
	w.t.Helper()
	if err != nil && !errors.Is(err, store.ErrNotFound) && !errors.Is(err, store.ErrExists) {
		w.t.Fatal(err)
	}
}

// id is a new message's ID: later than every one before.
func (w *syncWorld) id() snowflake.ID {
	w.seq++
	return snowflake.New(w.now()) + snowflake.ID(w.seq)
}

func (b *worldBot) GetStickers(snowflake.ID, ...rest.RequestOpt) ([]discord.Sticker, error) {
	return nil, nil
}

func (b *worldBot) GetMessages(_, _, _, after snowflake.ID, limit int, _ ...rest.RequestOpt) ([]discord.Message, error) {
	b.w.mu.Lock()
	defer b.w.mu.Unlock()
	if b.page == 0 {
		return nil, errors.New("no answer from Discord")
	}
	out := []discord.Message{}
	for i, m := range b.w.channel {
		if m.id > after && len(out) < min(limit, b.page) {
			out = append(out, discord.Message{ID: m.id, Author: discord.User{ID: worldID(m.author)},
				Attachments: []discord.Attachment{{Filename: syncFileName, URL: strconv.Itoa(i), Size: len(m.body)}}})
		}
	}
	return out, nil
}

func (b *worldBot) CreateMessage(_ snowflake.ID, create discord.MessageCreate, _ ...rest.RequestOpt) (*discord.Message, error) {
	b.w.mu.Lock()
	defer b.w.mu.Unlock()
	if b.during != nil {
		b.during()
	}
	fails := b.works == 0
	if fails && !b.arrives {
		return nil, errors.New("no answer from Discord")
	}
	body, err := io.ReadAll(create.Files[0].Reader)
	b.w.check(err)
	m := &worldMessage{id: b.w.id(), author: b.index, body: body, noFetch: -1}
	if b.w.unfetchable {
		switch b.w.rng.IntN(12) {
		case 0:
			m.noFetch, m.fetchable = b.w.rng.IntN(worldBots), b.w.now().Add(time.Duration(b.w.rng.IntN(20))*time.Minute)
		case 1:
			m.noFetch, m.fetchable = b.index, b.w.now().Add(1000*time.Hour)
		}
	}
	if fails && m.noFetch == b.index {
		// The other bots apply it, and this one can't know what was in it: the one case that needs a push,
		// as its log says.
		m.noFetch = -1
	}
	b.w.channel = append(b.w.channel, m)
	b.w.note("  bot %d posts %d: %.300s", b.index, len(b.w.channel)-1, body)
	if fails {
		return nil, errors.New("no answer from Discord")
	}
	b.works--
	return &discord.Message{ID: m.id}, nil
}

func (b *worldBot) fetch(_ context.Context, url string, _ int) ([]byte, error) {
	b.w.mu.Lock()
	defer b.w.mu.Unlock()
	i, err := strconv.Atoi(url)
	b.w.check(err)
	if m := b.w.channel[i]; m.noFetch != b.index || !b.w.now().Before(m.fetchable) {
		return m.body, nil
	}
	return nil, errors.New("no answer from Discord")
}

// connect makes the bot's runner, which hears changes from now on.
func (b *worldBot) connect() {
	w := b.w
	var peers []snowflake.ID
	for i := range worldBots {
		if i != b.index {
			peers = append(peers, worldID(i))
		}
	}
	b.r = &syncRunner{
		channel: syncTestChannel, peers: peers, act: true, dossiers: true, st: b.st, api: b, fetch: b.fetch, now: w.now,
		self: func() snowflake.ID { return worldID(b.index) }, info: fakeSyncInfo{guild: syncTestGuild},
		log: slog.New(slog.DiscardHandler), synced: &syncedGuild{}, wake: make(chan struct{}, 1),
	}
	b.r.hearEarly(w.t.Context())
	b.works, b.page = 1<<30, 1<<30
}

// begin starts syncing without the loop: the simulation says when to read and send.
func (b *worldBot) begin() {
	b.s = &syncer{
		st: b.st, guild: syncTestGuild, self: worldID(b.index), peers: b.r.peers, dossiers: true, log: b.r.log,
		send: func(_ context.Context, _ string, body []byte) (snowflake.ID, error) {
			m, err := b.CreateMessage(0, discord.MessageCreate{Files: []*discord.File{{Reader: bytes.NewReader(body)}}})
			if err != nil {
				return 0, err
			}
			return m.ID, nil
		},
	}
	b.w.check(b.r.hearChanges(b.w.t.Context(), b.s))
}

func newSyncWorld(t *testing.T, seed uint64, now func() time.Time) *syncWorld {
	w := &syncWorld{t: t, rng: rand.New(rand.NewPCG(seed, 253)), now: now}
	for i := range w.bots {
		b := &worldBot{w: w, index: i, path: filepath.Join(t.TempDir(), "world.db")}
		w.bots[i] = b
		b.open()
		w.check(b.st.CreateTally(t.Context(), syncTestGuild, simTally("t0")))
		w.check(b.st.SetSyncCursor(t.Context(), syncTestGuild, 1))
	}
	return w
}

func (b *worldBot) open() {
	st, err := store.Open(b.w.t.Context(), b.path)
	b.w.check(err)
	b.st = st
}

// message is a new message in the server that this bot, and at times another, counts or records.
func (w *syncWorld) message(b *worldBot) {
	id := w.id()
	bots := []*worldBot{b}
	if other := w.bots[w.rng.IntN(worldBots)]; b.s != nil && other != b && w.rng.IntN(4) == 0 {
		bots = append(bots, other)
	}
	tally, user := fmt.Sprintf("t%d", w.rng.IntN(3)), snowflake.ID(101+w.rng.IntN(3))
	at, count := id.Time().Truncate(time.Second), w.rng.IntN(3) > 0
	for _, b := range bots {
		w.note("bot %d: message %d of %d, for %s %t", b.index, id, user, tally, count)
		var err error
		if count {
			_, _, err = b.st.Increment(w.t.Context(), syncTestGuild, tally, user, at, id)
		} else {
			_, err = b.st.RecordEnlisted(w.t.Context(), syncTestGuild, store.EnlistRecord{User: user, Message: id, Day: store.EnlistDay(at),
				Totals: store.EnlistTotals{Messages: 1, Channels: map[snowflake.ID]int{55: 1}}}, w.now())
		}
		w.check(err)
	}
}

// change makes a change by command.
func (w *syncWorld) change(b *worldBot) {
	ctx, st := w.t.Context(), b.st
	tally, user := fmt.Sprintf("t%d", w.rng.IntN(3)), snowflake.ID(101+w.rng.IntN(3))
	n, at := 21+w.rng.IntN(60), w.now().Truncate(time.Second)
	create := func() { w.check(st.CreateTally(ctx, syncTestGuild, simTally(tally))) }
	drop := func() { w.check(st.DeleteTally(ctx, syncTestGuild, tally)) }
	enlist := func() { _, err := st.Enlist(ctx, syncTestGuild, user, at); w.check(err) }
	forget := func() { _, err := st.DeleteEnlistFile(ctx, syncTestGuild, user); w.check(err) }
	settings := func(fn func(*store.Settings)) {
		_, err := st.UpdateSettings(ctx, syncTestGuild, func(s *store.Settings) error { fn(s); return nil })
		w.check(err)
	}
	changes := []struct {
		name string
		do   func()
	}{
		{"max chance", func() { settings(func(s *store.Settings) { s.MaxChance = n }) }},
		{"pause", func() { settings(func(s *store.Settings) { s.PausedForever = n%2 == 0 }) }},
		{"create", create}, {"create", create}, {"delete", drop},
		{"make again", func() { drop(); create() }},
		{"reset", func() { w.check(st.ResetTally(ctx, syncTestGuild, tally)) }},
		{"score", func() { w.check(st.SetRaads(ctx, syncTestGuild, user, n)) }},
		{"delete score", func() { w.check(st.DeleteRaads(ctx, syncTestGuild, user)) }},
		{"enlist", enlist}, {"enlist", enlist}, {"forget", forget},
		{"enlist again", func() { forget(); enlist() }},
		{"import", func() {
			_, err := st.ImportData(ctx, syncTestGuild, store.DataImport{
				Counts: map[string][]store.TallyCount{tally: {{UserID: 7, Count: n, Last: at}}},
				Raads:  []store.RaadsScore{{UserID: user, Score: n}},
				Files:  []store.EnlistFile{{User: user, Enlisted: at, Days: map[int64]store.EnlistTotals{store.EnlistDay(at): {Messages: n}}}},
			})
			w.check(err)
		}},
	}
	c := changes[w.rng.IntN(len(changes))]
	w.note("bot %d: %s %s %d %d", b.index, c.name, tally, user, n)
	c.do()
}

func (w *syncWorld) anything(b *worldBot) {
	if w.rng.IntN(2) == 0 {
		w.message(b)
	} else {
		w.change(b)
	}
}

// verify checks every bot against the channel.
func (w *syncWorld) verify() {
	t := w.t
	m := newWorldModel()
	for _, message := range w.channel {
		m.apply(t, message.body, w.now())
	}
	want := m.text(t)
	for _, b := range w.bots {
		if got := b.holds(); got != want {
			t.Errorf("bot %d holds\n%s\nbut the channel says\n%s", b.index, got, want)
		}
	}
	if t.Failed() {
		t.Logf("steps:\n%s", strings.Join(w.steps, "\n"))
	}
}

func (b *worldBot) holds() string {
	t := b.w.t
	raw, err := dumpData(t.Context(), b.st, syncTestGuild, b.w.now(), dataDossiers)
	must(t)(nil, err)
	settings, err := b.st.Settings(t.Context(), syncTestGuild)
	must(t)(nil, err)
	m := newWorldModel()
	m.Chance = settings.MaxChance
	var d worldData
	must(t)(nil, json.Unmarshal(raw, &d))
	clear(m.Tallies)
	for _, tally := range d.Tallies {
		m.Tallies[tally.Name] = map[string]worldCount{}
	}
	m.data(d)
	return m.text(t)
}

// worldEvent is a sync event, and worldData a data file, as far as this simulation makes them.
type worldEvent struct {
	Type, File, Tally, User, Message, Settings string
	Enlisted, Score                            *int64
	Pause                                      any
	At, Day                                    int64
	Counts                                     []worldUserCount
	Days                                       []worldDay
	Totals                                     worldTotals
	Data                                       worldData
}

type worldData struct {
	Pause   any
	Tallies []struct {
		Name   string
		Counts []worldUserCount
	}
	Raads []struct {
		User  string
		Score int64
	}
	Dossiers []struct {
		User     string
		Enlisted int64
		Days     []worldDay
	}
}

type worldUserCount struct {
	User        string
	Count, Last int64
}

type worldDay struct {
	Day    int64
	Totals worldTotals
}

type worldTotals struct {
	Messages int64
	Channels map[string]int64
}

type worldCount struct{ N, Last int64 }

type worldFile struct {
	Enlisted int64
	Days     map[int64]worldTotals
}

// worldModel is what a server holds.
type worldModel struct {
	Tallies map[string]map[string]worldCount
	Files   map[string]*worldFile
	Raads   map[string]int64
	Pause   any
	Chance  int
	seen    map[string]bool
}

func newWorldModel() *worldModel {
	return &worldModel{Tallies: map[string]map[string]worldCount{"t0": {}}, Files: map[string]*worldFile{}, Raads: map[string]int64{},
		Chance: store.DefaultSettings().MaxChance, seen: map[string]bool{}}
}

func (m *worldModel) text(t *testing.T) string {
	out, err := json.Marshal(m)
	must(t)(nil, err)
	return string(out)
}

func worldCounts(counts []worldUserCount) map[string]worldCount {
	out := map[string]worldCount{}
	for _, c := range counts {
		out[c.User] = worldCount{c.Count, c.Last}
	}
	return out
}

func worldDays(days []worldDay) map[int64]worldTotals {
	out := map[int64]worldTotals{}
	for _, d := range days {
		out[d.Day] = worldTotals{d.Totals.Messages, maps.Clone(d.Totals.Channels)}
	}
	return out
}

func (m *worldModel) data(d worldData) {
	m.Pause = d.Pause
	for name := range m.Tallies {
		m.Tallies[name] = map[string]worldCount{}
	}
	for _, tally := range d.Tallies {
		if m.Tallies[tally.Name] != nil {
			m.Tallies[tally.Name] = worldCounts(tally.Counts)
		}
	}
	clear(m.Raads)
	for _, r := range d.Raads {
		m.Raads[r.User] = r.Score
	}
	clear(m.Files)
	for _, f := range d.Dossiers {
		m.Files[f.User] = &worldFile{f.Enlisted, worldDays(f.Days)}
	}
}

func (m *worldModel) settings(t *testing.T, file string) {
	var f struct {
		Max     int `toml:"max_chance"`
		Tallies []struct{ Name string }
	}
	_, err := toml.Decode(file, &f)
	must(t)(nil, err)
	m.Chance = f.Max
	before := m.Tallies
	m.Tallies = map[string]map[string]worldCount{}
	for _, tally := range f.Tallies {
		m.Tallies[tally.Name] = before[tally.Name]
		if m.Tallies[tally.Name] == nil {
			m.Tallies[tally.Name] = map[string]worldCount{}
		}
	}
}

func (m *worldModel) apply(t *testing.T, body []byte, now time.Time) {
	var message struct{ Events []worldEvent }
	must(t)(nil, json.Unmarshal(body, &message))
	// first reports whether a message adds up: it isn't old, and didn't before.
	first := func(e worldEvent) bool {
		key := e.Type + e.Tally + e.Message
		if m.seen[key] {
			return false
		}
		m.seen[key] = true
		return !mustID(t, e.Message).Time().Before(now.Add(-syncRemember))
	}
	for _, e := range message.Events {
		file := m.Files[e.User]
		switch e.Type {
		case "settings":
			m.settings(t, e.File)
		case "state":
			m.settings(t, e.Settings)
			m.data(e.Data)
		case "pause":
			m.Pause = e.Pause
		case "raads":
			delete(m.Raads, e.User)
			if e.Score != nil {
				m.Raads[e.User] = *e.Score
			}
		case "counts":
			if m.Tallies[e.Tally] != nil {
				m.Tallies[e.Tally] = worldCounts(e.Counts)
			}
		case "dossier":
			switch {
			case e.Enlisted == nil:
				delete(m.Files, e.User)
				continue
			case file == nil:
				file = &worldFile{Days: map[int64]worldTotals{}}
				m.Files[e.User] = file
			}
			file.Enlisted = *e.Enlisted
			if e.Days != nil {
				file.Days = worldDays(e.Days)
			}
		case "count":
			if tally := m.Tallies[e.Tally]; tally != nil && first(e) {
				tally[e.User] = worldCount{tally[e.User].N + 1, max(tally[e.User].Last, e.At)}
			}
		case "record":
			if file == nil || !first(e) {
				continue
			}
			day := file.Days[e.Day]
			if day.Channels == nil {
				day.Channels = map[string]int64{}
			}
			day.Messages += e.Totals.Messages
			for channel, n := range e.Totals.Channels {
				day.Channels[channel] += n
			}
			file.Days[e.Day] = day
		}
	}
}

// TestSyncWorld picks each read, send and restart itself.
func TestSyncWorld(t *testing.T) {
	for i := range uint64(*simRuns) / 2 {
		t.Run(fmt.Sprintf("seed %d", *simFrom+i), func(t *testing.T) {
			t.Parallel()
			now := syncTestNow
			w := newSyncWorld(t, *simFrom+i, func() time.Time { return now })
			w.unfetchable = i%2 == 0
			for _, b := range w.bots {
				b.connect()
				b.begin()
			}
			defer func() {
				for _, b := range w.bots {
					b.st.Close()
				}
			}()
			ctx := t.Context()
			for range *simOps {
				now = now.Add(time.Duration(w.rng.IntN(8000)) * time.Millisecond)
				if w.rng.IntN(60) == 0 {
					now = now.Add(time.Duration(w.rng.IntN(30)) * time.Hour)
				}
				b := w.bots[w.rng.IntN(worldBots)]
				switch n := w.rng.IntN(100); {
				case n < 35:
					w.message(b)
				case n < 55:
					w.change(b)
				case n < 72:
					push := w.rng.IntN(14) == 0
					if w.rng.IntN(3) == 0 {
						b.works, b.arrives = w.rng.IntN(2), w.rng.IntN(2) == 0
					}
					w.note("bot %d: send, push %t, %d work", b.index, push, b.works)
					if push {
						b.s.push(ctx, now)
					} else {
						b.s.flush(ctx, now)
					}
					b.works, b.arrives = 1<<30, false
				case n < 76:
					w.restart(b)
				default:
					b.page = w.rng.IntN(5)
					w.note("bot %d: read %d", b.index, b.page)
					b.r.read(ctx, b.s)
					b.page = 1 << 30
				}
			}
			w.note("everyone catches up")
			for range 400 {
				now = now.Add(7 * time.Minute)
				for _, b := range w.bots {
					b.s.flush(ctx, now)
					b.r.read(ctx, b.s)
				}
				if !slices.ContainsFunc(w.bots[:], func(b *worldBot) bool { return !b.settled() }) {
					break
				}
			}
			for _, b := range w.bots {
				if !b.settled() {
					t.Errorf("bot %d hasn't sent or read everything", b.index)
				}
			}
			w.verify()
		})
	}
}

// settled reports whether a bot has nothing left to send or read.
func (b *worldBot) settled() bool {
	sent, unread := simUnread(b.s)
	cursor, _, err := b.st.SyncCursor(b.w.t.Context(), syncTestGuild)
	b.w.check(err)
	last := b.w.channel[len(b.w.channel)-1].id
	return !b.s.pending() && sent == 0 && unread == 0 && cursor == last
}

// restart stops a bot as the loop does, and starts it again with changes before sync runs. A bot that
// can't read its own last messages back goes on: stopping would lose them, as its log says.
func (w *syncWorld) restart(b *worldBot) {
	b.s.flush(w.t.Context(), w.now())
	b.r.stuck.next = time.Time{}
	b.r.read(w.t.Context(), b.s)
	if sent, unread := simUnread(b.s); sent+unread > 0 {
		return
	}
	w.note("bot %d: restarts", b.index)
	w.check(b.st.Close())
	b.open()
	b.connect()
	s := b.s
	b.s = nil // only this bot sees what comes now
	for range w.rng.IntN(5) {
		w.anything(b)
	}
	b.s = s
	b.begin()
}

// TestSyncWorldLoop runs the runners' own loops, with outages, restarts and changes at any moment,
// also while a message is being sent.
func TestSyncWorldLoop(t *testing.T) {
	for i := range uint64(*simRuns) / 6 {
		t.Run(fmt.Sprintf("seed %d", *simFrom+i), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				time.Sleep(time.Until(syncTestNow)) // a bubble begins before Discord IDs do
				w := newSyncWorld(t, *simFrom+i, time.Now)
				var stop [worldBots]func()
				start := func(b *worldBot) {
					w.mu.Lock()
					defer w.mu.Unlock()
					b.connect()
					for range w.rng.IntN(3) {
						w.anything(b)
					}
					b.during = func() {
						if w.rng.IntN(3) == 0 {
							w.anything(b)
						}
					}
					ctx, cancel := context.WithCancel(t.Context())
					done := b.r.start(ctx)
					stop[b.index] = func() { cancel(); <-done }
				}
				for _, b := range w.bots {
					start(b)
					synctest.Wait()
				}
				for range *simOps {
					w.mu.Lock()
					pause := time.Duration(1+w.rng.IntN(3000)) * time.Millisecond
					w.mu.Unlock()
					time.Sleep(pause)
					synctest.Wait()
					w.mu.Lock()
					b, restart := w.bots[w.rng.IntN(worldBots)], false
					switch n := w.rng.IntN(20); {
					case n < 14:
						w.anything(b)
					case n < 16:
						b.page = 0
						b.works, b.arrives = 0, w.rng.IntN(2) == 0
					case n < 19:
						b.page, b.works = 1<<30, 1<<30
						b.r.announce()
					case b.page > 0 && b.works > 0:
						w.note("bot %d: restarts", b.index)
						b.during, restart = nil, true
					}
					w.mu.Unlock()
					if restart {
						stop[b.index]()
						start(b)
					}
					synctest.Wait()
				}
				w.mu.Lock()
				for _, b := range w.bots {
					b.during, b.page, b.works = nil, 1<<30, 1<<30
				}
				w.mu.Unlock()
				time.Sleep(5 * time.Minute)
				synctest.Wait()
				w.verify()
				for _, b := range w.bots {
					stop[b.index]()
					b.st.Close()
				}
			})
		})
	}
}
