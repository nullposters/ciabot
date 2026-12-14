// Package bot wires the Discord gateway, slash commands and event handlers.
package bot

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"sync"
	"time"

	"github.com/disgoorg/disgo"
	disgobot "github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/cache"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/gateway"
	"github.com/disgoorg/disgo/handler"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"

	"github.com/nullposters/ciabot/impl/go/internal/config"
	"github.com/nullposters/ciabot/impl/go/internal/store"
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
// cancelled, then closes the gateway. Cancellation is a clean exit (nil error).
// It returns an error if the gateway closes for good on its own, e.g. close code
// 4014 when the Message Content intent isn't enabled in the Developer Portal.
// The caller owns st and closes it after Run returns. build is the running binary, for the
// new-build announcement (cfg.AnnounceChannelID).
func Run(ctx context.Context, cfg config.Config, st *store.Store, log *slog.Logger, build Build) error {
	fatal := make(chan error, 1)
	var client *disgobot.Client
	client, err := disgo.New(cfg.Token,
		// disgo logs REST endpoint URLs, which hold webhook tokens: redact them.
		disgobot.WithLogger(redactSecrets(log)),
		disgobot.WithRestClientConfigOpts(rest.WithHTTPClient(restHTTPClient())),
		disgobot.WithGatewayConfigOpts(
			gateway.WithIntents(Intents...),
			// disgo calls this when it won't reconnect: a non-resumable close code,
			// a failed reconnect, or our own Close during shutdown (ctx is done then).
			gateway.WithCloseHandler(func(_ gateway.Gateway, err error, _ bool) {
				if ctx.Err() != nil {
					return
				}
				select {
				case fatal <- err:
				default:
				}
			}),
		),
		// Guilds, channels, roles and the bot's own member are enough for permission
		// checks; skip other members, presences and messages to keep memory small.
		disgobot.WithCacheConfigOpts(
			cache.WithCaches(cache.FlagGuilds, cache.FlagChannels, cache.FlagRoles, cache.FlagMembers),
			cache.WithMemberCachePolicy(isSelf(&client)),
		),
		disgobot.WithEventListeners(router(st, log, cfg.DossierGuilds)),
		// Set up new servers (default settings and tallies) as the bot sees them.
		disgobot.WithEventListenerFunc(func(e *events.GuildReady) { ensureGuild(ctx, st, e.GuildID, log) }),
		disgobot.WithEventListenerFunc(func(e *events.GuildJoin) { ensureGuild(ctx, st, e.GuildID, log) }),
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
	if cfg.DevGuildID == 0 {
		// Global mode: drop guild-scoped commands left over from dev mode, or they show twice.
		stale := &staleCommands{api: client.Rest, appID: client.ApplicationID, log: log}
		client.AddEventListeners(
			disgobot.NewListenerFunc(func(e *events.GuildReady) { stale.check(ctx, e.GuildID) }),
			disgobot.NewListenerFunc(func(e *events.GuildJoin) { stale.check(ctx, e.GuildID) }),
		)
	}
	if cfg.AnnounceChannelID != 0 {
		a := &announcer{
			api:     client.Rest,
			channel: cfg.AnnounceChannelID,
			build:   build,
			file:    filepath.Join(filepath.Dir(cfg.DBPath), announcedFile),
			log:     log,
		}
		// Ready comes again after a reconnect that can't resume; announce once per process.
		var once sync.Once
		client.AddEventListeners(disgobot.NewListenerFunc(func(*events.Ready) {
			once.Do(func() { go a.run(ctx) })
		}))
	}
	stopPipeline := startPipeline(ctx, client, st, newVideoFetcher(ctx, cfg.YtDlp, log), log, cfg)
	defer func() {
		stopPipeline()
		closeCtx, cancel := context.WithTimeout(context.Background(), closeTimeout)
		defer cancel()
		client.Close(closeCtx)
		log.Info("gateway closed")
	}()

	if err := syncCommands(ctx, client, cfg.DevGuildID, log); err != nil {
		return stoppedEarly(ctx, err)
	}

	if err := client.OpenGateway(ctx); err != nil {
		return stoppedEarly(ctx, fmt.Errorf("open gateway: %w", err))
	}

	select {
	case <-ctx.Done():
		log.Info("shutting down")
		return nil
	case err := <-fatal:
		return fmt.Errorf("gateway closed and will not reconnect: %w", err)
	}
}

// stoppedEarly turns an error caused by shutdown during startup into a clean exit.
func stoppedEarly(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return nil
	}
	return err
}

func syncCommands(ctx context.Context, client *disgobot.Client, devGuildID snowflake.ID, log *slog.Logger) error {
	var guilds []snowflake.ID
	scope := "global"
	if devGuildID != 0 {
		guilds = []snowflake.ID{devGuildID}
		scope = "dev guild " + devGuildID.String()
	}
	if err := handler.SyncCommands(client, Commands(), guilds, rest.WithCtx(ctx)); err != nil {
		return fmt.Errorf("register slash commands (%s): %w", scope, err)
	}
	log.Info("slash commands registered", slog.String("scope", scope))
	return nil
}

// ensureGuild stores a server's defaults the first time the bot sees it.
func ensureGuild(ctx context.Context, st *store.Store, guildID snowflake.ID, log *slog.Logger) {
	created, err := st.EnsureGuild(ctx, guildID)
	if err != nil {
		log.Error("set up guild", slog.String("guild_id", guildID.String()), slog.Any("err", err))
		return
	}
	if created {
		log.Info("new guild set up with defaults", slog.String("guild_id", guildID.String()))
	}
}
