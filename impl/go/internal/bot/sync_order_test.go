package bot

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/snowflake/v2"

	"github.com/nullposters/ciabot/impl/go/internal/store"
)

// Orders in which changes, sends and reads can come. TestSyncSimulation tries them at random; these
// are the ones with a name.

func addSyncWord(t *testing.T, st *store.Store, word string) {
	t.Helper()
	must(t)(st.UpdateSettings(t.Context(), syncTestGuild, func(s *store.Settings) error {
		s.Words = append(s.Words, store.Word{Text: word})
		return nil
	}))
}

// wordsOf are the texts of the server's own words.
func wordsOf(t *testing.T, st *store.Store) []string {
	t.Helper()
	settings, err := st.Settings(t.Context(), syncTestGuild)
	must(t)(nil, err)
	var out []string
	for _, w := range settings.Words {
		out = append(out, w.Text)
	}
	return out
}

// countPet counts the nth message for the "pets" tally.
func countPet(t *testing.T, st *store.Store, n int) {
	t.Helper()
	if _, _, err := st.Increment(t.Context(), syncTestGuild, "pets", 42, syncTestNow, syncMessageID+snowflake.ID(n)); err != nil {
		t.Fatal(err)
	}
}

func flushed(t *testing.T, s *syncer) {
	t.Helper()
	if !s.flush(t.Context(), syncTestNow) {
		t.Fatal("not sent")
	}
}

func pets() store.Tally {
	return store.Tally{Name: "pets", Words: []store.Word{{Text: "cat"}}, Reaction: "🐾"}
}

func TestSyncEchoKeepsLaterSettings(t *testing.T) {
	s, st, sent, _ := newTestSyncer(t)
	addSyncWord(t, st, "one")
	flushed(t, s)
	addSyncWord(t, st, "two")
	applySent(t, s, *sent)
	if got := wordsOf(t, st); !slices.Equal(got, []string{"one", "two"}) {
		t.Errorf("reading back an older change left the words %v", got)
	}
	addSyncWord(t, st, "three")
	flushed(t, s)
	applySent(t, s, *sent)
	for name, st := range map[string]*store.Store{"this bot": st, "its peer": receive(t, *sent)} {
		if got := wordsOf(t, st); !slices.Equal(got, []string{"one", "two", "three"}) {
			t.Errorf("%s has the words %v", name, got)
		}
	}
}

// A message counted or recorded after a change was sent, and before it is read back, counts once on
// every bot.
func TestSyncEchoKeepsLaterMessages(t *testing.T) {
	count := func(t *testing.T, st *store.Store) { countPet(t, st, 0) }
	for name, c := range map[string]struct {
		change, message func(*testing.T, *store.Store)
	}{
		"a tally reset": {func(t *testing.T, st *store.Store) {
			must(t)(nil, st.ResetTally(t.Context(), syncTestGuild, "pets"))
		}, count},
		"an import": {func(t *testing.T, st *store.Store) {
			must(t)(st.ImportData(t.Context(), syncTestGuild, store.DataImport{
				Counts: map[string][]store.TallyCount{"pets": {{UserID: 42, Count: 5, Last: syncTestNow}}},
			}))
		}, count},
		"a tally deleted and made again": {func(t *testing.T, st *store.Store) {
			countPet(t, st, 1)
			must(t)(nil, st.DeleteTally(t.Context(), syncTestGuild, "pets"))
			must(t)(nil, st.CreateTally(t.Context(), syncTestGuild, pets()))
		}, count},
		"older settings, then a new tally": {func(t *testing.T, st *store.Store) {
			addSyncWord(t, st, "one")
		}, func(t *testing.T, st *store.Store) {
			dogs := pets()
			dogs.Name = "dogs"
			must(t)(nil, st.CreateTally(t.Context(), syncTestGuild, dogs))
			_, _, err := st.Increment(t.Context(), syncTestGuild, "dogs", 42, syncTestNow, syncMessageID)
			must(t)(nil, err)
		}},
		"a dossier deleted and opened again": {func(t *testing.T, st *store.Store) {
			must(t)(st.Enlist(t.Context(), syncTestGuild, syncPerson, syncTestNow))
			must(t)(st.DeleteEnlistFile(t.Context(), syncTestGuild, syncPerson))
			must(t)(st.Enlist(t.Context(), syncTestGuild, syncPerson, syncTestNow))
		}, func(t *testing.T, st *store.Store) {
			must(t)(st.RecordEnlisted(t.Context(), syncTestGuild, syncRecord(syncPerson, syncMessageID), syncTestNow))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			s, st, sent, _ := newTestSyncer(t)
			s.dossiers = true
			c.change(t, st)
			flushed(t, s)
			c.message(t, st)
			before := dataText(t, st)
			applySent(t, s, *sent)
			if after := dataText(t, st); after != before {
				t.Errorf("reading back the change turned\n%s\ninto\n%s", before, after)
			}
			flushed(t, s)
			applySent(t, s, *sent)
			if after := dataText(t, st); after != before {
				t.Errorf("reading back everything turned\n%s\ninto\n%s", before, after)
			}
			sameData(t, st, receive(t, *sent))
		})
	}
}

// dataText is a bot's data for the server, as text.
func dataText(t *testing.T, st *store.Store) string {
	t.Helper()
	data, err := dumpData(t.Context(), st, syncTestGuild, syncTestNow, dataDossiers)
	must(t)(nil, err)
	return string(data)
}

// Another bot's older settings delete a tally. This bot's newer ones, still to be sent, keep it, and
// the message counted for it.
func TestSyncSettingsKeepACountedTally(t *testing.T) {
	s, st, sent, _ := newTestSyncer(t)
	countPet(t, st, 0)
	addSyncWord(t, st, "one")
	peer, peerStore, theirs, _ := newTestSyncer(t)
	must(t)(nil, peerStore.DeleteTally(t.Context(), syncTestGuild, "pets"))
	flushed(t, peer)
	events, _ := s.read((*theirs)[0].body)
	must(t)(nil, s.apply(t.Context(), syncTestPeer, 8000, events, syncTestNow))
	flushed(t, s)
	third, thirdStore, _, _ := newTestSyncer(t)
	must(t)(nil, third.apply(t.Context(), syncTestPeer, 8000, events, syncTestNow))
	applySent(t, third, *sent)
	applySent(t, s, *sent)
	if a, b := petsOf(t, st), petsOf(t, thirdStore); a != 1 || b != 1 {
		t.Errorf("this bot counts %d and another %d, want 1", a, b)
	}
}

// A tally deleted here and made again starts empty on every bot, though nothing went out in between.
func TestSyncTallyMadeAgainStartsEmpty(t *testing.T) {
	t.Run("deleted here", func(t *testing.T) {
		s, st, sent, fail := newTestSyncer(t)
		*fail = errors.New("no answer from Discord")
		countPet(t, st, 0)
		s.flush(t.Context(), syncTestNow)
		must(t)(nil, st.DeleteTally(t.Context(), syncTestGuild, "pets"))
		s.flush(t.Context(), syncTestNow)
		must(t)(nil, st.CreateTally(t.Context(), syncTestGuild, pets()))
		*fail = nil
		flushed(t, s)
		applySent(t, s, *sent)
		if a, b := petsOf(t, st), petsOf(t, receive(t, *sent)); a != 0 || b != 0 {
			t.Errorf("this bot counts %d and its peer %d, want 0", a, b)
		}
	})
	t.Run("deleted by settings on their way", func(t *testing.T) {
		s, st, sent, _ := newTestSyncer(t)
		must(t)(nil, st.DeleteTally(t.Context(), syncTestGuild, "pets"))
		flushed(t, s)
		applySent(t, s, *sent)
		first := len(*sent)
		addSyncWord(t, st, "one")

		// A peer makes the tally and counts for it, which these settings undo.
		peer, peerStore, theirs, _ := newTestSyncer(t)
		addSyncWord(t, peerStore, "two")
		countPet(t, peerStore, 0)
		flushed(t, peer)
		third, thirdStore, _, _ := newTestSyncer(t)
		applySent(t, third, (*sent)[:first])
		for i, m := range *theirs {
			events, _ := s.read(m.body)
			for _, s := range []*syncer{s, third} {
				must(t)(nil, s.apply(t.Context(), syncTestPeer, snowflake.ID(9500+i), events, syncTestNow))
			}
		}
		must(t)(nil, st.CreateTally(t.Context(), syncTestGuild, pets()))
		flushed(t, s)
		for i, m := range (*sent)[first:] {
			events, _ := s.read(m.body)
			for _, s := range []*syncer{s, third} {
				must(t)(nil, s.apply(t.Context(), syncTestSelf, snowflake.ID(9600+i), events, syncTestNow))
			}
		}
		if a, b := petsOf(t, st), petsOf(t, thirdStore); a != 0 || b != 0 {
			t.Errorf("this bot counts %d and another %d, want 0", a, b)
		}
	})
}

// A message counted while its change goes out, or after a send or a build failed, isn't in what
// goes out twice.
func TestSyncCountsWhileSending(t *testing.T) {
	for name, fails := range map[string]bool{"sent": false, "failed": true} {
		t.Run(name, func(t *testing.T) {
			s, st, sent, _ := newTestSyncer(t)
			must(t)(nil, st.ResetTally(t.Context(), syncTestGuild, "pets"))
			post, n := s.send, 0
			s.send = func(ctx context.Context, text string, body []byte) (snowflake.ID, error) {
				countPet(t, st, n)
				n++
				if fails && n == 1 {
					return 0, errors.New("no answer from Discord")
				}
				return post(ctx, text, body)
			}
			for i := 0; s.pending() && i < 3; i++ {
				s.flush(t.Context(), syncTestNow)
			}
			s.send = post
			flushed(t, s)
			applySent(t, s, *sent)
			if a, b := petsOf(t, st), petsOf(t, receive(t, *sent)); a != n || b != n {
				t.Errorf("this bot counts %d and its peer %d, want %d", a, b, n)
			}
		})
	}
	t.Run("built again", func(t *testing.T) {
		s, st, sent, _ := newTestSyncer(t)
		must(t)(nil, st.ResetTally(t.Context(), syncTestGuild, "pets"))
		countPet(t, st, 0)
		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		if s.flush(canceled, syncTestNow) || !s.pending() {
			t.Fatal("a build without a database went out")
		}
		countPet(t, st, 1)
		flushed(t, s)
		if got := petsOf(t, receive(t, *sent)); got != 2 {
			t.Errorf("its peer counts %d, want 2", got)
		}
	})
	t.Run("at the same time", func(t *testing.T) {
		for range 20 {
			s, st, sent, _ := newTestSyncer(t)
			must(t)(nil, st.ResetTally(t.Context(), syncTestGuild, "pets"))
			done := make(chan struct{})
			go func() {
				defer close(done)
				for i := range 3 {
					if _, _, err := st.Increment(t.Context(), syncTestGuild, "pets", 42, syncTestNow, syncMessageID+snowflake.ID(i)); err != nil {
						t.Error(err)
					}
				}
			}()
			s.flush(t.Context(), syncTestNow)
			<-done
			flushed(t, s)
			if got := petsOf(t, receive(t, *sent)); got != 3 {
				t.Fatalf("its peer counts %d, want 3", got)
			}
		}
	})
}

// A message can arrive though sending it looked failed. It goes out again, and still counts once.
func TestSyncSendThatArrivedAnyway(t *testing.T) {
	s, st, sent, _ := newTestSyncer(t)
	post := s.send
	s.send = func(ctx context.Context, text string, body []byte) (snowflake.ID, error) {
		must(t)(post(ctx, text, body))
		return 0, errors.New("no answer from Discord")
	}
	countPet(t, st, 0)
	s.flush(t.Context(), syncTestNow)
	s.send = post
	flushed(t, s)
	must(t)(nil, st.ResetTally(t.Context(), syncTestGuild, "pets"))
	countPet(t, st, 1)
	applySent(t, s, *sent)
	if got := petsOf(t, st); got != 1 {
		t.Errorf("after reading both, this bot counts %d, want 1", got)
	}
	flushed(t, s)
	applySent(t, s, *sent)
	if a, b := petsOf(t, st), petsOf(t, receive(t, *sent)); a != 1 || b != 1 {
		t.Errorf("this bot counts %d and its peer %d, want 1", a, b)
	}
}

// This bot's own message that can't be fetched any more still applies: the bot knows what it sent.
func TestSyncAppliesItsOwnMessageUnread(t *testing.T) {
	api := &fakeSyncAPI{}
	r, s, st := newTestRunner(t, api, nil)
	r.read(t.Context(), s)
	must(t)(nil, st.ResetTally(t.Context(), syncTestGuild, "pets"))
	countPet(t, st, 0)
	flushed(t, s)
	api.messages = []discord.Message{syncChannelMessage(9000, syncTestSelf, syncFileName)}
	now := syncTestNow
	r.now = func() time.Time { return now }
	for len(s.sent) > 0 && now.Before(syncTestNow.Add(2*syncGiveUpAfter)) {
		r.read(t.Context(), s)
		now = now.Add(syncRetryMost)
	}
	if len(s.sent) > 0 || len(s.unread) > 0 {
		t.Errorf("%d messages still to be read back, %d messages unread", len(s.sent), len(s.unread))
	}
	if got := petsOf(t, st); got != 1 {
		t.Errorf("this bot counts %d, want 1", got)
	}
}

// This bot's own message that is gone from the channel still applies: the others may have read it.
func TestSyncOwnMissingMessageApplies(t *testing.T) {
	s, st, _, _ := newTestSyncer(t)
	must(t)(nil, s.start(t.Context()))
	must(t)(nil, st.CreateTally(t.Context(), syncTestGuild, simTally("mine")))
	flushed(t, s) // message 9000, which the channel no longer has
	count := countEvent(syncMessageID)
	count["tally"] = "mine"
	applyEvents(t, s, 9001, count)
	counts, err := st.TallyCounts(t.Context(), syncTestGuild, "mine")
	must(t)(nil, err)
	if len(counts) != 1 {
		t.Error("another bot's count for a tally made in the missing message was skipped")
	}
}

// A count whose event found no tally still has another event to come, when its send looked failed but
// arrived: until then this bot keeps it.
func TestSyncKeepsAMessageSentTwice(t *testing.T) {
	s, st, _, _ := newTestSyncer(t)
	countPet(t, st, 0)
	count := countEvent(syncMessageID)
	s.sent = []sentSyncMessage{{id: 9100, events: readEvents(t, s, map[string]any{"type": "settings", "file": settingsText(t, st)}, count)}}
	s.batch = syncBatch{}
	applyEvents(t, s, 8000, map[string]any{"type": "settings", "file": "format = 1\n"})
	// The copy that looked unsent, before the message that makes the tally again.
	must(t)(nil, s.apply(t.Context(), syncTestSelf, 9000, readEvents(t, s, count), syncTestNow))
	if got := petsOf(t, st); got != 1 {
		t.Errorf("after the first of its two events, this bot counts %d, want 1", got)
	}
	must(t)(nil, s.apply(t.Context(), syncTestSelf, 9100, s.sent[0].events, syncTestNow))
	if got := petsOf(t, st); got != 1 || len(s.unread) != 0 {
		t.Errorf("after both, this bot counts %d with %d unread, want 1 and none", got, len(s.unread))
	}
}

// A count that never counts for the channel is forgotten, though its event is skipped.
func TestSyncForgetsACountWithoutATally(t *testing.T) {
	s, st, _, _ := newTestSyncer(t)
	must(t)(nil, s.start(t.Context()))
	delete(s.known.tallies, "pets")
	countPet(t, st, 0)
	s.batch = syncBatch{}
	must(t)(nil, s.apply(t.Context(), syncTestSelf, 9000, readEvents(t, s, countEvent(syncMessageID)), syncTestNow))
	if simSeen(t, st, store.SeenMessage{Kind: store.SeenCount, Scope: "pets", Message: syncMessageID}) {
		t.Error("still remembered")
	}
}

func settingsText(t *testing.T, st *store.Store) string {
	t.Helper()
	settings, err := st.Settings(t.Context(), syncTestGuild)
	must(t)(nil, err)
	tallies, err := st.Tallies(t.Context(), syncTestGuild)
	must(t)(nil, err)
	file, err := dumpSettings(settings, tallies, "")
	must(t)(nil, err)
	return string(file)
}

// readEvents are events as the bot reads them from a sync.json.
func readEvents(t *testing.T, s *syncer, events ...map[string]any) []any {
	t.Helper()
	out, ok := s.read(syncFile(t, events...))
	if !ok {
		t.Fatal("unreadable")
	}
	return out
}

// applyEvents applies a peer's message.
func applyEvents(t *testing.T, s *syncer, id snowflake.ID, events ...map[string]any) {
	t.Helper()
	must(t)(nil, s.apply(t.Context(), syncTestPeer, id, readEvents(t, s, events...), syncTestNow))
}

// However often a send fails, the queue holds each change once, and as many messages go out after.
func TestSyncFailedSendsDontGrowTheQueue(t *testing.T) {
	s, st, sent, fail := newTestSyncer(t)
	s.dossiers = true
	var files []store.EnlistFile
	for i := range 20 {
		files = append(files, store.EnlistFile{User: snowflake.ID(1000 + i), Enlisted: syncTestNow,
			Days: map[int64]store.EnlistTotals{store.EnlistDay(syncTestNow): {Messages: 3}}})
	}
	must(t)(st.ImportData(t.Context(), syncTestGuild, store.DataImport{Files: files}))
	must(t)(st.DeleteEnlistFile(t.Context(), syncTestGuild, 1000))
	*fail = errors.New("no answer from Discord")
	for range 50 {
		s.flush(t.Context(), syncTestNow)
	}
	if n := len(s.queued()); n > 2 {
		t.Errorf("after 50 failed sends, %d batches wait, want at most 2", n)
	}
	*fail = nil
	flushed(t, s)
	if len(*sent) > 2 {
		t.Errorf("one import went out as %d messages", len(*sent))
	}
	applySent(t, s, *sent)
	sameData(t, st, receive(t, *sent))
}

// changeOnUse is a context that tries to make a change each time the database looks at it, so between
// any two reads while messages are built.
type changeOnUse struct {
	context.Context
	left   atomic.Int32 // database/sql looks from goroutines of its own too
	change func(n int)
	wg     sync.WaitGroup
}

func (c *changeOnUse) Done() <-chan struct{} {
	if n := int(c.left.Add(-1)); n >= 0 {
		done := make(chan struct{})
		c.wg.Go(func() {
			defer close(done)
			c.change(n)
		})
		select {
		case <-done:
		case <-time.After(50 * time.Millisecond): // it has to wait until the messages are built
		}
	}
	return c.Context.Done()
}

// A count can't land while a message is built: it could be missing from the value and from the queue,
// or be in both.
func TestSyncBuildsWhileNothingChanges(t *testing.T) {
	const counts = 12
	s, st, sent, _ := newTestSyncer(t)
	must(t)(nil, st.ResetTally(t.Context(), syncTestGuild, "pets"))
	must(t)(nil, st.SetRaads(t.Context(), syncTestGuild, 7, 1))
	ctx := &changeOnUse{Context: t.Context(), change: func(n int) {
		if _, _, err := st.Increment(t.Context(), syncTestGuild, "pets", 42, syncTestNow, syncMessageID+snowflake.ID(n)); err != nil {
			t.Error(err)
		}
	}}
	ctx.left.Store(counts)
	if !s.flush(ctx, syncTestNow) {
		t.Fatal("not sent")
	}
	ctx.left.Store(0)
	ctx.wg.Wait()
	flushed(t, s)
	if want, got := petsOf(t, st), petsOf(t, receive(t, *sent)); got != want {
		t.Errorf("its peer counts %d, want %d", got, want)
	}
}

// A value that can't be saved is the event's own fault: it is skipped at once, and leaves nothing.
func TestSyncSkipsAValueThatCannotBeSaved(t *testing.T) {
	s, st, _, _ := newTestSyncer(t)
	const never = 1e14 // milliseconds, as seconds: past the year 9999
	applyEvents(t, s, 8000, map[string]any{"type": "pause", "pause": never}, countEvent(syncMessageID))
	if got := petsOf(t, st); got != 1 {
		t.Errorf("counts %d, want 1: the rest of the message applies", got)
	}
	applyEvents(t, s, 8001, map[string]any{"type": "state", "settings": "format = 1\n",
		"data": map[string]any{"ciabot_data": 1, "pause": never, "tallies": []any{}, "raads": []any{}}}, countEvent(syncMessageID+1))
	if got := petsOf(t, st); got != 2 {
		t.Errorf("counts %d, want 2: the skipped state deleted no tally", got)
	}
	settings, err := st.Settings(t.Context(), syncTestGuild)
	must(t)(nil, err)
	if settings.Paused(syncTestNow) {
		t.Error("paused")
	}
}

// Pruning keeps what this bot hasn't read back, however old: forgotten, it would count again.
func TestSyncPruningKeepsWhatIsUnread(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(time.Until(syncTestNow)) // a bubble begins before Discord IDs do
		st, err := store.Open(t.Context(), t.TempDir()+"/test.db")
		must(t)(nil, err)
		defer st.Close()
		must(t)(nil, st.CreateTally(t.Context(), syncTestGuild, pets()))
		s := &syncer{st: st, guild: syncTestGuild, self: syncTestSelf, log: slog.New(slog.DiscardHandler)}
		must(t)(nil, s.start(t.Context()))
		st.SetListener(s.changed)
		message := snowflake.New(time.Now())
		must(t)(nil, func() error {
			_, _, err := st.Increment(t.Context(), syncTestGuild, "pets", 42, time.Now(), message)
			return err
		}())
		r := &syncRunner{st: st, now: time.Now, log: s.log}
		r.sync.Store(s)
		ctx, cancel := context.WithCancel(t.Context())
		go r.forgetOld(ctx)
		time.Sleep(syncRemember + 5*24*time.Hour)
		synctest.Wait()
		cancel()
		must(t)(nil, s.apply(t.Context(), syncTestPeer, snowflake.New(time.Now()), readEvents(t, s, map[string]any{"type": "pause", "pause": nil}), time.Now()))
		if got := petsOf(t, st); got != 1 {
			t.Errorf("one message counts %d times", got)
		}
	})
}

// logsTo sends a log to text a test can look at.
func logsTo(out *strings.Builder) *slog.Logger { return slog.New(slog.NewTextHandler(out, nil)) }

// This bot's own message that is gone from the channel doesn't stay on top of newer ones.
func TestSyncOwnMessageThatNeverComes(t *testing.T) {
	s, st, _, _ := newTestSyncer(t)
	addSyncWord(t, st, "mine")
	flushed(t, s) // message 9000
	peer, peerStore, theirs, _ := newTestSyncer(t)
	addSyncWord(t, peerStore, "theirs")
	flushed(t, peer)
	events, _ := s.read((*theirs)[0].body)
	must(t)(nil, s.apply(t.Context(), syncTestPeer, 9001, events, syncTestNow))
	if got := wordsOf(t, st); !slices.Equal(got, []string{"theirs"}) || len(s.sent) != 0 {
		t.Errorf("words %v with %d messages to be read back, want the newer ones and none", got, len(s.sent))
	}
}

// What is counted before sync runs is sent once it does, and a check that fails for a moment is made
// again.
func TestSyncSendsWhatCameBeforeIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st, err := store.Open(t.Context(), t.TempDir()+"/test.db")
		must(t)(nil, err)
		defer st.Close()
		must(t)(nil, st.CreateTally(t.Context(), syncTestGuild, pets()))
		api := &fakeSyncAPI{}
		r, _, _ := newTestRunner(t, api, nil)
		r.st = st
		var failures atomic.Int32
		failures.Store(3)
		r.info = fakeSyncInfo{guild: syncTestGuild, failures: &failures}
		st.SetListener(r.early.changed) // as listen does
		countPet(t, st, 0)

		ctx, cancel := context.WithCancel(t.Context())
		done := r.start(ctx)
		time.Sleep(time.Second)
		countPet(t, st, 1)
		time.Sleep(5 * time.Minute)
		if r.synced.in(syncTestGuild) == nil {
			t.Error("sync doesn't run after its check failed for a moment")
		}
		if len(api.posted) != 1 || api.posted[0].Content != "CIABot sync: 2 changes" {
			t.Errorf("posted %+v, want one message with both counts", api.posted)
		}
		cancel()
		<-done
	})
}

func TestSyncForgetsOldMessagesWithoutSync(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st, err := store.Open(t.Context(), t.TempDir()+"/test.db")
		must(t)(nil, err)
		defer st.Close()
		must(t)(nil, st.CreateTally(t.Context(), syncTestGuild, pets()))
		r, _, _ := newTestRunner(t, &fakeSyncAPI{}, nil)
		r.st, r.info = st, fakeSyncInfo{guild: syncTestGuild, problem: "@everyone can see it"}
		old := snowflake.New(syncTestNow.Add(-syncRemember - 48*time.Hour))
		for _, message := range []snowflake.ID{old, syncMessageID} {
			_, _, err := st.Increment(t.Context(), syncTestGuild, "pets", message, syncTestNow, message)
			must(t)(nil, err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		<-r.start(ctx)
		synctest.Wait()
		cancel()
		synctest.Wait()
		seen := func(m snowflake.ID) bool {
			return simSeen(t, st, store.SeenMessage{Kind: store.SeenCount, Scope: "pets", Message: m})
		}
		if seen(old) || !seen(syncMessageID) {
			t.Errorf("remembers the old message: %t, and the new one: %t", seen(old), seen(syncMessageID))
		}
	})
}

// Settings from another bot can name channels this server doesn't have (any more).
func TestSyncLeavesOutMissingChannels(t *testing.T) {
	from, fromStore, sent, _ := newTestSyncer(t)
	must(t)(fromStore.UpdateSettings(t.Context(), syncTestGuild, func(s *store.Settings) error {
		s.ChannelMode = store.ChannelsAllow
		s.Channels, s.DossierChannels = []snowflake.ID{500, 501}, []snowflake.ID{501, 502}
		return nil
	}))
	flushed(t, from)
	to, st, _, _ := newTestSyncer(t)
	to.hasChannel = func(id snowflake.ID) bool { return id != 501 }
	applySent(t, to, *sent)
	settings, err := st.Settings(t.Context(), syncTestGuild)
	must(t)(nil, err)
	if !slices.Equal(settings.Channels, []snowflake.ID{500}) || !slices.Equal(settings.DossierChannels, []snowflake.ID{502}) {
		t.Errorf("channels %v and dossier channels %v, want only the ones the server has", settings.Channels, settings.DossierChannels)
	}
}
