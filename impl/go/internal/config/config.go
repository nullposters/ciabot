// Package config reads the bot's settings from the environment.
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"math"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/disgoorg/snowflake/v2"
)

// Environment variable names.
const (
	EnvToken      = "DISCORD_TOKEN"
	EnvDB         = "CIABOT_DB"
	EnvDevGuildID = "CIABOT_DEV_GUILD_ID"
	// EnvYtDlp is yt-dlp's path for video uploads, or "off". Unset: next to the binary, then PATH.
	EnvYtDlp = "CIABOT_YTDLP"
	// EnvAnnounceChannelID is a channel the bot posts to when it starts on a new build.
	EnvAnnounceChannelID = "CIABOT_ANNOUNCE_CHANNEL_ID"
	// EnvStateDirectory is set by systemd when the unit has StateDirectory=.
	EnvStateDirectory   = "STATE_DIRECTORY"
	EnvDossierGuilds    = "CIABOT_DOSSIER_GUILDS"
	EnvDossierSocket    = "CIABOT_DOSSIER_SOCKET"
	EnvDossierThreshold = "CIABOT_DOSSIER_THRESHOLD"
)

// DefaultDBName is the database file name used when CIABOT_DB is not set.
const DefaultDBName = "ciabot.db"

// Config is the process-wide configuration. Per-server settings live in the database, not here.
type Config struct {
	// Token is the Discord bot token. Never log it: Config implements slog.LogValuer
	// and String without it.
	Token string
	// DBPath is the SQLite database file.
	DBPath string
	// DevGuildID, when non-zero, registers slash commands in that one server
	// (instant) instead of globally.
	DevGuildID snowflake.ID
	// YtDlp is yt-dlp's path for video uploads (spec section 8.8); "off" switches uploads off, and
	// empty looks for it next to the binary, then on PATH.
	YtDlp string
	// AnnounceChannelID, when non-zero, is where the bot says so when it starts on a build it
	// hasn't announced before.
	AnnounceChannelID snowflake.ID
	// DossierGuilds is the operator's allowlist. An empty list disables dossiers.
	DossierGuilds []snowflake.ID
	// DossierSocket is the optional local topic worker's Unix socket.
	DossierSocket string
	// DossierThreshold overrides the minimum cosine score when populated.
	DossierThreshold *float64
}

// Load builds a Config from getenv (os.Getenv in production).
func Load(getenv func(string) string) (Config, error) {
	var cfg Config
	var errs []error

	cfg.Token = strings.TrimSpace(getenv(EnvToken))
	if cfg.Token == "" {
		errs = append(errs, fmt.Errorf("%s is required", EnvToken))
	}

	cfg.DBPath = dbPath(getenv)
	cfg.YtDlp = strings.TrimSpace(getenv(EnvYtDlp))

	if raw := strings.TrimSpace(getenv(EnvDevGuildID)); raw != "" {
		id, err := snowflake.Parse(raw)
		if err != nil || id == 0 {
			errs = append(errs, fmt.Errorf("%s must be a Discord server ID, got %q", EnvDevGuildID, raw))
		} else {
			cfg.DevGuildID = id
		}
	}

	if raw := strings.TrimSpace(getenv(EnvAnnounceChannelID)); raw != "" {
		id, err := snowflake.Parse(raw)
		if err != nil || id == 0 {
			errs = append(errs, fmt.Errorf("%s must be a Discord channel ID, got %q", EnvAnnounceChannelID, raw))
		} else {
			cfg.AnnounceChannelID = id
		}
	}

	if raw := strings.TrimSpace(getenv(EnvDossierGuilds)); raw != "" {
		for _, field := range strings.Split(raw, ",") {
			id, err := snowflake.Parse(strings.TrimSpace(field))
			if err != nil || id == 0 {
				errs = append(errs, fmt.Errorf("%s must contain comma-separated Discord server IDs", EnvDossierGuilds))
				break
			}
			cfg.DossierGuilds = append(cfg.DossierGuilds, id)
		}
	}
	cfg.DossierSocket = strings.TrimSpace(getenv(EnvDossierSocket))
	if cfg.DossierSocket != "" && !filepath.IsAbs(cfg.DossierSocket) {
		errs = append(errs, fmt.Errorf("%s must be an absolute socket path", EnvDossierSocket))
	}

	if raw := strings.TrimSpace(getenv(EnvDossierThreshold)); raw != "" {
		threshold, err := strconv.ParseFloat(raw, 64)
		if err != nil || math.IsNaN(threshold) || threshold < 0 || threshold > 1 {
			errs = append(errs, fmt.Errorf("%s must be between 0 and 1", EnvDossierThreshold))
		} else {
			cfg.DossierThreshold = &threshold
		}
	}
	if len(errs) > 0 {
		return Config{}, errors.Join(errs...)
	}
	return cfg, nil
}

// dbPath resolves CIABOT_DB, then $STATE_DIRECTORY/ciabot.db, then ./ciabot.db.
func dbPath(getenv func(string) string) string {
	if p := strings.TrimSpace(getenv(EnvDB)); p != "" {
		return p
	}
	if dir := strings.TrimSpace(getenv(EnvStateDirectory)); dir != "" {
		// systemd may pass several directories (':'-separated on Linux); the first is ours.
		if dirs := filepath.SplitList(dir); len(dirs) > 0 && dirs[0] != "" {
			return filepath.Join(dirs[0], DefaultDBName)
		}
	}
	return "./" + DefaultDBName
}

// LogValue implements slog.LogValuer. The token is reported only as set or not.
func (c Config) LogValue() slog.Value {
	return slog.GroupValue(
		slog.Bool("token_set", c.Token != ""),
		slog.String("db", c.DBPath),
		slog.String("dev_guild_id", c.devGuildString()),
		slog.String("yt_dlp", c.YtDlp),
		slog.String("announce_channel_id", idString(c.AnnounceChannelID)),
	)
}

// String implements fmt.Stringer without the token, so %v and %s are safe too.
func (c Config) String() string {
	return fmt.Sprintf("Config{token_set:%t db:%q dev_guild_id:%q yt_dlp:%q announce_channel_id:%q}", c.Token != "", c.DBPath, c.devGuildString(), c.YtDlp, idString(c.AnnounceChannelID))
}

// GoString implements fmt.GoStringer so %#v doesn't print the token either.
func (c Config) GoString() string { return c.String() }

func (c Config) devGuildString() string { return idString(c.DevGuildID) }

func idString(id snowflake.ID) string {
	if id == 0 {
		return ""
	}
	return id.String()
}
