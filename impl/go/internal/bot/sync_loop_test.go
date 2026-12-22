package bot

import (
	"context"
	"errors"
	"io"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	disgobot "github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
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

// While a server is down its roles and channels aren't known, which doesn't mean they are gone.
func TestSyncInfoWhileAServerIsDown(t *testing.T) {
	c := testCaches(t)
	c.AddChannel(textChannel(t, testChannel, ""))
	info := clientSyncInfo{caches: c}
	if !info.hasChannel(testGuild, testChannel) || !info.hasRole(testGuild, modRole) {
		t.Error("a channel or role the server has is missing")
	}
	if info.hasChannel(testGuild, 5) || info.hasRole(testGuild, 5) || info.hasChannel(testGuild+1, testChannel) {
		t.Error("the server has a channel or role it doesn't have")
	}
	c.SetGuildUnavailable(testGuild, true)
	if !info.hasChannel(testGuild, 5) || !info.hasRole(testGuild, 5) {
		t.Error("a channel or role counts as gone while the server is down")
	}
}
