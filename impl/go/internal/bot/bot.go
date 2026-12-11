// Package bot wires the Discord gateway, slash commands and event handlers.
package bot

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path"
	"runtime/debug"
	"strconv"
	"strings"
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
	"github.com/nullposters/ciabot/impl/go/internal/media"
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
// The caller owns st and closes it after Run returns.
func Run(ctx context.Context, cfg config.Config, st *store.Store, log *slog.Logger) error {
	fatal := make(chan error, 1)
	var client *disgobot.Client
	client, err := disgo.New(cfg.Token,
		// disgo logs REST endpoint URLs, which hold webhook tokens: redact them.
		disgobot.WithLogger(redactSecrets(log)),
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
		disgobot.WithEventListeners(router(st, log)),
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
	stopPipeline := startPipeline(client, st, newVideoFetcher(ctx, cfg.YtDlp, log), log)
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

// newVideoFetcher sets up video uploads (spec section 8.8), or returns nil to switch them off:
// when ytdlp is media.Off, or no yt-dlp is found. Links are fixed either way.
func newVideoFetcher(ctx context.Context, ytdlp string, log *slog.Logger) videoFetcher {
	if ytdlp == media.Off {
		log.Info("video uploads off (CIABOT_YTDLP=off)")
		return nil
	}
	tools, err := media.FindTools(ytdlp)
	if err != nil {
		log.Warn("video uploads off: embed fixes post links only", slog.Any("err", err))
		return nil
	}
	remux := "on"
	if tools.FFmpeg == "" {
		remux = "off (no ffmpeg/ffprobe): videos whose file is too big get the link"
	}
	log.Info("video uploads on", slog.String("yt_dlp", tools.YtDlp), slog.String("smaller_versions", remux))
	softMemoryLimit(log)
	go func() { // a broken or missing yt-dlp shows up in the log at startup, not at the first link
		vctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		out, err := exec.CommandContext(vctx, tools.YtDlp, "--version").Output()
		if err != nil {
			log.Warn("yt-dlp doesn't run; uploads will fall back to links", slog.Any("err", err))
			return
		}
		log.Info("yt-dlp", slog.String("version", strings.TrimSpace(string(out))))
	}()
	return media.New(tools)
}

// softMemoryLimit makes the garbage collector keep the heap under 3/4 of the service's cgroup
// memory limit, so a video held in memory (and the request built around it) doesn't let the heap
// grow past it before a collection. It does nothing when GOMEMLIMIT is set or there's no limit
// to read (not Linux, or no limit set).
func softMemoryLimit(log *slog.Logger) {
	if os.Getenv("GOMEMLIMIT") != "" {
		return
	}
	self, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return
	}
	limit := cgroupMemoryMax(string(self), os.ReadFile)
	if limit <= 0 {
		return
	}
	debug.SetMemoryLimit(limit / 4 * 3)
	log.Info("soft memory limit set", slog.Int64("bytes", limit/4*3), slog.Int64("cgroup_max", limit))
}

// cgroupMemoryMax returns the lowest memory.max on the way from this process's cgroup (v2, as
// /proc/self/cgroup gives it) up to the root, or 0 if none is set.
func cgroupMemoryMax(procSelfCgroup string, read func(string) ([]byte, error)) int64 {
	var dir string
	for _, line := range strings.Split(procSelfCgroup, "\n") {
		if p, ok := strings.CutPrefix(strings.TrimSpace(line), "0::"); ok {
			dir = p
		}
	}
	if !strings.HasPrefix(dir, "/") {
		return 0
	}
	var lowest int64
	for {
		raw, err := read(path.Join("/sys/fs/cgroup", dir, "memory.max"))
		if err == nil {
			// "max" means no limit, and doesn't parse.
			if n, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64); err == nil && n > 0 && (lowest == 0 || n < lowest) {
				lowest = n
			}
		}
		if dir == "/" {
			return lowest
		}
		dir = path.Dir(dir)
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
