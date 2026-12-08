// Package bot wires the Discord gateway, slash commands and event handlers.
package bot

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/disgoorg/disgo"
	disgobot "github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/cache"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/gateway"
	"github.com/disgoorg/disgo/handler"
	"github.com/disgoorg/snowflake/v2"

	"github.com/nullposters/ciabot/internal/config"
)

// Intents are the gateway intents the bot asks for. MessageContent is privileged:
// it must also be switched on in the Developer Portal.
var Intents = []gateway.Intents{
	gateway.IntentGuilds,
	gateway.IntentGuildMessages,
	gateway.IntentMessageContent,
}

// closeTimeout bounds how long shutdown waits for the gateway to close.
const closeTimeout = 10 * time.Second

// Run connects to Discord, registers the slash commands and blocks until ctx is
// cancelled, then closes the gateway.
func Run(ctx context.Context, cfg config.Config, log *slog.Logger) error {
	client, err := disgo.New(cfg.Token,
		disgobot.WithLogger(log),
		disgobot.WithGatewayConfigOpts(
			gateway.WithIntents(Intents...),
		),
		// Guilds, channels and roles are enough for permission checks later;
		// skip members, presences and messages to keep memory small.
		disgobot.WithCacheConfigOpts(
			cache.WithCaches(cache.FlagGuilds, cache.FlagChannels, cache.FlagRoles),
		),
		disgobot.WithEventListeners(router()),
		disgobot.WithEventListenerFunc(func(e *events.Ready) {
			log.Info("connected to gateway",
				slog.String("user", e.User.Username),
				slog.String("user_id", e.User.ID.String()),
				slog.Int("guilds", len(e.Guilds)),
			)
		}),
	)
	if err != nil {
		return fmt.Errorf("create client: %w", err)
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), closeTimeout)
		defer cancel()
		client.Close(closeCtx)
		log.Info("gateway closed")
	}()

	if err := syncCommands(client, cfg.DevGuildID, log); err != nil {
		return err
	}

	if err := client.OpenGateway(ctx); err != nil {
		return fmt.Errorf("open gateway: %w", err)
	}

	<-ctx.Done()
	log.Info("shutting down")
	return nil
}

func syncCommands(client *disgobot.Client, devGuildID snowflake.ID, log *slog.Logger) error {
	var guilds []snowflake.ID
	scope := "global"
	if devGuildID != 0 {
		guilds = []snowflake.ID{devGuildID}
		scope = "dev guild " + devGuildID.String()
	}
	if err := handler.SyncCommands(client, Commands(), guilds); err != nil {
		return fmt.Errorf("register slash commands (%s): %w", scope, err)
	}
	log.Info("slash commands registered", slog.String("scope", scope))
	return nil
}
