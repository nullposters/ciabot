package bot

import (
	"context"
	"errors"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/disgoorg/snowflake/v2"

	"github.com/nullposters/ciabot/impl/go/internal/store"
)

// Sync of dossiers and RAADS-R scores, and pushing (spec sections 13.3 to 13.5).

const syncPerson snowflake.ID = 42

var syncMessageID = snowflake.New(syncTestNow.Add(-time.Hour))

func syncRecord(user, message snowflake.ID) store.EnlistRecord {
	return store.EnlistRecord{User: user, Message: message, Day: store.EnlistDay(syncTestNow), Totals: store.EnlistTotals{
		Messages: 1, Scored: 1, Interests: map[string]int{"Cats": 1}, Channels: map[snowflake.ID]int{500: 1},
	}}
}

// receive applies everything sent so far to another bot, and returns its store.
func receive(t *testing.T, sent []sentSync) *store.Store {
	t.Helper()
	peer, st, _, _ := newTestSyncer(t)
	peer.dossiers, peer.self, peer.peers = true, syncTestPeer, []snowflake.ID{syncTestSelf}
	applySent(t, peer, sent)
	return st
}

// applySent applies what the bot syncTestSelf sent.
func applySent(t *testing.T, s *syncer, sent []sentSync) {
	t.Helper()
	for i, m := range sent {
		events, ok := s.read(m.body)
		if !ok {
			t.Fatalf("message %d can't be read", i)
		}
		if err := s.apply(t.Context(), syncTestSelf, snowflake.ID(9000+i), events, syncTestNow); err != nil {
			t.Fatal(err)
		}
	}
}

// sameData checks that two bots keep the same data for the server.
func sameData(t *testing.T, a, b *store.Store) {
	t.Helper()
	var dumps [2]string
	for i, st := range []*store.Store{a, b} {
		data, err := dumpData(t.Context(), st, syncTestGuild, syncTestNow, dataDossiers)
		if err != nil {
			t.Fatal(err)
		}
		dumps[i] = string(data)
	}
	if dumps[0] != dumps[1] {
		t.Errorf("this bot keeps\n%s\nand the other bot\n%s", dumps[0], dumps[1])
	}
}

func must(t *testing.T) func(any, error) {
	return func(_ any, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
}

// A file opened just before a message is recorded in it, and one deleted and opened again, reach
// the other bots as they are here.
func TestSyncSendsPeople(t *testing.T) {
	ctx := context.Background()
	for name, do := range map[string]func(*testing.T, *syncer, *store.Store){
		"enlisted, then recorded": func(t *testing.T, _ *syncer, st *store.Store) {
			must(t)(st.Enlist(ctx, syncTestGuild, syncPerson, syncTestNow))
			must(t)(st.RecordEnlisted(ctx, syncTestGuild, syncRecord(syncPerson, syncMessageID), syncTestNow))
			must(t)(st.RecordEnlisted(ctx, syncTestGuild, syncRecord(syncPerson, syncMessageID+1), syncTestNow))
		},
		"imported, then recorded": func(t *testing.T, _ *syncer, st *store.Store) {
			must(t)(st.ImportData(ctx, syncTestGuild, store.DataImport{
				Files: []store.EnlistFile{{User: syncPerson, Enlisted: syncTestNow, Days: map[int64]store.EnlistTotals{
					store.EnlistDay(syncTestNow): {Messages: 5},
				}}},
				Raads: []store.RaadsScore{{UserID: 7, Score: 0}},
			}))
			must(t)(st.RecordEnlisted(ctx, syncTestGuild, syncRecord(syncPerson, syncMessageID), syncTestNow))
		},
		"a new tally, then a count": func(t *testing.T, _ *syncer, st *store.Store) {
			must(t)(nil, st.CreateTally(ctx, syncTestGuild, store.Tally{Name: "new", Words: []store.Word{{Text: "new"}}, Reaction: "👀"}))
			// Counts here, tells nobody.
			must(t)(nil, st.ApplySync(ctx, syncTestGuild, func(tx *store.SyncTx) error {
				_, err := tx.AddCount("new", 42, syncTestNow, 1)
				return err
			}))
			must(t)(nil, st.ResetTally(ctx, syncTestGuild, "new"))
			_, _, err := st.Increment(ctx, syncTestGuild, "new", 42, syncTestNow, syncMessageID)
			must(t)(nil, err)
		},
		"scores": func(t *testing.T, _ *syncer, st *store.Store) {
			must(t)(nil, st.SetRaads(ctx, syncTestGuild, 7, 1))
			must(t)(nil, st.SetRaads(ctx, syncTestGuild, 7, 2))
			must(t)(nil, st.SetRaads(ctx, syncTestGuild, 8, 3))
			must(t)(nil, st.DeleteRaads(ctx, syncTestGuild, 8))
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, st, sent, _ := newTestSyncer(t)
			s.dossiers = true
			do(t, s, st)
			if !s.flush(ctx, syncTestNow) {
				t.Fatal("not sent")
			}
			sameData(t, st, receive(t, *sent))
		})
	}
}

// Someone who deletes their file and enlists again within one batch must not keep the deleted
// days on the other bots.
func TestSyncForgetThenEnlist(t *testing.T) {
	ctx := context.Background()
	s, st, sent, _ := newTestSyncer(t)
	s.dossiers = true
	must(t)(st.Enlist(ctx, syncTestGuild, syncPerson, syncTestNow))
	must(t)(st.RecordEnlisted(ctx, syncTestGuild, syncRecord(syncPerson, syncMessageID), syncTestNow))
	s.flush(ctx, syncTestNow)
	must(t)(st.DeleteEnlistFile(ctx, syncTestGuild, syncPerson))
	must(t)(st.Enlist(ctx, syncTestGuild, syncPerson, syncTestNow.Add(time.Minute)))
	s.flush(ctx, syncTestNow)
	sameData(t, st, receive(t, *sent))

	must(t)(st.DeleteEnlistFile(ctx, syncTestGuild, syncPerson))
	s.flush(ctx, syncTestNow)
	events := (*sent)[len(*sent)-1].file.Events
	if want := []map[string]any{{"type": "dossier", "user": "42", "enlisted": nil}}; !reflect.DeepEqual(events, want) {
		t.Errorf("events = %v, want %v", events, want)
	}
	if n, err := receive(t, *sent).EnlistedCount(ctx, syncTestGuild); err != nil || n != 0 {
		t.Errorf("the other bot still has %d files, %v", n, err)
	}
}

// A big batch is split by size as well as by number of events.
func TestSyncSplitsBigMessages(t *testing.T) {
	s, _, _, _ := newTestSyncer(t)
	big := strings.Repeat("x", maxSyncFile/3)
	var events []syncEvent
	for range 5 {
		events = append(events, syncEvent{event: map[string]any{"type": "big", "x": big}})
	}
	events = append(events, syncEvent{event: map[string]any{"type": "too big", "x": strings.Repeat("x", maxSyncFile)}})
	ms, err := s.messages(events)
	if err != nil {
		t.Fatal(err)
	}
	got := 0
	for _, m := range ms {
		read, ok := s.read(m.body)
		if !ok {
			t.Fatal("a message the other bots would ignore")
		}
		got += len(read)
	}
	if got != 5 {
		t.Errorf("%d events in %d messages, want 5", got, len(ms))
	}
}

func TestSyncPush(t *testing.T) {
	ctx := context.Background()
	s, st, sent, fail := newTestSyncer(t)
	s.dossiers = true
	must(t)(st.Enlist(ctx, syncTestGuild, syncPerson, syncTestNow))
	must(t)(st.RecordEnlisted(ctx, syncTestGuild, syncRecord(syncPerson, syncMessageID), syncTestNow))
	must(t)(nil, st.SetRaads(ctx, syncTestGuild, 7, 120))
	_, _, err := st.Increment(ctx, syncTestGuild, "pets", 42, syncTestNow, syncMessageID)
	must(t)(nil, err)

	*fail = errors.New("discord is down")
	if err := s.push(ctx, syncTestNow); !errors.As(err, new(userError)) {
		t.Errorf("a failed push: %v, want a reason for the user", err)
	}
	*fail = nil
	if err := s.push(ctx, syncTestNow); err != nil {
		t.Fatal(err)
	}
	last := (*sent)[len(*sent)-1]
	if last.text != "CIABot sync: everything" || len(last.file.Events) != 1 || last.file.Events[0]["type"] != "state" {
		t.Fatalf("the last message is %q with %v", last.text, last.file.Events)
	}
	if s.pending() || (*sent)[0].file.Events[0]["type"] == "state" {
		t.Error("the push didn't send what was waiting first")
	}

	// A bot with other people and counts ends up with exactly the sender's, and so does the sender.
	peer, peerStore, _, _ := newTestSyncer(t)
	peer.dossiers, peer.self = true, syncTestPeer
	peerStore.SetListener(nil) // from before sync: nothing newer than the push waits to be sent
	must(t)(peerStore.Enlist(ctx, syncTestGuild, 99, syncTestNow))
	must(t)(nil, peerStore.SetRaads(ctx, syncTestGuild, 99, 1))
	_, _, err = peerStore.Increment(ctx, syncTestGuild, "pets", 99, syncTestNow, 5)
	must(t)(nil, err)
	peerStore.SetListener(peer.changed)
	applySent(t, peer, *sent)
	sameData(t, st, peerStore)
	if n, _ := peerStore.EnlistedCount(ctx, syncTestGuild); n != 1 {
		t.Errorf("the other bot has %d files, want 1", n)
	}
	before, err := dumpData(ctx, st, syncTestGuild, syncTestNow, dataDossiers)
	must(t)(nil, err)
	applySent(t, s, *sent)
	after, err := dumpData(ctx, st, syncTestGuild, syncTestNow, dataDossiers)
	must(t)(nil, err)
	if string(before) != string(after) {
		t.Errorf("the push changed the sender from\n%s\nto\n%s", before, after)
	}
}

func TestSyncPushReplies(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	s, _, sent, _ := newTestSyncer(t)
	g := &syncedGuild{}
	if g.in(syncTestGuild) != nil || (*syncedGuild)(nil).in(syncTestGuild) != nil {
		t.Error("sync runs before it started")
	}
	g.set(s)
	if g.in(syncTestGuild) != s || g.in(syncTestGuild+1) != nil {
		t.Error("sync runs in the wrong server")
	}
	if got := syncPushReply(t.Context(), nil, log).Content; got != syncOffReply {
		t.Errorf("without sync: %q", got)
	}
	// Without the spec's dossiers, a push would delete them on the other bots.
	if got := syncPushReply(t.Context(), s, log).Content; got != syncPushRefusedReply || len(*sent) != 0 {
		t.Errorf("without dossiers: %q, sent %d", got, len(*sent))
	}
	s.dossiers = true
	if got := syncPushReply(t.Context(), s, log).Content; got != syncPushedReply || len(*sent) != 1 {
		t.Errorf("a push: %q, sent %d", got, len(*sent))
	}
}
