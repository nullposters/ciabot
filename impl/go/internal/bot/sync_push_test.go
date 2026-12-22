package bot

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"github.com/disgoorg/snowflake/v2"

	"github.com/nullposters/ciabot/impl/go/internal/store"
)

// Changes made while a push is under way (spec section 13.5).

// changeEverything makes the i-th change of every kind a push could lose.
func changeEverything(t *testing.T, st *store.Store, i int) {
	t.Helper()
	ctx := context.Background()
	message := syncMessageID + snowflake.ID(i)
	if _, _, err := st.Increment(ctx, syncTestGuild, "pets", 42, syncTestNow, message); err != nil {
		t.Error(err)
	}
	if _, err := st.RecordEnlisted(ctx, syncTestGuild, syncRecord(syncPerson, message), syncTestNow); err != nil {
		t.Error(err)
	}
	if err := st.SetRaads(ctx, syncTestGuild, 7, i%store.MaxRaadsScore); err != nil {
		t.Error(err)
	}
	// Someone who deletes their file, and someone who opens one.
	if i%2 == 0 {
		if _, err := st.Enlist(ctx, syncTestGuild, 8, syncTestNow); err != nil {
			t.Error(err)
		}
	} else if _, err := st.DeleteEnlistFile(ctx, syncTestGuild, 8); err != nil {
		t.Error(err)
	}
}

func petsOf(t *testing.T, st *store.Store) int {
	t.Helper()
	counts, err := st.TallyCounts(t.Context(), syncTestGuild, "pets")
	if err != nil {
		t.Fatal(err)
	}
	if len(counts) == 0 {
		return 0
	}
	return counts[0].Count
}

// Changes made at any moment of a push are either in what it sends or sent after it: nothing is
// lost or counted twice, on the other bots or on this one once it reads its own messages.
func TestSyncPushWhileThingsChange(t *testing.T) {
	const changes, pushes = 200, 20
	ctx := t.Context()
	s, st, sent, _ := newTestSyncer(t)
	s.dossiers = true
	must(t)(st.Enlist(ctx, syncTestGuild, syncPerson, syncTestNow))

	var wg sync.WaitGroup
	wg.Go(func() {
		for i := range changes {
			changeEverything(t, st, i)
		}
	})
	for range pushes {
		if err := s.push(ctx, syncTestNow); err != nil {
			t.Error(err)
		}
	}
	wg.Wait()
	if !s.flush(ctx, syncTestNow) {
		t.Fatal("not everything was sent")
	}

	peer := receive(t, *sent)
	if got := petsOf(t, peer); got != changes {
		t.Errorf("the other bot counted %d, want %d", got, changes)
	}
	sameData(t, st, peer)
	applySent(t, s, *sent)
	if got := petsOf(t, st); got != changes {
		t.Errorf("this bot has %d after reading its own messages, want %d", got, changes)
	}
	sameData(t, st, peer)
}

// Reading a state event back keeps what this bot changed since, whether that was sent already or
// is still waiting.
func TestSyncStateKeepsLaterChanges(t *testing.T) {
	for name, flushFirst := range map[string]bool{"sent already": true, "still waiting": false} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			s, st, sent, _ := newTestSyncer(t)
			s.dossiers = true
			must(t)(st.Enlist(ctx, syncTestGuild, syncPerson, syncTestNow))
			changeEverything(t, st, 0)
			if err := s.push(ctx, syncTestNow); err != nil {
				t.Fatal(err)
			}
			pushed := len(*sent)
			changeEverything(t, st, 1)
			if flushFirst && !s.flush(ctx, syncTestNow) {
				t.Fatal("not sent")
			}
			applySent(t, s, (*sent)[:pushed])
			if !s.flush(ctx, syncTestNow) {
				t.Fatal("not sent")
			}
			applySent(t, s, *sent) // the first ones again: they were applied, so they do nothing

			if got := petsOf(t, st); got != 2 {
				t.Errorf("counted %d, want 2", got)
			}
			if score, err := st.Raads(ctx, syncTestGuild, 7); err != nil || score != 1 {
				t.Errorf("score %d, %v; want 1", score, err)
			}
			sameData(t, st, receive(t, *sent))
		})
	}
}

// A push that can't be sent isn't sent later by itself, and loses no change.
func TestSyncPushThatFails(t *testing.T) {
	ctx := t.Context()
	s, st, sent, fail := newTestSyncer(t)
	s.dossiers = true
	changeEverything(t, st, 0)
	*fail = context.DeadlineExceeded
	if err := s.push(ctx, syncTestNow); err == nil {
		t.Fatal("the push went out")
	}
	*fail = nil
	if !s.flush(ctx, syncTestNow) {
		t.Fatal("not sent")
	}
	kinds := map[string]int{}
	for _, m := range *sent {
		var file struct{ Events []struct{ Type string } }
		if err := json.Unmarshal(m.body, &file); err != nil {
			t.Fatal(err)
		}
		for _, e := range file.Events {
			kinds[e.Type]++
		}
	}
	if kinds["state"] != 0 || kinds["count"] != 1 || kinds["raads"] != 1 {
		t.Errorf("sent %v, want the changes and no state", kinds)
	}
}
