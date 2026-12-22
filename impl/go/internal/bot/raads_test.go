package bot

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/snowflake/v2"
)

func TestRouterHandlesRaadsCommands(t *testing.T) {
	r := router(nil, slog.New(slog.DiscardHandler), "", nil, nil, "")
	for _, sub := range raadsOptions().Options {
		if !r.Match("/cia/raads/"+sub.Name, discord.InteractionTypeApplicationCommand, int(discord.ApplicationCommandTypeSlash)) {
			t.Errorf("router has no handler for /cia raads %s", sub.Name)
		}
	}
}

// A failure is a generic reply, and the log says neither whose score it was nor what it is.
func TestRaadsFailureKeepsScoresOutOfLogs(t *testing.T) {
	st := openTestStore(t)
	st.Close()
	var logged bytes.Buffer
	cmd := raadsCommands{st: st, log: slog.New(slog.NewTextHandler(&logged, nil))}
	for _, name := range []string{"set", "view", "forget", "leaderboard"} {
		logged.Reset()
		got := cmd.answer(context.Background(), 1, 987654321, name, []byte("137"))
		if got.Content != errorMessage().Content || !got.Flags.Has(discord.MessageFlagEphemeral) {
			t.Errorf("%s: reply = %+v", name, got)
		}
		if s := logged.String(); !strings.Contains(s, "/cia raads "+name) || strings.Contains(s, "987654321") || strings.Contains(s, "137") {
			t.Errorf("%s: log = %q", name, s)
		}
	}
}

// Every problem with a file's scores is listed, by place only: sync logs them.
func TestRaadsFileProblems(t *testing.T) {
	_, err := loadDataFile([]byte(`{"ciabot_data": 1, "raads": [
		{"user": "987654321", "score": 137}, {"user": "987654321", "score": 138},
		{"user": "0", "score": 241}, {"score": 1}, 5]}`))
	var problems fileProblems
	if !errors.As(err, &problems) || len(problems) != 5 {
		t.Fatalf("problems = %q, want 5", problems)
	}
	if s := err.Error(); strings.Contains(s, "987654321") || strings.Contains(s, "137") || strings.Contains(s, "138") {
		t.Errorf("the problems name a person or a score: %s", s)
	}
}

// Importing touches the scores of one server, and only when the whole file is good.
func TestRaadsImport(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	for _, guild := range []snowflake.ID{1, 2} {
		if err := st.SetRaads(ctx, guild, 7, 50); err != nil {
			t.Fatal(err)
		}
	}
	im := importer{st: st, guildID: 1, content: []byte(`{"ciabot_data": 1, "pause": "sometimes", "raads": [{"user": "7", "score": 60}]}`)}
	if _, _, err := im.apply(ctx, transferNow); err == nil {
		t.Error("a file with a bad pause was accepted")
	}
	if n, err := st.Raads(ctx, 1, 7); n != 50 || err != nil {
		t.Errorf("a refused file changed the score: %d, %v", n, err)
	}
	file := []byte(`{"ciabot_data": 1, "raads": [{"user": "7", "score": 60}, {"user": "8", "score": 0}]}`)
	if done, _ := importNow(t, st, 1, file); len(done) != 1 || done[0] != "RAADS-R scores: 1 added, 1 replaced" {
		t.Errorf("done = %q", done)
	}
	if done, _ := importNow(t, st, 1, file); len(done) != 0 {
		t.Errorf("importing again changed %q", done)
	}
	if got := exportedRaads(t, st, 1); len(got) != 2 || got["7"] != 60 || got["8"] != 0 {
		t.Errorf("server 1 = %v", got)
	}
	if got := exportedRaads(t, st, 2); len(got) != 1 || got["7"] != 50 {
		t.Errorf("server 2 = %v", got)
	}
	// A settings file leaves them alone.
	importNow(t, st, 1, []byte("format = 1\nbase_chance = 33\n"))
	if got := exportedRaads(t, st, 1); len(got) != 2 {
		t.Errorf("after a settings file, server 1 = %v", got)
	}
}
