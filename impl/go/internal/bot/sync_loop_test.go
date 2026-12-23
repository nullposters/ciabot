package bot

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/disgoorg/disgo"
	disgobot "github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/cache"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/gateway"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"

	"github.com/nullposters/ciabot/impl/go/internal/store"
)

// echoAPI is a sync channel this bot can read its own messages back from.
type echoAPI struct {
	*fakeSyncAPI
	t     *testing.T
	mu    sync.Mutex // guards the channel and files; tests change them in with
	files map[string][]byte
}

// with changes the channel while the loop runs.
func (e *echoAPI) with(change func()) {
	e.mu.Lock()
	defer e.mu.Unlock()
	change()
}

func (e *echoAPI) GetMessages(channel, around, before, after snowflake.ID, limit int, opts ...rest.RequestOpt) ([]discord.Message, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.fakeSyncAPI.GetMessages(channel, around, before, after, limit, opts...)
}

func (e *echoAPI) CreateMessage(channel snowflake.ID, m discord.MessageCreate, opts ...rest.RequestOpt) (*discord.Message, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, err := e.fakeSyncAPI.CreateMessage(channel, m, opts...); err != nil {
		return nil, err
	}
	data, err := io.ReadAll(m.Files[0].Reader)
	if err != nil {
		e.t.Error(err)
	}
	sent := syncChannelMessage(e.next(), syncTestSelf, syncFileName)
	e.add(sent, data)
	return &sent, nil
}

func (e *echoAPI) next() snowflake.ID { return snowflake.ID(9000 + len(e.messages)) }

func (e *echoAPI) add(m discord.Message, data []byte) {
	e.messages = append(e.messages, m)
	e.files[m.Attachments[0].URL] = data
}

// inLoop runs fn in a bubble with a runner that isn't started, over a store of its own. Look at api
// and the store only after synctest.Wait.
func inLoop(t *testing.T, fn func(t *testing.T, r *syncRunner, st *store.Store, api *echoAPI)) {
	synctest.Test(t, func(t *testing.T) {
		st, err := store.Open(t.Context(), t.TempDir()+"/test.db")
		must(t)(nil, err)
		defer st.Close()
		must(t)(nil, st.CreateTally(t.Context(), syncTestGuild, pets()))
		files := map[string][]byte{}
		api := &echoAPI{fakeSyncAPI: &fakeSyncAPI{}, t: t, files: files}
		r, _, _ := newTestRunner(t, api.fakeSyncAPI, files)
		r.st, r.api, r.now = st, api, time.Now
		fetch := r.fetch
		r.fetch = func(ctx context.Context, url string, most int) ([]byte, error) {
			api.mu.Lock()
			defer api.mu.Unlock()
			return fetch(ctx, url, most)
		}
		fn(t, r, st, api)
	})
}

// wait lets the loop run for a while.
func wait(d time.Duration) {
	time.Sleep(d)
	synctest.Wait()
}

func (e *echoAPI) cursor(st *store.Store) snowflake.ID {
	e.t.Helper()
	cursor, _, err := st.SyncCursor(e.t.Context(), syncTestGuild)
	must(e.t)(nil, err)
	return cursor
}

// Nothing goes out before the bot knows from where to read, and it finds that out by itself.
func TestSyncLoopWaitsForItsPlace(t *testing.T) {
	inLoop(t, func(t *testing.T, r *syncRunner, st *store.Store, api *echoAPI) {
		api.err = errors.New("outage")
		st.SetListener(r.early.changed)
		countPet(t, st, 0)
		ctx, cancel := context.WithCancel(t.Context())
		done := r.start(ctx)
		wait(30 * time.Second)
		if len(api.posted) != 0 || r.synced.in(syncTestGuild) != nil {
			t.Errorf("posted %d messages without a place to read from", len(api.posted))
		}
		api.with(func() { api.err = nil })
		wait(30 * time.Second)
		if len(api.posted) != 1 || r.synced.in(syncTestGuild) == nil {
			t.Errorf("posted %d messages after the outage, want 1", len(api.posted))
		}
		cancel()
		<-done
	})
}

// A message that can't be fetched for a while is tried again by itself, with nothing new to read.
func TestSyncLoopRetriesAMessage(t *testing.T) {
	inLoop(t, func(t *testing.T, r *syncRunner, st *store.Store, api *echoAPI) {
		ctx, cancel := context.WithCancel(t.Context())
		done := r.start(ctx)
		wait(time.Second)
		m := syncChannelMessage(api.next(), syncTestPeer, syncFileName)
		api.with(func() { api.messages = append(api.messages, m) })
		r.announce()
		wait(10 * time.Second)
		api.with(func() { api.files[m.Attachments[0].URL] = syncFile(t, countEvent(syncMessageID+1)) })
		wait(2 * syncRetryMost)
		if got := petsOf(t, st); got != 1 {
			t.Errorf("counted %d, want 1", got)
		}
		cancel()
		<-done
	})
}

// At shutdown the bot sends what waits and reads it back, even just after a failed read.
func TestSyncLoopReadsBackAtShutdown(t *testing.T) {
	inLoop(t, func(t *testing.T, r *syncRunner, st *store.Store, api *echoAPI) {
		ctx, cancel := context.WithCancel(t.Context())
		done := r.start(ctx)
		wait(time.Second)
		m := syncChannelMessage(api.next(), syncTestPeer, syncFileName)
		api.with(func() { api.messages = append(api.messages, m) })
		r.announce()
		wait(time.Second)
		api.with(func() { api.files[m.Attachments[0].URL] = syncFile(t, countEvent(syncMessageID+1)) })
		countPet(t, st, 0)
		cancel()
		<-done
		if len(api.posted) != 1 {
			t.Fatalf("posted %d messages, want 1", len(api.posted))
		}
		if got := api.cursor(st); got != api.next()-1 {
			t.Errorf("read up to %d, want its own message %d", got, api.next()-1)
		}
	})
}

func TestSyncLoopLeavesOutWhatTheServerLacks(t *testing.T) {
	inLoop(t, func(t *testing.T, r *syncRunner, st *store.Store, api *echoAPI) {
		r.info = fakeSyncInfo{guild: syncTestGuild, lacks: []snowflake.ID{501}}
		from, fromStore, sent, _ := newTestSyncer(t)
		must(t)(fromStore.UpdateSettings(t.Context(), syncTestGuild, func(s *store.Settings) error {
			s.ChannelMode, s.Channels = store.ChannelsAllow, []snowflake.ID{500, 501}
			return nil
		}))
		flushed(t, from)
		ctx, cancel := context.WithCancel(t.Context())
		done := r.start(ctx)
		wait(time.Second)
		api.with(func() { api.add(syncChannelMessage(api.next(), syncTestPeer, syncFileName), (*sent)[0].body) })
		r.announce()
		wait(time.Second)
		settings, err := st.Settings(t.Context(), syncTestGuild)
		must(t)(nil, err)
		if !slices.Equal(settings.Channels, []snowflake.ID{500}) {
			t.Errorf("channels %v, want 500", settings.Channels)
		}
		cancel()
		<-done
	})
}

// What is counted between listening and the servers being loaded is sent.
func TestSyncListensFromTheStart(t *testing.T) {
	inLoop(t, func(t *testing.T, r *syncRunner, st *store.Store, api *echoAPI) {
		client := &disgobot.Client{}
		client.EventManager = disgobot.NewEventManager(client)
		stop := r.listen(t.Context(), client)
		countPet(t, st, 0)
		client.EventManager.DispatchEvent(&events.GuildsReady{GenericEvent: events.NewGenericEvent(client, 0, 0)})
		wait(30 * time.Second)
		if len(api.posted) != 1 {
			t.Errorf("posted %d messages, want 1", len(api.posted))
		}
		stop()
	})
}

// A tally made before sync starts isn't one the channel has: a count the other bots skip is skipped
// here too.
func TestSyncEarlyTallyIsNotTheChannels(t *testing.T) {
	inLoop(t, func(t *testing.T, r *syncRunner, st *store.Store, api *echoAPI) {
		api.err = errors.New("outage")
		client := &disgobot.Client{}
		client.EventManager = disgobot.NewEventManager(client)
		stop := r.listen(t.Context(), client)
		must(t)(nil, st.CreateTally(t.Context(), syncTestGuild, simTally("early")))
		must(t)(nil, st.SetSyncCursor(t.Context(), syncTestGuild, 8999))
		count := countEvent(syncMessageID)
		count["tally"] = "early"
		api.with(func() { api.add(syncChannelMessage(api.next(), syncTestPeer, syncFileName), syncFile(t, count)) })
		client.EventManager.DispatchEvent(&events.GuildsReady{GenericEvent: events.NewGenericEvent(client, 0, 0)})
		api.with(func() { api.err = nil })
		wait(2 * syncRereadEvery)
		counts, err := st.TallyCounts(t.Context(), syncTestGuild, "early")
		must(t)(nil, err)
		if len(counts) != 0 {
			t.Error("counted a message the channel's records don't have")
		}
		stop()
	})
}

// The tallies a server starts with are on every bot, so counts for them apply from the first start.
func TestSyncKnowsTheDefaultTallies(t *testing.T) {
	st := openTestStore(t)
	r := &syncRunner{st: st, log: slog.New(slog.DiscardHandler)}
	r.hearEarly(t.Context())
	must(t)(st.EnsureGuild(t.Context(), syncTestGuild))
	s := &syncer{st: st, guild: syncTestGuild, self: syncTestSelf, log: r.log}
	must(t)(nil, r.hearChanges(t.Context(), s))
	name := store.DefaultTallies()[0].Name
	count := countEvent(syncMessageID)
	count["tally"] = name
	applyEvents(t, s, 9000, count)
	counts, err := st.TallyCounts(t.Context(), syncTestGuild, name)
	must(t)(nil, err)
	if len(counts) != 1 {
		t.Errorf("%s has %d counts, want 1", name, len(counts))
	}
}

// A stop that leaves this bot different from the others says so.
func TestSyncLoopSaysWhatAStopLoses(t *testing.T) {
	t.Run("its own message can't be read back", func(t *testing.T) {
		inLoop(t, func(t *testing.T, r *syncRunner, st *store.Store, api *echoAPI) {
			var out strings.Builder
			ctx, cancel := context.WithCancel(t.Context())
			r.log = logsTo(&out)
			done := r.start(ctx)
			wait(time.Second)
			r.fetch = func(context.Context, string, int) ([]byte, error) { return nil, errors.New("outage") }
			countPet(t, st, 0)
			cancel()
			<-done
			if !strings.Contains(out.String(), "stopped before reading back") {
				t.Errorf("no word of it in the log:\n%s", out.String())
			}
		})
	})
	t.Run("it never started", func(t *testing.T) {
		inLoop(t, func(t *testing.T, r *syncRunner, st *store.Store, api *echoAPI) {
			var out strings.Builder
			failures := &atomic.Int32{}
			failures.Store(1000)
			r.info = fakeSyncInfo{guild: syncTestGuild, failures: failures}
			r.log = logsTo(&out)
			r.hearEarly(t.Context())
			countPet(t, st, 0)
			ctx, cancel := context.WithCancel(t.Context())
			done := r.start(ctx)
			wait(time.Second)
			cancel()
			<-done
			if !strings.Contains(out.String(), "stopped before syncing began") || !strings.Contains(out.String(), "changes=1") {
				t.Errorf("no word of it in the log:\n%s", out.String())
			}
		})
	})
}

// A message of its own that it can't fetch and doesn't know it sent may be a push the others have.
func TestSyncSaysWhenAPushMayBeMissing(t *testing.T) {
	var out strings.Builder
	s, _, _, _ := newTestSyncer(t)
	s.log = logsTo(&out)
	must(t)(nil, s.applyUnread(t.Context(), 9000, syncTestNow))
	if !strings.Contains(out.String(), "push again") {
		t.Errorf("no word of it in the log:\n%s", out.String())
	}
}

// While a server is down its roles and channels aren't known, which doesn't mean they are gone. Once
// it is back they are, in a new session too. Discord may also send a server that is still down, with
// nothing in it. The events go through disgo's own handlers.
func TestSyncInfoThroughAnOutage(t *testing.T) {
	for name, newSession := range map[string]bool{"same session": false, "new session": true} {
		t.Run(name, func(t *testing.T) {
			client, err := disgo.New("MTIz.x.y", disgobot.WithDefaultGateway(), disgobot.WithCacheConfigOpts(cache.WithCaches(cache.FlagsAll)))
			must(t)(nil, err)
			r, _, _ := newTestRunner(t, &fakeSyncAPI{}, nil)
			defer r.listen(t.Context(), client)()
			seq := 0
			send := func(kind gateway.EventType, e gateway.EventData) {
				seq++
				client.EventManager.HandleGatewayEvent(client.Gateway, kind, seq, e)
			}
			ready := gateway.EventReady{Guilds: []discord.UnavailableGuild{{ID: testGuild, Unavailable: true}}}
			create := gateway.EventGuildCreate{GatewayGuild: discord.GatewayGuild{
				CacheGuild: discord.CacheGuild{Guild: discord.Guild{ID: testGuild}},
				Roles:      []discord.Role{{ID: testGuild}, {ID: modRole}},
				Channels:   []discord.GuildChannel{textChannel(t, testChannel, "")},
			}}
			down := gateway.EventGuildCreate{GatewayGuild: discord.GatewayGuild{
				CacheGuild:  discord.CacheGuild{Guild: discord.Guild{ID: testGuild}},
				Unavailable: true,
			}}
			info := clientSyncInfo{caches: client.Caches}
			check := func(when string, up bool) {
				t.Helper()
				if !info.hasChannel(testGuild, testChannel) || !info.hasRole(testGuild, modRole) {
					t.Errorf("%s: a channel or role the server has is missing", when)
				}
				if info.hasChannel(testGuild, 5) == up || info.hasRole(testGuild, 5) == up {
					t.Errorf("%s: a channel or role it lacks counts as there: %t", when, up)
				}
				if _, problem, again := info.syncChannel(t.Context(), 5); problem == "" || again == up {
					t.Errorf("%s: a missing sync channel is looked for again: %t", when, again)
				}
			}
			send(gateway.EventTypeReady, ready)
			check("connecting", false)
			// disgo adds the server first, then what is in it.
			client.Caches.AddGuild(create.CacheGuild)
			if info.loaded(testGuild) {
				t.Error("loaded while it is being added")
			}
			send(gateway.EventTypeGuildCreate, down)
			check("connected, sent while down", false)
			send(gateway.EventTypeGuildCreate, down)
			check("sent while down again", false)
			send(gateway.EventTypeGuildCreate, create)
			check("connected", true)
			send(gateway.EventTypeGuildDelete, gateway.EventGuildDelete{UnavailableGuild: discord.UnavailableGuild{ID: testGuild}})
			send(gateway.EventTypeGuildCreate, down)
			check("joined while down", false)
			send(gateway.EventTypeGuildCreate, create)
			check("joined", true)
			send(gateway.EventTypeGuildDelete, gateway.EventGuildDelete{UnavailableGuild: discord.UnavailableGuild{ID: testGuild, Unavailable: true}})
			check("in the outage", false)
			if newSession {
				send(gateway.EventTypeReady, ready)
				check("in the outage, connected again", false)
			}
			client.Caches.AddGuild(create.CacheGuild)
			check("coming back", false)
			send(gateway.EventTypeGuildCreate, create)
			check("after the outage", true)

			client.Caches.RemoveRole(testGuild, testGuild)
			if _, problem, again := info.syncChannel(t.Context(), testChannel); problem == "" || !again {
				t.Errorf("roles that aren't known yet: problem %q, looked for again %t", problem, again)
			}
		})
	}
}
