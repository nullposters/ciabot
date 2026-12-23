// Package bot wires the Discord gateway, slash commands and event handlers.
package bot

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/disgoorg/disgo"
	disgobot "github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/cache"
	"github.com/disgoorg/disgo/discord"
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
	setCommandName(cfg.CommandName)
	// Sync needs to see which other bots are online, which takes the privileged Presence Intent
	// (spec section 13.6). If Discord refuses it, go on without: syncing still works.
	err := run(ctx, cfg, st, log, build, cfg.SyncChannelID != 0)
	if errors.Is(err, errPresenceRefused) {
		acts := "acts on every message in the synced server"
		if !cfg.SyncAct {
			acts = "still acts on none, with " + config.EnvSyncAct + "=false"
		}
		log.Error("Discord refused the Presence Intent. Turn it on for the bot in the Discord Developer Portal: "+
			"until then this bot can't see which other bots are online",
			slog.String("meanwhile", "it "+acts))
		err = run(ctx, cfg, st, log, build, false)
	}
	return err
}

// run is one connection's lifetime. presences asks for the Presence Intent, and returns
// errPresenceRefused if Discord closes the gateway over a disallowed intent.
func run(ctx context.Context, cfg config.Config, st *store.Store, log *slog.Logger, build Build, presences bool) error {
	fatal := make(chan error, 1)
	intents := Intents
	cacheFlags := cache.FlagGuilds | cache.FlagChannels | cache.FlagRoles | cache.FlagMembers
	gatewayOpts := []gateway.ConfigOpt{}
	if presences {
		intents = append(slices.Clone(intents), gateway.IntentGuildPresences)
		cacheFlags |= cache.FlagPresences
	}
	if cfg.SyncChannelID != 0 && !cfg.SyncAct {
		// A bot that never acts shows Idle, so the others leave it out of the turns.
		gatewayOpts = append(gatewayOpts, gateway.WithPresenceOpts(gateway.WithOnlineStatus(discord.OnlineStatusIdle)))
	}
	synced := &syncedGuild{}
	model := newTopicModel(cfg.TopicSocket)
	commands := newInteractions(router(st, log, cfg.Dossiers, synced, model, cfg.RaadsURL), redactSecrets(log))
	var client *disgobot.Client
	client, err := disgo.New(cfg.Token,
		// disgo logs REST endpoint URLs, which hold webhook tokens: redact them.
		disgobot.WithLogger(redactSecrets(log)),
		disgobot.WithRestClientConfigOpts(rest.WithHTTPClient(restHTTPClient())),
		disgobot.WithGatewayConfigOpts(append(gatewayOpts,
			gateway.WithIntents(intents...),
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
		)...),
		// Guilds, channels, roles and the bot's own member are enough for permission
		// checks; skip other members and messages to keep memory small. With sync, the
		// presences of the other bots are kept too, and nobody else's.
		disgobot.WithCacheConfigOpts(
			cache.WithCaches(cacheFlags),
			cache.WithMemberCachePolicy(isSelf(&client)),
			cache.WithPresenceCachePolicy(func(p discord.Presence) bool {
				return slices.Contains(cfg.SyncPeers, p.PresenceUser.ID)
			}),
		),
		disgobot.WithEventListeners(commands),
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
		return stoppedEarly(ctx, fmt.Errorf("create client: %w", err))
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
	var acts func(incoming) bool
	stopSync := func() {}
	if cfg.SyncChannelID != 0 {
		runner := newSyncRunner(cfg, client, st, redactSecrets(log), synced, presences)
		acts = runner.actsOn
		// Sync outlives ctx: it stops after the pipeline, below, so the last counts still go out.
		stopSync = runner.listen(context.WithoutCancel(ctx), client)
	} else {
		// Counted messages are remembered either way; without sync nothing else forgets them.
		go func() {
			forget := time.NewTicker(syncForgetEvery)
			defer forget.Stop()
			for {
				if err := st.ForgetSeen(ctx, snowflake.New(time.Now().Add(-syncRemember-24*time.Hour))); err != nil && ctx.Err() == nil {
					log.Error("forget old counted messages", slog.Any("err", err))
				}
				select {
				case <-ctx.Done():
					return
				case <-forget.C:
				}
			}
		}()
	}
	stopPipeline := startPipeline(ctx, client, st, newVideoFetcher(ctx, cfg.YtDlp, log), log, cfg, acts, model)
	defer func() {
		// Messages and commands first, side by side: what the last ones count and change still goes
		// out to the other bots.
		var running sync.WaitGroup
		running.Go(commands.stop)
		stopPipeline()
		running.Wait()
		stopSync()
		commands.close()
		closeCtx, cancel := context.WithTimeout(context.Background(), closeTimeout)
		defer cancel()
		client.Close(closeCtx)
		log.Info("gateway closed")
	}()

	if err := syncCommands(ctx, client, cfg.DevGuildID, cfg.Dossiers, log); err != nil {
		return stoppedEarly(ctx, err)
	}

	if err := client.OpenGateway(ctx); err != nil {
		if presences && disallowedIntents(err) {
			return errPresenceRefused
		}
		return stoppedEarly(ctx, fmt.Errorf("open gateway: %w", err))
	}

	select {
	case <-ctx.Done():
		log.Info("shutting down")
		return nil
	case err := <-fatal:
		if presences && disallowedIntents(err) {
			return errPresenceRefused
		}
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

func syncCommands(ctx context.Context, client *disgobot.Client, devGuildID snowflake.ID, dossiers string, log *slog.Logger) error {
	var guilds []snowflake.ID
	scope := "global"
	if devGuildID != 0 {
		guilds = []snowflake.ID{devGuildID}
		scope = "dev guild " + devGuildID.String()
	}
	if err := handler.SyncCommands(client, Commands(dossiers), guilds, rest.WithCtx(ctx)); err != nil {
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
