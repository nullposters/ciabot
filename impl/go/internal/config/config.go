// Package config reads the bot's settings from the environment.
package config

import (
	"cmp"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/disgoorg/snowflake/v2"
	"github.com/nullposters/ciabot/impl/go/internal/syncroles"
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
	EnvStateDirectory = "STATE_DIRECTORY"
	// EnvDossiers is which kind of dossiers this deployment has, in every server it's in.
	EnvDossiers = "CIABOT_DOSSIERS"
	// EnvDossierGuilds is what EnvDossiers replaced.
	EnvDossierGuilds    = "CIABOT_DOSSIER_GUILDS"
	EnvTopicSocket      = "CIABOT_TOPIC_SOCKET"
	EnvDossierSocket    = "CIABOT_DOSSIER_SOCKET"
	EnvDossierThreshold = "CIABOT_DOSSIER_THRESHOLD"
	// EnvSyncChannel is a private channel to sync a shared server through, and EnvSyncPeers the
	// other bots' user IDs (spec section 13). Both or neither.
	EnvSyncChannel = "CIABOT_SYNC_CHANNEL"
	EnvSyncPeers   = "CIABOT_SYNC_PEERS"
	// EnvSyncAct is whether this bot takes turns acting on messages in the synced server.
	EnvSyncAct       = "CIABOT_SYNC_ACT"
	EnvSyncRoleGuild = "CIABOT_SYNC_ROLE_GUILD"
	EnvSyncRoles     = "CIABOT_SYNC_ROLES"
	EnvSyncRolePeers = "CIABOT_SYNC_ROLE_PEERS"
	// EnvRaadsURL is a page where people can take the RAADS-R (spec section 12).
	EnvRaadsURL = "CIABOT_RAADS_URL"
	// EnvCommandName is the name of the bot's own commands: /<name> and /<name>-admin.
	EnvCommandName = "CIABOT_COMMAND_NAME"
)

// The values of CIABOT_DOSSIERS.
const (
	DossiersOff = "off"
	// DossiersRoster is Go's own dossiers: a server's managers activate them for a roster.
	DossiersRoster = "roster"
	// DossiersEnlist is the spec's dossiers (section 10): each person enlists, or doesn't.
	DossiersEnlist = "enlist"
)

// MaxSyncPeers is the most bots CIABOT_SYNC_PEERS can list.
const MaxSyncPeers = 25

// MaxRaadsURL is the longest CIABOT_RAADS_URL, in characters.
const MaxRaadsURL = 500

// DefaultCommandName is the commands' name when CIABOT_COMMAND_NAME is not set.
const DefaultCommandName = "cia"

// commandNames is what CIABOT_COMMAND_NAME can be: Discord's 32 characters, with room for -admin.
var commandNames = regexp.MustCompile(`^[a-z0-9_-]{1,26}$`)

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
	// Dossiers is DossiersRoster or DossiersEnlist, or empty when this deployment has no dossiers.
	Dossiers string
	// DossierGuildsIgnored is whether the old CIABOT_DOSSIER_GUILDS is still set. It does nothing.
	DossierGuildsIgnored bool
	// DossierSocket is the optional local topic worker's Unix socket.
	DossierSocket string
	TopicSocket   string
	// DossierThreshold overrides the minimum cosine score when populated.
	DossierThreshold *float64
	// SyncChannelID, when non-zero, is the channel the bot syncs a shared server through, with
	// the bots in SyncPeers (spec section 13).
	SyncChannelID snowflake.ID
	SyncPeers     []snowflake.ID
	// SyncAct is whether the bot takes turns acting on messages in the synced server (spec
	// section 13.6). True unless CIABOT_SYNC_ACT is false.
	SyncAct       bool
	SyncRoleGuild snowflake.ID
	SyncRolePeers []snowflake.ID
	SyncRoles     []string
	// RaadsURL is what /cia raads take links to, or empty for no link.
	RaadsURL string
	// CommandName is the name of the bot's own commands: /<name> and /<name>-admin.
	CommandName string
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

	switch raw := strings.ToLower(strings.TrimSpace(getenv(EnvDossiers))); raw {
	case "", DossiersOff:
	case DossiersRoster, DossiersEnlist:
		cfg.Dossiers = raw
	default:
		errs = append(errs, fmt.Errorf("%s must be off, roster or enlist, got %q", EnvDossiers, raw))
	}
	// The old per-server list turns nothing on: only CIABOT_DOSSIERS does, for the whole deployment.
	cfg.DossierGuildsIgnored = strings.TrimSpace(getenv(EnvDossierGuilds)) != ""
	cfg.DossierSocket = strings.TrimSpace(getenv(EnvDossierSocket))
	cfg.TopicSocket = strings.TrimSpace(getenv(EnvTopicSocket))
	if cfg.TopicSocket != "" && !filepath.IsAbs(cfg.TopicSocket) {
		errs = append(errs, fmt.Errorf("%s must be an absolute socket path", EnvTopicSocket))
	}
	if cfg.TopicSocket != "" && cfg.DossierSocket != "" && filepath.Clean(cfg.TopicSocket) == filepath.Clean(cfg.DossierSocket) {
		errs = append(errs, fmt.Errorf("%s and %s need separate worker sockets", EnvTopicSocket, EnvDossierSocket))
	}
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
	switch name := strings.ToLower(strings.TrimSpace(getenv(EnvCommandName))); {
	case name == "":
		cfg.CommandName = DefaultCommandName
	case !commandNames.MatchString(name):
		errs = append(errs, fmt.Errorf("%s must be 1 to 26 of a-z, 0-9, - and _, got %q", EnvCommandName, name))
	case name == "tally" || name == "leaderboard":
		errs = append(errs, fmt.Errorf("%s can't be tally or leaderboard", EnvCommandName))
	default:
		cfg.CommandName = name
	}
	raadsURL, err := readRaadsURL(getenv(EnvRaadsURL))
	if err != nil {
		errs = append(errs, err)
	}
	cfg.RaadsURL = raadsURL
	errs = append(errs, cfg.loadSync(getenv)...)
	errs = append(errs, cfg.loadSyncRoles(getenv)...)
	if len(errs) > 0 {
		return Config{}, errors.Join(errs...)
	}
	return cfg, nil
}

// loadSync reads the sync settings (spec section 2.1): the channel and the peers come together or
// not at all, and CIABOT_SYNC_ACT is true or false.
func (c *Config) loadSync(getenv func(string) string) []error {
	var errs []error
	c.SyncAct = true
	switch raw := strings.ToLower(strings.TrimSpace(getenv(EnvSyncAct))); raw {
	case "", "true":
	case "false":
		c.SyncAct = false
	default:
		errs = append(errs, fmt.Errorf("%s must be true or false, got %q", EnvSyncAct, raw))
	}

	rawChannel := strings.TrimSpace(getenv(EnvSyncChannel))
	rawPeers := strings.TrimSpace(getenv(EnvSyncPeers))
	switch {
	case rawChannel == "" && rawPeers == "":
		return errs
	case rawChannel == "":
		return append(errs, fmt.Errorf("%s is set, so %s must be too", EnvSyncPeers, EnvSyncChannel))
	case rawPeers == "":
		return append(errs, fmt.Errorf("%s is set, so %s must be too", EnvSyncChannel, EnvSyncPeers))
	}
	channel, ok := parseID(rawChannel)
	if !ok {
		errs = append(errs, fmt.Errorf("%s must be a Discord channel ID, got %q", EnvSyncChannel, rawChannel))
	}
	peers, err := readSyncPeers(rawPeers, EnvSyncPeers)
	if err != nil {
		return append(errs, err)
	}
	if len(errs) == 0 {
		c.SyncChannelID, c.SyncPeers = channel, peers
	}
	return errs
}

func readSyncPeers(raw, name string) ([]snowflake.ID, error) {
	var peers []snowflake.ID
	for _, field := range strings.Split(raw, ",") {
		id, ok := parseID(strings.TrimSpace(field))
		if !ok {
			return nil, fmt.Errorf("%s must be comma-separated bot user IDs, got %q", name, strings.TrimSpace(field))
		}
		peers = append(peers, id)
	}
	if len(peers) > MaxSyncPeers {
		return nil, fmt.Errorf("%s can list at most %d bots, got %d", name, MaxSyncPeers, len(peers))
	}
	return peers, nil
}

func (c *Config) loadSyncRoles(getenv func(string) string) []error {
	rawGuild := strings.TrimSpace(getenv(EnvSyncRoleGuild))
	roles, err := syncroles.Parse(getenv(EnvSyncRoles))
	if err != nil {
		return []error{fmt.Errorf("%s: %w", EnvSyncRoles, err)}
	}
	rawPeers := strings.TrimSpace(getenv(EnvSyncRolePeers))
	if rawGuild == "" && roles == nil && rawPeers == "" {
		return nil
	}
	guild, ok := parseID(rawGuild)
	if !ok || roles == nil || c.SyncChannelID == 0 {
		return []error{fmt.Errorf("%s and %s must be set with %s and %s", EnvSyncRoles, EnvSyncRoleGuild, EnvSyncChannel, EnvSyncPeers)}
	}
	peers := c.SyncPeers
	if rawPeers != "" {
		peers, err = readSyncPeers(rawPeers, EnvSyncRolePeers)
		if err != nil {
			return []error{err}
		}
	}
	c.SyncRoleGuild, c.SyncRoles, c.SyncRolePeers = guild, roles, peers
	return nil
}

// readRaadsURL reads CIABOT_RAADS_URL (spec section 2.1): empty, or an https link that can go in
// angle brackets.
func readRaadsURL(raw string) (string, error) {
	const scheme = "https://"
	link := strings.TrimSpace(raw)
	switch {
	case link == "":
		return "", nil
	case len(link) <= len(scheme) || !strings.EqualFold(link[:len(scheme)], scheme):
		return "", fmt.Errorf("%s must be a link starting with %s", EnvRaadsURL, scheme)
	case strings.ContainsAny(link, "<>") || strings.ContainsFunc(link, unicode.IsSpace):
		return "", fmt.Errorf("%s can't have spaces, < or > in it", EnvRaadsURL)
	case utf8.RuneCountInString(link) > MaxRaadsURL:
		return "", fmt.Errorf("%s can be at most %d characters", EnvRaadsURL, MaxRaadsURL)
	}
	return link, nil
}

// parseID reads a Discord ID: decimal digits, not zero, and small enough to store.
func parseID(raw string) (snowflake.ID, bool) {
	if raw == "" || strings.TrimLeft(raw, "0123456789") != "" {
		return 0, false
	}
	n, err := strconv.ParseUint(raw, 10, 63)
	return snowflake.ID(n), err == nil && n != 0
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
		slog.String("dossiers", cmp.Or(c.Dossiers, DossiersOff)),
		slog.String("sync_channel_id", idString(c.SyncChannelID)),
		slog.Int("sync_peers", len(c.SyncPeers)),
		slog.Bool("sync_act", c.SyncAct),
		slog.String("raads_url", c.RaadsURL),
		slog.String("command_name", c.CommandName),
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
