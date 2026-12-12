package bot

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
)

// staleCommandsTimeout bounds the REST calls that check one server for stale commands.
const staleCommandsTimeout = 30 * time.Second

// guildCommandsAPI is the part of Discord's REST API that clears guild-scoped slash
// commands. *rest.Rest implements it; tests use a fake.
type guildCommandsAPI interface {
	GetGuildCommands(applicationID snowflake.ID, guildID snowflake.ID, withLocalizations bool, opts ...rest.RequestOpt) ([]discord.ApplicationCommand, error)
	SetGuildCommands(applicationID snowflake.ID, guildID snowflake.ID, commands []discord.ApplicationCommandCreate, opts ...rest.RequestOpt) ([]discord.ApplicationCommand, error)
}

// staleCommands removes guild-scoped slash commands left over from dev mode. In global
// mode they would show up next to the global ones, so every command appears twice.
type staleCommands struct {
	api   guildCommandsAPI
	appID snowflake.ID
	log   *slog.Logger

	// done holds the servers already checked, so a gateway reconnect (which sends
	// GuildReady again) doesn't repeat the REST calls.
	done sync.Map
}

// check clears a server's guild-scoped commands in the background, so slow REST calls
// don't hold up the gateway. ctx cancels it on shutdown.
func (s *staleCommands) check(ctx context.Context, guildID snowflake.ID) {
	if _, seen := s.done.Load(guildID); seen {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(ctx, staleCommandsTimeout)
		defer cancel()
		s.clear(ctx, guildID)
	}()
}

// clear removes a server's guild-scoped commands, if it has any. Servers without any get
// only the read, no write. Errors are logged; the next GuildReady tries again.
func (s *staleCommands) clear(ctx context.Context, guildID snowflake.ID) {
	if _, seen := s.done.LoadOrStore(guildID, struct{}{}); seen {
		return
	}
	cmds, err := s.api.GetGuildCommands(s.appID, guildID, false, rest.WithCtx(ctx))
	if err != nil {
		s.done.Delete(guildID)
		s.log.Error("list guild commands", slog.String("guild_id", guildID.String()), slog.Any("err", err))
		return
	}
	if len(cmds) == 0 {
		return
	}
	if _, err := s.api.SetGuildCommands(s.appID, guildID, []discord.ApplicationCommandCreate{}, rest.WithCtx(ctx)); err != nil {
		s.done.Delete(guildID)
		s.log.Error("remove stale guild commands", slog.String("guild_id", guildID.String()), slog.Any("err", err))
		return
	}
	s.log.Info("removed stale guild commands", slog.String("guild_id", guildID.String()), slog.Int("count", len(cmds)))
}
