package bot

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/disgoorg/snowflake/v2"

	"github.com/nullposters/ciabot/impl/go/internal/store"
)

func startSimSyncer(t *testing.T, s *syncer) {
	t.Helper()
	if err := s.start(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func simSend(send func(body []byte) (snowflake.ID, error)) func(context.Context, string, []byte) (snowflake.ID, error) {
	return func(_ context.Context, _ string, body []byte) (snowflake.ID, error) { return send(body) }
}

func applySim(ctx context.Context, s *syncer, author, id snowflake.ID, events []any, now time.Time) error {
	return s.apply(ctx, author, id, events, now)
}

func simSeen(t *testing.T, st *store.Store, m store.SeenMessage) (seen bool) {
	t.Helper()
	err := st.ApplySync(t.Context(), syncTestGuild, func(tx *store.SyncTx) (err error) {
		seen, err = tx.Seen(m)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return seen
}

func decodeSim(body []byte) (obj map[string]any, err error) {
	err = json.Unmarshal(body, &obj)
	return obj, err
}

// simUnread is how many sent messages and counted ones a bot hasn't read back.
func simUnread(s *syncer) (sent, counted int) { return len(s.sent), len(s.unread) }
