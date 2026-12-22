package config

import (
	"bytes"
	"fmt"
	"log/slog"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/disgoorg/snowflake/v2"
)

const testToken = "test-token-not-real.abc123"

func env(vars map[string]string) func(string) string {
	return func(k string) string { return vars[k] }
}

func TestLoad(t *testing.T) {
	stateDir := filepath.Join("state", "ciabot")

	tests := []struct {
		name string
		vars map[string]string
		want Config
	}{
		{
			name: "token only uses ./ciabot.db",
			vars: map[string]string{EnvToken: testToken},
			want: Config{Token: testToken, DBPath: "./ciabot.db"},
		},
		{
			name: "token is trimmed",
			vars: map[string]string{EnvToken: "  " + testToken + "\n"},
			want: Config{Token: testToken, DBPath: "./ciabot.db"},
		},
		{
			name: "STATE_DIRECTORY sets the default db path",
			vars: map[string]string{EnvToken: testToken, EnvStateDirectory: stateDir},
			want: Config{Token: testToken, DBPath: filepath.Join(stateDir, "ciabot.db")},
		},
		{
			name: "STATE_DIRECTORY with several dirs uses the first",
			vars: map[string]string{EnvToken: testToken, EnvStateDirectory: stateDir + string(filepath.ListSeparator) + "other"},
			want: Config{Token: testToken, DBPath: filepath.Join(stateDir, "ciabot.db")},
		},
		{
			name: "CIABOT_DB wins over STATE_DIRECTORY",
			vars: map[string]string{EnvToken: testToken, EnvStateDirectory: stateDir, EnvDB: "custom.db"},
			want: Config{Token: testToken, DBPath: "custom.db"},
		},
		{
			name: "dev guild id is parsed",
			vars: map[string]string{EnvToken: testToken, EnvDevGuildID: "123456789012345678"},
			want: Config{Token: testToken, DBPath: "./ciabot.db", DevGuildID: snowflake.ID(123456789012345678)},
		},
		{
			name: "roster dossiers",
			vars: map[string]string{EnvToken: testToken, EnvDossiers: " Roster "},
			want: Config{Token: testToken, DBPath: "./ciabot.db", Dossiers: DossiersRoster},
		},
		{
			name: "command name",
			vars: map[string]string{EnvToken: testToken, EnvCommandName: " My_Agency-2 "},
			want: Config{Token: testToken, DBPath: "./ciabot.db", CommandName: "my_agency-2"},
		},
		{
			name: "enlist dossiers",
			vars: map[string]string{EnvToken: testToken, EnvDossiers: "ENLIST"},
			want: Config{Token: testToken, DBPath: "./ciabot.db", Dossiers: DossiersEnlist},
		},
		{
			name: "dossiers off",
			vars: map[string]string{EnvToken: testToken, EnvDossiers: "off"},
			want: Config{Token: testToken, DBPath: "./ciabot.db"},
		},
		{
			name: "both dossier settings, for upgrading without a gap",
			vars: map[string]string{EnvToken: testToken, EnvDossiers: "roster", EnvDossierGuilds: "1"},
			want: Config{Token: testToken, DBPath: "./ciabot.db", Dossiers: DossiersRoster, DossierGuildsIgnored: true},
		},
		{
			name: "the old dossier server list turns nothing on",
			vars: map[string]string{EnvToken: testToken, EnvDossierGuilds: "1"},
			want: Config{Token: testToken, DBPath: "./ciabot.db", DossierGuildsIgnored: true},
		},
		{
			name: "yt-dlp path is trimmed",
			vars: map[string]string{EnvToken: testToken, EnvYtDlp: " /opt/side/ciabot/yt-dlp\n"},
			want: Config{Token: testToken, DBPath: "./ciabot.db", YtDlp: "/opt/side/ciabot/yt-dlp"},
		},
		{
			name: "yt-dlp off",
			vars: map[string]string{EnvToken: testToken, EnvYtDlp: "off"},
			want: Config{Token: testToken, DBPath: "./ciabot.db", YtDlp: "off"},
		},
		{
			name: "announce channel",
			vars: map[string]string{EnvToken: testToken, EnvAnnounceChannelID: " 223456789012345678 "},
			want: Config{Token: testToken, DBPath: "./ciabot.db", AnnounceChannelID: snowflake.ID(223456789012345678)},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Load(env(tt.vars))
			if err != nil {
				t.Fatalf("Load() error = %v", err)
			}
			if tt.vars[EnvSyncAct] == "" {
				tt.want.SyncAct = true // the default
			}
			if tt.want.CommandName == "" {
				tt.want.CommandName = "cia" // the default
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("Load() = %#v, want %#v (token equal: %t)", got, tt.want, got.Token == tt.want.Token)
			}
		})
	}
}

func TestLoadErrors(t *testing.T) {
	tests := []struct {
		name    string
		vars    map[string]string
		wantErr []string
	}{
		{
			name:    "missing token",
			vars:    map[string]string{},
			wantErr: []string{"DISCORD_TOKEN is required"},
		},
		{
			name:    "blank token",
			vars:    map[string]string{EnvToken: "   "},
			wantErr: []string{"DISCORD_TOKEN is required"},
		},
		{
			name:    "dev guild id not a number",
			vars:    map[string]string{EnvToken: testToken, EnvDevGuildID: "my-server"},
			wantErr: []string{"CIABOT_DEV_GUILD_ID must be a Discord server ID"},
		},
		{
			name:    "dev guild id zero",
			vars:    map[string]string{EnvToken: testToken, EnvDevGuildID: "0"},
			wantErr: []string{"CIABOT_DEV_GUILD_ID must be a Discord server ID"},
		},
		{
			name:    "announce channel not a number",
			vars:    map[string]string{EnvToken: testToken, EnvAnnounceChannelID: "#bot-updates"},
			wantErr: []string{"CIABOT_ANNOUNCE_CHANNEL_ID must be a Discord channel ID"},
		},
		{
			name:    "command name too long",
			vars:    map[string]string{EnvToken: testToken, EnvCommandName: strings.Repeat("a", 27)},
			wantErr: []string{"CIABOT_COMMAND_NAME must be 1 to 26"},
		},
		{
			name:    "command name with a space",
			vars:    map[string]string{EnvToken: testToken, EnvCommandName: "the cia"},
			wantErr: []string{"CIABOT_COMMAND_NAME must be 1 to 26"},
		},
		{
			name:    "command name kept for tallies",
			vars:    map[string]string{EnvToken: testToken, EnvCommandName: "Tally"},
			wantErr: []string{"CIABOT_COMMAND_NAME can't be tally or leaderboard"},
		},
		{
			name:    "unknown dossiers mode",
			vars:    map[string]string{EnvToken: testToken, EnvDossiers: "everyone"},
			wantErr: []string{`CIABOT_DOSSIERS must be off, roster or enlist, got "everyone"`},
		},
		{
			name:    "raads link without https",
			vars:    map[string]string{EnvToken: testToken, EnvRaadsURL: "http://raads.example"},
			wantErr: []string{"CIABOT_RAADS_URL must be a link starting with https://"},
		},
		{
			name:    "all errors reported together",
			vars:    map[string]string{EnvDevGuildID: "nope"},
			wantErr: []string{"DISCORD_TOKEN is required", "CIABOT_DEV_GUILD_ID must be a Discord server ID"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Load(env(tt.vars))
			if err == nil {
				t.Fatalf("Load() = %v, want error", got)
			}
			if !reflect.DeepEqual(got, Config{}) {
				t.Fatalf("Load() returned non-zero config on error: %v", got)
			}
			for _, want := range tt.wantErr {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not contain %q", err, want)
				}
			}
		})
	}
}

func TestConfigNeverPrintsToken(t *testing.T) {
	cfg := Config{Token: testToken, DBPath: "./ciabot.db", DevGuildID: 42}

	var logged bytes.Buffer
	slog.New(slog.NewTextHandler(&logged, nil)).Info("config", "config", cfg)
	var loggedJSON bytes.Buffer
	slog.New(slog.NewJSONHandler(&loggedJSON, nil)).Info("config", slog.Any("config", cfg))

	outputs := map[string]string{
		"slog text": logged.String(),
		"slog json": loggedJSON.String(),
		"%v":        fmt.Sprintf("%v", cfg),
		"%+v":       fmt.Sprintf("%+v", cfg),
		"%#v":       fmt.Sprintf("%#v", cfg),
		"%s":        fmt.Sprintf("%s", cfg),
	}
	for name, out := range outputs {
		if strings.Contains(out, testToken) {
			t.Errorf("%s output contains the token: %s", name, out)
		}
		if !strings.Contains(out, "token_set") {
			t.Errorf("%s output does not say whether the token is set: %s", name, out)
		}
	}
}

func TestLoadSync(t *testing.T) {
	base := map[string]string{EnvToken: testToken}
	with := func(vars map[string]string) map[string]string {
		out := map[string]string{}
		for k, v := range base {
			out[k] = v
		}
		for k, v := range vars {
			out[k] = v
		}
		return out
	}
	t.Run("channel and peers", func(t *testing.T) {
		cfg, err := Load(env(with(map[string]string{EnvSyncChannel: " 111 ", EnvSyncPeers: "222, 333 "})))
		if err != nil {
			t.Fatal(err)
		}
		if cfg.SyncChannelID != 111 || !reflect.DeepEqual(cfg.SyncPeers, []snowflake.ID{222, 333}) || !cfg.SyncAct {
			t.Errorf("got channel %d, peers %v, act %t", cfg.SyncChannelID, cfg.SyncPeers, cfg.SyncAct)
		}
	})
	t.Run("act is true or false, any case", func(t *testing.T) {
		for raw, want := range map[string]bool{"": true, " TRUE ": true, "False": false, "false": false} {
			cfg, err := Load(env(with(map[string]string{EnvSyncAct: raw})))
			if err != nil || cfg.SyncAct != want {
				t.Errorf("%q: act = %t, err %v; want %t", raw, cfg.SyncAct, err, want)
			}
		}
	})
	twentySix := strings.TrimSuffix(strings.Repeat("5,", 26), ",")
	for name, vars := range map[string]map[string]string{
		"a channel without peers": {EnvSyncChannel: "111"},
		"peers without a channel": {EnvSyncPeers: "222"},
		"a channel of zero":       {EnvSyncChannel: "0", EnvSyncPeers: "222"},
		"a channel that's a name": {EnvSyncChannel: "#sync", EnvSyncPeers: "222"},
		"an empty peer":           {EnvSyncChannel: "111", EnvSyncPeers: "222,,333"},
		"a peer of zero":          {EnvSyncChannel: "111", EnvSyncPeers: "0"},
		"a peer too big to store": {EnvSyncChannel: "111", EnvSyncPeers: "18446744073709551615"},
		"26 peers":                {EnvSyncChannel: "111", EnvSyncPeers: twentySix},
		"act that's a number":     {EnvSyncAct: "1"},
		"act that's yes":          {EnvSyncAct: "yes"},
	} {
		t.Run("refuses "+name, func(t *testing.T) {
			if cfg, err := Load(env(with(vars))); err == nil {
				t.Errorf("loaded %v, want an error", cfg)
			}
		})
	}
}
func TestLoadSyncRoles(t *testing.T) {
	vars := map[string]string{EnvToken: testToken, EnvSyncChannel: "67890", EnvSyncPeers: "10"}
	cfg, err := Load(env(vars))
	if err != nil || cfg.SyncRoles != nil || cfg.SyncRoleGuild != 0 {
		t.Fatalf("handshake defaults: %+v, %v", cfg, err)
	}
	vars[EnvSyncRoleGuild] = "12345"
	if _, err := Load(env(vars)); err == nil {
		t.Fatal("accepted scope without roles")
	}
	vars[EnvSyncRoles] = "video"
	cfg, err = Load(env(vars))
	if err != nil || cfg.SyncRoleGuild != 12345 || !reflect.DeepEqual(cfg.SyncRoles, []string{"video"}) {
		t.Fatalf("handshake config: %+v, %v", cfg, err)
	}
	if !reflect.DeepEqual(cfg.SyncRolePeers, []snowflake.ID{10}) {
		t.Fatalf("role peers = %v", cfg.SyncRolePeers)
	}
	vars[EnvSyncRolePeers] = "89,90"
	cfg, err = Load(env(vars))
	if err != nil || !reflect.DeepEqual(cfg.SyncPeers, []snowflake.ID{10}) || !reflect.DeepEqual(cfg.SyncRolePeers, []snowflake.ID{89, 90}) {
		t.Fatalf("role-only peers changed the state sync peer list: %+v (%v)", cfg, err)
	}
	vars[EnvSyncRolePeers] = "nope"
	if _, err := Load(env(vars)); err == nil {
		t.Fatal("accepted invalid role peers")
	}
	delete(vars, EnvSyncRolePeers)
	vars[EnvSyncRoles] = "none"
	cfg, err = Load(env(vars))
	if err != nil || cfg.SyncRoles == nil || len(cfg.SyncRoles) != 0 {
		t.Fatalf("observer config: %+v, %v", cfg, err)
	}
	vars[EnvSyncRoleGuild] = "0"
	if _, err := Load(env(vars)); err == nil {
		t.Fatal("accepted invalid guild")
	}
	vars[EnvSyncRoleGuild] = "12345"
	delete(vars, EnvSyncChannel)
	delete(vars, EnvSyncPeers)
	if _, err := Load(env(vars)); err == nil {
		t.Fatal("accepted handshake without sync transport")
	}
}
