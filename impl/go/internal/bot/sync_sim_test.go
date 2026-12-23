package bot

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"maps"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/disgoorg/snowflake/v2"

	"github.com/nullposters/ciabot/impl/go/internal/store"
)

// A simulation of several bots in one server, checked against the spec rather than against the code:
// whatever order changes, sends, failures and reads come in, once every bot has read the whole
// channel they all hold what it says, and a message is counted once unless the spec lets it go.
//
// Every counted message has an author of its own, and every recorded one a channel of its own, so a
// message that counts twice, or is lost, shows by itself.

var (
	simSeed = flag.Uint64("sync.seed", 0, "run only this simulation")
	simFrom = flag.Uint64("sync.from", 1, "the first simulation to run")
	simRuns = flag.Int("sync.runs", 60, "how many simulations to run")
	simOps  = flag.Int("sync.ops", 150, "how many steps each simulation takes")
)

func TestSyncSimulation(t *testing.T) {
	run := func(seed uint64) {
		t.Run(fmt.Sprintf("seed %d", seed), func(t *testing.T) {
			t.Parallel()
			newSyncSim(t, seed).run(*simOps)
		})
	}
	if *simSeed != 0 {
		run(*simSeed)
		return
	}
	for i := range *simRuns {
		run(*simFrom + uint64(i))
	}
}

var (
	simTallies = []string{"t0", "t1", "t2"}
	simPeople  = []snowflake.ID{101, 102, 103}
)

// simMessage is one message in the simulated sync channel.
type simMessage struct {
	id     snowflake.ID
	author int
	body   []byte
	// sentAt is when it was sent, on the simulation's clock.
	sentAt int
}

// simThing is what holds a message: a tally's counts or a person's dossier.
type simThing struct {
	tally  string
	person snowflake.ID
}

// simKey is one message in one thing.
type simKey struct {
	thing   simThing
	message snowflake.ID
}

type simBot struct {
	index  int
	s      *syncer
	st     *store.Store
	cursor int // how many of the channel's messages it has read
	// failing is how the next sends go: how many work, and whether the one that fails arrives anyway.
	failing bool
	works   int
	arrives bool
	// held is what it holds after its last step.
	held map[simThing]map[snowflake.ID]int
	// unread are the messages it counted itself without having read an event for them.
	unread map[simKey]bool
}

type syncSim struct {
	t       *testing.T
	rng     *rand.Rand
	clock   int
	bots    []*simBot
	channel []simMessage
	next    snowflake.ID
	log     []string
}

func newSyncSim(t *testing.T, seed uint64) *syncSim {
	sim := &syncSim{t: t, rng: rand.New(rand.NewPCG(seed, 242)), next: syncMessageID}
	n := 2 + sim.rng.IntN(2)
	var ids []snowflake.ID
	for i := range n + 1 { // the last only reads
		ids = append(ids, syncTestSelf+snowflake.ID(i))
	}
	for i := range ids {
		sim.bots = append(sim.bots, sim.newBot(i, ids))
	}
	return sim
}

func (sim *syncSim) newBot(i int, ids []snowflake.ID) *simBot {
	t := sim.t
	st, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "sim.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	b := &simBot{index: i, st: st, unread: map[simKey]bool{}}
	b.s = &syncer{
		st: st, guild: syncTestGuild, self: ids[i], dossiers: true, log: slog.New(slog.DiscardHandler),
		send: simSend(func(body []byte) (id snowflake.ID, err error) {
			fails := b.failing && b.works == 0
			b.works--
			if !fails || b.arrives {
				sim.clock++
				id = snowflake.ID(1<<62) + snowflake.ID(len(sim.channel))
				sim.channel = append(sim.channel, simMessage{id: id, author: i, body: slices.Clone(body), sentAt: sim.clock})
			}
			if fails {
				return 0, errors.New("no answer from Discord")
			}
			return id, nil
		}),
	}
	for j, id := range ids {
		if j != i {
			b.s.peers = append(b.s.peers, id)
		}
	}
	if _, err := st.UpdateSettings(t.Context(), syncTestGuild, func(*store.Settings) error { return nil }); err != nil {
		t.Fatal(err)
	}
	sim.check(st.CreateTally(t.Context(), syncTestGuild, simTally("t0")))
	startSimSyncer(t, b.s)
	st.SetListener(b.s.changed)
	b.held = simHeld(t, b)
	return b
}

func simTally(name string) store.Tally {
	return store.Tally{Name: name, Words: []store.Word{{Text: name}}, Reaction: "🐾"}
}

func (sim *syncSim) check(err error) {
	sim.t.Helper()
	if err != nil {
		sim.t.Fatalf("%v\n%s", err, strings.Join(sim.log, "\n"))
	}
}

func (sim *syncSim) note(b *simBot, format string, args ...any) {
	sim.log = append(sim.log, fmt.Sprintf("%4d bot %d: ", sim.clock, b.index)+fmt.Sprintf(format, args...))
}

func pickOne[T any](sim *syncSim, from []T) T { return from[sim.rng.IntN(len(from))] }

func (sim *syncSim) run(ops int) {
	writers := sim.bots[:len(sim.bots)-1]
	for range ops {
		sim.clock++
		b := pickOne(sim, writers)
		switch n := sim.rng.IntN(100); {
		case n < 30:
			sim.count(b)
		case n < 40:
			sim.record(b)
		case n < 62:
			sim.read(b, 1+sim.rng.IntN(4))
		case n < 78:
			sim.flush(b)
		default:
			sim.change(b)
		}
	}
	// Everyone catches up: nothing fails any more.
	for range 4 {
		for _, b := range writers {
			b.failing = false
			if !b.s.flush(sim.t.Context(), syncTestNow) {
				sim.t.Fatal("not sent")
			}
		}
		for _, b := range sim.bots {
			sim.read(b, len(sim.channel))
		}
	}
	sim.verify()
}

// message is a new message in the server, and the bots that act on it: at times two of them.
func (sim *syncSim) message(b *simBot) (snowflake.ID, []*simBot) {
	sim.next++
	bots := []*simBot{b}
	if other := pickOne(sim, sim.bots[:len(sim.bots)-1]); other != b && sim.rng.IntN(3) == 0 {
		bots = append(bots, other)
	}
	return sim.next, bots
}

// step looks at what a bot holds after a step of its own, and fails if it let go of a message without
// a reason. taken tells whether the step was one.
func (sim *syncSim) step(b *simBot, taken func(simKey) bool) {
	sim.t.Helper()
	now := simHeld(sim.t, b)
	for thing, messages := range b.held {
		for message := range messages {
			k := simKey{thing, message}
			if _, kept := now[thing][message]; !kept && message != 7 && !taken(k) {
				sim.t.Errorf("at %d, bot %d lost message %d of %v", sim.clock, b.index, message-syncMessageID, thing)
			}
		}
	}
	b.held = now
}

// nothing is the reason a step has that may not take any message away.
func nothing(simKey) bool { return false }

func (sim *syncSim) count(b *simBot) {
	tally := pickOne(sim, simTallies)
	message, bots := sim.message(b)
	for _, b := range bots {
		_, counted, err := b.st.Increment(sim.t.Context(), syncTestGuild, tally, message, syncTestNow, message)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		sim.check(err)
		if counted {
			sim.note(b, "counts %d for %s", message-syncMessageID, tally)
			b.unread[simKey{simThing{tally: tally}, message}] = true
		}
		sim.step(b, nothing)
	}
}

func (sim *syncSim) record(b *simBot) {
	person := pickOne(sim, simPeople)
	message, bots := sim.message(b)
	for _, b := range bots {
		recorded, err := b.st.RecordEnlisted(sim.t.Context(), syncTestGuild, store.EnlistRecord{
			User: person, Message: message, Day: store.EnlistDay(syncTestNow),
			Totals: store.EnlistTotals{Messages: 1, Channels: map[snowflake.ID]int{message: 1}},
		}, syncTestNow)
		sim.check(err)
		if recorded {
			sim.note(b, "records %d for %d", message-syncMessageID, person)
			b.unread[simKey{simThing{person: person}, message}] = true
		}
		sim.step(b, nothing)
	}
}

func (sim *syncSim) flush(b *simBot) {
	b.failing, b.works, b.arrives = sim.rng.IntN(3) == 0, sim.rng.IntN(2), sim.rng.IntN(2) == 0
	sent := len(sim.channel)
	if sim.rng.IntN(12) == 0 {
		err := b.s.push(sim.t.Context(), syncTestNow)
		sim.note(b, "pushes: %v", err)
	} else {
		sim.note(b, "flushes: %t", b.s.flush(sim.t.Context(), syncTestNow))
	}
	sim.step(b, nothing)
	for _, m := range sim.channel[sent:] {
		for _, e := range simEvents(sim.t, m) {
			for thing, value := range e.sets {
				if !maps.Equal(value, b.held[thing]) {
					sim.t.Errorf("at %d, bot %d sent %v for %v, but holds %v", sim.clock, b.index, value, thing, b.held[thing])
				}
			}
		}
	}
}

func (sim *syncSim) read(b *simBot, n int) {
	for ; n > 0 && b.cursor < len(sim.channel); n-- {
		m := sim.channel[b.cursor]
		events, ok := b.s.read(m.body)
		if !ok {
			sim.t.Fatal("a sync message can't be read")
		}
		if sim.rng.IntN(10) == 0 { // the database fails: nothing may change
			ctx, cancel := context.WithCancel(sim.t.Context())
			cancel()
			if applySim(ctx, b.s, sim.bots[m.author].s.self, m.id, events, syncTestNow) == nil {
				sim.t.Fatal("applied without a database")
			}
		}
		sim.check(applySim(sim.t.Context(), b.s, sim.bots[m.author].s.self, m.id, events, syncTestNow))
		b.cursor++
		sim.note(b, "reads message %d", b.cursor-1)
		taken, gone := map[simKey]bool{}, map[simThing]bool{}
		for _, e := range simEvents(sim.t, m) {
			if e.key != (simKey{}) {
				delete(b.unread, e.key)
				delete(taken, e.key)
				continue
			}
			for thing, messages := range b.held {
				value, set := e.sets[thing]
				if e.tallies != nil && thing.tally != "" && !slices.Contains(e.tallies, thing.tally) ||
					thing.person != 0 && value == nil && (set || e.all) {
					gone[thing] = true
				}
				for message := range messages {
					if _, kept := value[message]; !kept && (set || e.all || gone[thing]) {
						taken[simKey{thing, message}] = true
					}
				}
			}
		}
		sim.step(b, func(k simKey) bool {
			// A message it hasn't read back goes only with the tally or dossier it is in. When its event
			// is in the channel already, that is so even if the bot's own later settings make the tally
			// again: the event finds no tally. A deleted dossier never gets its messages back.
			lost := gone[k.thing] && (k.thing.person != 0 || sim.sent(b, k))
			return taken[k] && (!b.unread[k] || lost || !sim.has(b, k.thing))
		})
	}
}

// sent reports whether a bot's own event for a message waits in the channel for it to read.
func (sim *syncSim) sent(b *simBot, k simKey) bool {
	for _, m := range sim.channel[b.cursor:] {
		if m.author == b.index && slices.ContainsFunc(simEvents(sim.t, m), func(e simEvent) bool { return e.key == k }) {
			return true
		}
	}
	return false
}

// has reports whether a bot has a tally or dossier.
func (sim *syncSim) has(b *simBot, thing simThing) bool {
	if thing.person != 0 {
		enlisted, err := b.st.Enlisted(sim.t.Context(), syncTestGuild, thing.person)
		sim.check(err)
		return enlisted
	}
	_, err := b.st.Tally(sim.t.Context(), syncTestGuild, thing.tally)
	if errors.Is(err, store.ErrNotFound) {
		return false
	}
	sim.check(err)
	return true
}

// change makes a change by command on a bot.
func (sim *syncSim) change(b *simBot) {
	ctx, st := sim.t.Context(), b.st
	tally, person := pickOne(sim, simTallies), pickOne(sim, simPeople)
	cleared := map[simThing]bool{}
	clearTally := func(name string) { cleared[simThing{tally: name}] = true }
	defer func() { sim.step(b, func(k simKey) bool { return cleared[k.thing] }) }()
	notFound := func(err error) {
		if !errors.Is(err, store.ErrNotFound) {
			sim.check(err)
		}
	}
	switch sim.rng.IntN(12) {
	case 0, 1:
		_, err := st.UpdateSettings(ctx, syncTestGuild, func(s *store.Settings) error {
			s.Words = append(s.Words, store.Word{Text: fmt.Sprintf("word%d", sim.clock)})
			if len(s.Words) > 20 {
				s.Words = s.Words[10:]
			}
			return nil
		})
		sim.check(err)
		sim.note(b, "adds a word")
	case 2:
		if err := st.CreateTally(ctx, syncTestGuild, simTally(tally)); !errors.Is(err, store.ErrExists) {
			sim.check(err)
			clearTally(tally)
			sim.note(b, "creates %s", tally)
		}
	case 3:
		notFound(st.DeleteTally(ctx, syncTestGuild, tally))
		clearTally(tally)
		sim.note(b, "deletes %s", tally)
		if sim.rng.IntN(2) == 0 {
			if err := st.CreateTally(ctx, syncTestGuild, simTally(tally)); !errors.Is(err, store.ErrExists) {
				sim.check(err)
			}
			sim.note(b, "creates %s again", tally)
		}
	case 4:
		notFound(st.ResetTally(ctx, syncTestGuild, tally))
		clearTally(tally)
		sim.note(b, "resets %s", tally)
	case 5: // imports data
		file := store.EnlistFile{User: person, Enlisted: syncTestNow.Add(time.Duration(sim.clock) * time.Second), Days: map[int64]store.EnlistTotals{
			store.EnlistDay(syncTestNow) - 1: {Messages: sim.clock},
		}}
		_, err := st.ImportData(ctx, syncTestGuild, store.DataImport{
			Counts: map[string][]store.TallyCount{tally: {{UserID: 7, Count: sim.clock, Last: syncTestNow}}},
			Raads:  []store.RaadsScore{{UserID: person, Score: sim.clock % store.MaxRaadsScore}},
			Files:  []store.EnlistFile{file},
		})
		sim.check(err)
		clearTally(tally)
		cleared[simThing{person: person}] = true
		sim.note(b, "imports data for %s and %d", tally, person)
	case 6: // imports settings with other tallies
		names := slices.DeleteFunc(slices.Clone(simTallies), func(string) bool { return sim.rng.IntN(2) == 0 })
		var had []string
		sim.check(st.ImportSettings(ctx, syncTestGuild, func(s *store.Settings, tallies *[]store.Tally) error {
			for _, t := range *tallies {
				had = append(had, t.Name)
			}
			s.BaseChance = sim.clock % 80
			*tallies = nil
			for _, name := range names {
				*tallies = append(*tallies, simTally(name))
			}
			return nil
		}))
		for _, name := range simTallies {
			if !slices.Contains(names, name) || !slices.Contains(had, name) {
				clearTally(name)
			}
		}
		sim.note(b, "imports settings with tallies %v", names)
	case 7:
		if sim.rng.IntN(2) == 0 {
			sim.check(st.SetRaads(ctx, syncTestGuild, person, sim.clock%store.MaxRaadsScore))
		} else {
			notFound(st.DeleteRaads(ctx, syncTestGuild, person))
		}
		sim.note(b, "changes the score of %d", person)
	case 8:
		_, err := st.UpdateSettings(ctx, syncTestGuild, func(s *store.Settings) error {
			s.PausedForever = !s.PausedForever
			return nil
		})
		sim.check(err)
		sim.note(b, "pauses or resumes")
	default:
		if sim.rng.IntN(3) == 0 {
			_, err := st.DeleteEnlistFile(ctx, syncTestGuild, person)
			sim.check(err)
			cleared[simThing{person: person}] = true
			sim.note(b, "forgets %d", person)
		}
		if sim.rng.IntN(4) != 0 {
			opened, err := st.Enlist(ctx, syncTestGuild, person, syncTestNow.Add(time.Duration(sim.clock)*time.Second))
			sim.check(err)
			if opened {
				cleared[simThing{person: person}] = true
				sim.note(b, "enlists %d", person)
			}
		}
	}
}

// simEvent is a sync event, read independently of the code under test.
type simEvent struct {
	kind string
	// key is the message of a count or record.
	key simKey
	// sets are the messages in each thing the event replaces, nil for a thing it leaves without
	// a holder. tallies, when not nil, are the server's tallies after it.
	sets    map[simThing]map[snowflake.ID]int
	tallies []string
	// opens is someone whose file it opens or keeps, without days.
	opens snowflake.ID
	// all is set for a state: everything it doesn't name is gone.
	all bool
}

func simEvents(t *testing.T, m simMessage) []simEvent {
	t.Helper()
	obj, err := decodeSim(m.body)
	if err != nil {
		t.Fatal(err)
	}
	list := func(v any) []map[string]any {
		var out []map[string]any
		items, _ := v.([]any)
		for _, item := range items {
			out = append(out, item.(map[string]any))
		}
		return out
	}
	id := func(v any) snowflake.ID { return mustID(t, v.(string)) }
	number := func(v any) int { return int(v.(float64)) }
	countsOf := func(v any) map[snowflake.ID]int {
		out := map[snowflake.ID]int{}
		for _, c := range list(v) {
			out[id(c["user"])] = number(c["count"])
		}
		return out
	}
	daysOf := func(v any) map[snowflake.ID]int {
		out := map[snowflake.ID]int{}
		for _, day := range list(v) {
			totals := day["totals"].(map[string]any)
			channels, _ := totals["channels"].(map[string]any)
			for channel, n := range channels {
				out[id(channel)] += number(n)
			}
			// The imported days have messages but no channels.
			if len(channels) == 0 {
				out[7] = number(totals["messages"])
			}
		}
		return out
	}
	namesOf := func(file any) []string {
		names := []string{}
		for _, name := range simTallies {
			if strings.Contains(file.(string), fmt.Sprintf("name = %q", name)) {
				names = append(names, name)
			}
		}
		return names
	}
	var out []simEvent
	for _, raw := range list(obj["events"]) {
		e := simEvent{kind: raw["type"].(string), sets: map[simThing]map[snowflake.ID]int{}}
		switch e.kind {
		case "count":
			e.key = simKey{simThing{tally: raw["tally"].(string)}, id(raw["message"])}
		case "record":
			e.key = simKey{simThing{person: id(raw["user"])}, id(raw["message"])}
		case "counts":
			e.sets[simThing{tally: raw["tally"].(string)}] = countsOf(raw["counts"])
		case "dossier":
			person := simThing{person: id(raw["user"])}
			days, has := raw["days"]
			switch {
			case raw["enlisted"] == nil:
				e.sets[person] = nil
			case has:
				e.sets[person] = daysOf(days)
			default:
				e.opens = person.person
			}
		case "settings":
			e.tallies = namesOf(raw["file"])
		case "state":
			e.all, e.tallies = true, namesOf(raw["settings"])
			data := raw["data"].(map[string]any)
			for _, tally := range list(data["tallies"]) {
				e.sets[simThing{tally: tally["name"].(string)}] = countsOf(tally["counts"])
			}
			for _, f := range list(data["dossiers"]) {
				e.sets[simThing{person: id(f["user"])}] = daysOf(f["days"])
			}
		}
		out = append(out, e)
	}
	return out
}

// verify checks every bot against the channel, read as section 13.4 of the spec says.
func (sim *syncSim) verify() {
	t := sim.t
	defer func() {
		if t.Failed() {
			for i, m := range sim.channel {
				sim.log = append(sim.log, fmt.Sprintf("message %d, sent at %d by bot %d: %+v", i, m.sentAt, m.author, simEvents(t, m)))
			}
			t.Logf("steps:\n%s", strings.Join(sim.log, "\n"))
		}
	}()
	model := map[simThing]map[snowflake.ID]int{{tally: "t0"}: {}}
	seen := map[simKey]bool{}
	// skipped are the messages whose event found nothing to hold it: an event with a value that has them
	// can be followed by another event for them, which the spec counts again.
	skipped := map[simKey]bool{}
	for _, m := range sim.channel {
		replace := func(thing simThing, value map[snowflake.ID]int) {
			if value == nil {
				delete(model, thing)
			} else {
				model[thing] = maps.Clone(value)
			}
		}
		for _, e := range simEvents(t, m) {
			if e.key != (simKey{}) {
				switch holder, held := model[e.key.thing]; {
				case !held:
					skipped[e.key] = true
				case !seen[e.key]:
					seen[e.key] = true
					holder[e.key.message]++
				}
				continue
			}
			if e.tallies != nil {
				for _, name := range simTallies {
					thing := simThing{tally: name}
					_, had := model[thing]
					switch want := slices.Contains(e.tallies, name); {
					case had && !want:
						replace(thing, nil)
					case !had && want:
						model[thing] = map[snowflake.ID]int{}
					}
				}
			}
			if e.opens != 0 && model[simThing{person: e.opens}] == nil {
				model[simThing{person: e.opens}] = map[snowflake.ID]int{}
			}
			for thing, value := range e.sets {
				if _, exists := model[thing]; exists || thing.person != 0 {
					replace(thing, value)
				}
			}
			if e.all {
				for thing := range maps.Clone(model) {
					if _, named := e.sets[thing]; !named {
						if thing.person != 0 {
							replace(thing, nil)
						} else {
							replace(thing, map[snowflake.ID]int{})
						}
					}
				}
			}
		}
	}
	for thing, messages := range model {
		for message, n := range messages {
			if n > 1 && message != 7 && !skipped[simKey{thing, message}] {
				t.Errorf("message %d counts %d times for %v", message-syncMessageID, n, thing)
			}
		}
	}

	want := simDump(t, sim.bots[len(sim.bots)-1])
	for _, b := range sim.bots {
		if b.s.pending() {
			t.Errorf("bot %d still has changes to send", b.index)
		}
		if n, m := simUnread(b.s); n > 0 || m > 0 {
			t.Errorf("bot %d still waits for %d messages it sent and %d it counted", b.index, n, m)
		}
		if got := simHeld(t, b); !maps.EqualFunc(got, model, maps.Equal[map[snowflake.ID]int, map[snowflake.ID]int]) {
			t.Errorf("bot %d holds\n%v\nbut the channel says\n%v", b.index, got, model)
		}
		if got := simDump(t, b); got != want {
			t.Errorf("bot %d keeps\n%s\nand the bot that only read\n%s", b.index, got, want)
		}
		for message := syncMessageID + 1; message <= sim.next; message++ {
			for _, tally := range simTallies {
				k := simKey{simThing{tally: tally}, message}
				if got := simSeen(t, b.st, store.SeenMessage{Kind: store.SeenCount, Scope: tally, Message: message}); got != seen[k] {
					t.Errorf("bot %d remembers message %d for %s: %t, want %t", b.index, message-syncMessageID, tally, got, seen[k])
				}
			}
		}
	}
}

// simHeld is what a bot counted and recorded, message by message.
func simHeld(t *testing.T, b *simBot) map[simThing]map[snowflake.ID]int {
	t.Helper()
	out := map[simThing]map[snowflake.ID]int{}
	tallies, err := b.st.Tallies(t.Context(), syncTestGuild)
	must(t)(nil, err)
	for _, tally := range tallies {
		held := map[snowflake.ID]int{}
		counts, err := b.st.TallyCounts(t.Context(), syncTestGuild, tally.Name)
		must(t)(nil, err)
		for _, c := range counts {
			held[c.UserID] = c.Count
		}
		out[simThing{tally: tally.Name}] = held
	}
	files, err := b.st.EnlistFiles(t.Context(), syncTestGuild)
	must(t)(nil, err)
	for _, f := range files {
		held := map[snowflake.ID]int{}
		for _, totals := range f.Days {
			for channel, n := range totals.Channels {
				held[channel] += n
			}
			if len(totals.Channels) == 0 {
				held[7] = totals.Messages
			}
		}
		out[simThing{person: f.User}] = held
	}
	return out
}

// simDump is everything sync keeps the same, as text.
func simDump(t *testing.T, b *simBot) string {
	t.Helper()
	data, err := dumpData(t.Context(), b.st, syncTestGuild, syncTestNow, dataDossiers)
	must(t)(nil, err)
	settings, err := b.st.Settings(t.Context(), syncTestGuild)
	must(t)(nil, err)
	tallies, err := b.st.Tallies(t.Context(), syncTestGuild)
	must(t)(nil, err)
	file, err := dumpSettings(settings, tallies, "")
	must(t)(nil, err)
	return string(data) + string(file)
}
