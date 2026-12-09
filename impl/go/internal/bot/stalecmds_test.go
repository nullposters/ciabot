package bot

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
)

const testApp snowflake.ID = 5000

type setCall struct {
	appID, guildID snowflake.ID
	commands       []discord.ApplicationCommandCreate
}

type fakeGuildCommands struct {
	mu      sync.Mutex
	cmds    map[snowflake.ID][]discord.ApplicationCommand
	getErr  error
	setErr  error
	gets    []snowflake.ID
	sets    []setCall
	getDone chan struct{}
}

func (f *fakeGuildCommands) GetGuildCommands(appID, guildID snowflake.ID, _ bool, _ ...rest.RequestOpt) ([]discord.ApplicationCommand, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gets = append(f.gets, guildID)
	if f.getDone != nil {
		defer func() { f.getDone <- struct{}{} }()
	}
	if f.getErr != nil {
		return nil, f.getErr
	}
	return f.cmds[guildID], nil
}

func (f *fakeGuildCommands) SetGuildCommands(appID, guildID snowflake.ID, commands []discord.ApplicationCommandCreate, _ ...rest.RequestOpt) ([]discord.ApplicationCommand, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sets = append(f.sets, setCall{appID: appID, guildID: guildID, commands: commands})
	if f.setErr != nil {
		return nil, f.setErr
	}
	f.cmds[guildID] = nil
	return nil, nil
}

func newStale(api *fakeGuildCommands) (*staleCommands, *bytes.Buffer) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&lockedWriter{w: &buf}, &slog.HandlerOptions{Level: slog.LevelDebug}))
	return &staleCommands{api: api, appID: testApp, log: log}, &buf
}

func staleSlashCommands(n int) []discord.ApplicationCommand {
	out := make([]discord.ApplicationCommand, n)
	for i := range out {
		out[i] = discord.SlashCommand{}
	}
	return out
}

func TestStaleCommandsRemovesLeftovers(t *testing.T) {
	api := &fakeGuildCommands{cmds: map[snowflake.ID][]discord.ApplicationCommand{testGuild: staleSlashCommands(3)}}
	s, logs := newStale(api)

	s.clear(context.Background(), testGuild)

	if len(api.sets) != 1 {
		t.Fatalf("SetGuildCommands calls = %d, want 1", len(api.sets))
	}
	got := api.sets[0]
	if got.appID != testApp || got.guildID != testGuild || got.commands == nil || len(got.commands) != 0 {
		t.Errorf("SetGuildCommands(%v, %v, %#v), want (%v, %v, empty non-nil list)", got.appID, got.guildID, got.commands, testApp, testGuild)
	}
	if n := strings.Count(logs.String(), "removed stale guild commands"); n != 1 {
		t.Errorf("removal logged %d times, want 1; logs:\n%s", n, logs)
	}
	if !strings.Contains(logs.String(), "count=3") || !strings.Contains(logs.String(), "guild_id="+testGuild.String()) {
		t.Errorf("log missing count or guild; logs:\n%s", logs)
	}
}

func TestStaleCommandsNoLeftoversNoWrite(t *testing.T) {
	api := &fakeGuildCommands{cmds: map[snowflake.ID][]discord.ApplicationCommand{}}
	s, logs := newStale(api)

	s.clear(context.Background(), testGuild)

	if len(api.gets) != 1 {
		t.Errorf("GetGuildCommands calls = %d, want 1", len(api.gets))
	}
	if len(api.sets) != 0 {
		t.Errorf("SetGuildCommands calls = %d, want 0", len(api.sets))
	}
	if logs.Len() != 0 {
		t.Errorf("want no logs, got:\n%s", logs)
	}
}

func TestStaleCommandsOncePerGuild(t *testing.T) {
	api := &fakeGuildCommands{cmds: map[snowflake.ID][]discord.ApplicationCommand{testGuild: staleSlashCommands(2)}}
	s, logs := newStale(api)

	s.clear(context.Background(), testGuild)
	s.clear(context.Background(), testGuild)

	if len(api.gets) != 1 || len(api.sets) != 1 {
		t.Errorf("gets=%d sets=%d, want 1 and 1", len(api.gets), len(api.sets))
	}
	if n := strings.Count(logs.String(), "removed stale guild commands"); n != 1 {
		t.Errorf("removal logged %d times, want 1", n)
	}
}

func TestStaleCommandsGetErrorRetriesLater(t *testing.T) {
	api := &fakeGuildCommands{cmds: map[snowflake.ID][]discord.ApplicationCommand{testGuild: staleSlashCommands(1)}, getErr: errors.New("boom")}
	s, logs := newStale(api)

	s.clear(context.Background(), testGuild)

	if len(api.sets) != 0 {
		t.Errorf("SetGuildCommands calls = %d, want 0", len(api.sets))
	}
	if !strings.Contains(logs.String(), "list guild commands") {
		t.Errorf("error not logged; logs:\n%s", logs)
	}

	api.getErr = nil
	s.clear(context.Background(), testGuild)

	if len(api.sets) != 1 {
		t.Errorf("after recovery SetGuildCommands calls = %d, want 1", len(api.sets))
	}
}

func TestStaleCommandsSetErrorRetriesLater(t *testing.T) {
	api := &fakeGuildCommands{cmds: map[snowflake.ID][]discord.ApplicationCommand{testGuild: staleSlashCommands(1)}, setErr: errors.New("boom")}
	s, logs := newStale(api)

	s.clear(context.Background(), testGuild)

	if strings.Contains(logs.String(), "removed stale guild commands") {
		t.Errorf("logged removal although the write failed; logs:\n%s", logs)
	}
	if !strings.Contains(logs.String(), "remove stale guild commands") {
		t.Errorf("error not logged; logs:\n%s", logs)
	}

	api.setErr = nil
	s.clear(context.Background(), testGuild)

	if len(api.sets) != 2 {
		t.Errorf("SetGuildCommands calls = %d, want 2 (one failed, one retried)", len(api.sets))
	}
}

func TestStaleCommandsCheckRunsInBackground(t *testing.T) {
	api := &fakeGuildCommands{cmds: map[snowflake.ID][]discord.ApplicationCommand{}, getDone: make(chan struct{}, 1)}
	s, _ := newStale(api)

	s.check(context.Background(), testGuild)

	select {
	case <-api.getDone:
	case <-time.After(5 * time.Second):
		t.Fatal("check did not query the guild's commands")
	}
}
