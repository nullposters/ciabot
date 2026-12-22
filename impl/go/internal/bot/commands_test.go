package bot

import (
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/gateway"

	"github.com/nullposters/ciabot/impl/go/internal/config"
	"github.com/nullposters/ciabot/impl/go/internal/store"
)

func TestIntents(t *testing.T) {
	want := []gateway.Intents{gateway.IntentGuilds, gateway.IntentGuildMessages, gateway.IntentMessageContent}
	if !slices.Equal(Intents, want) {
		t.Fatalf("Intents = %v, want %v", Intents, want)
	}
}

// Without dossiers their commands aren't registered or handled.
func TestDossierCommandsFollowMode(t *testing.T) {
	slash := int(discord.ApplicationCommandTypeSlash)
	for _, mode := range []string{config.DossiersRoster, config.DossiersEnlist, ""} {
		r := router(nil, slog.New(slog.DiscardHandler), mode, nil, nil, "")
		for path, modes := range map[string][]string{
			"/cia/dossier/view":                {config.DossiersRoster, config.DossiersEnlist},
			"/cia/dossier/enlist":              {config.DossiersEnlist},
			"/cia/dossier/forget":              {config.DossiersEnlist},
			"/cia-admin/dossier/activate":      {config.DossiersRoster},
			"/cia-admin/dossiers/add-interest": {config.DossiersEnlist},
			"/cia-admin/dossiers/channels":     {config.DossiersEnlist},
		} {
			if got, want := r.Match(path, discord.InteractionTypeApplicationCommand, slash), slices.Contains(modes, mode); got != want {
				t.Errorf("dossiers %q: %s handled = %t, want %t", mode, path, got, want)
			}
		}
		var groups []string
		hasSet := false
		for _, c := range Commands(mode) {
			for _, o := range c.(discord.SlashCommandCreate).Options {
				if group, ok := o.(discord.ApplicationCommandOptionSubCommandGroup); ok && strings.HasPrefix(group.Name, "dossier") {
					groups = append(groups, group.Name)
				}
				if set, ok := o.(discord.ApplicationCommandOptionSubCommand); ok && set.Name == "set" {
					hasSet = slices.ContainsFunc(set.Options, func(o discord.ApplicationCommandOption) bool { return o.OptionName() == "dossiers" })
				}
			}
		}
		want := map[string][]string{config.DossiersRoster: {"dossier", "dossier"}, config.DossiersEnlist: {"dossier", "dossiers"}}[mode]
		if !slices.Equal(groups, want) || hasSet != (mode == config.DossiersEnlist) {
			t.Errorf("dossiers %q: groups %q, set has dossiers = %t, want groups %q", mode, groups, hasSet, want)
		}
		if !r.Match("/cia/status", discord.InteractionTypeApplicationCommand, slash) {
			t.Errorf("dossiers %q: /cia/status isn't handled", mode)
		}
	}
}

func TestCommands(t *testing.T) {
	cmds := Commands(config.DossiersRoster)
	var names []string
	for _, c := range cmds {
		names = append(names, c.CommandName())
	}
	if !slices.Equal(names, []string{"cia", "cia-admin"}) {
		t.Fatalf("commands = %v, want [cia cia-admin]", names)
	}
	cia, ok := cmds[0].(discord.SlashCommandCreate)
	if !ok {
		t.Fatalf("command is %T, want discord.SlashCommandCreate", cmds[0])
	}
	if cia.Name != "cia" {
		t.Errorf("Name = %q, want %q", cia.Name, "cia")
	}
	if !slices.Equal(cia.Contexts, []discord.InteractionContextType{discord.InteractionContextTypeGuild}) {
		t.Errorf("Contexts = %v, want guild only", cia.Contexts)
	}

	var subs []string
	for _, opt := range cia.Options {
		switch option := opt.(type) {
		case discord.ApplicationCommandOptionSubCommand:
			subs = append(subs, option.Name)
		case discord.ApplicationCommandOptionSubCommandGroup:
			for _, sub := range option.Options {
				subs = append(subs, option.Name+"/"+sub.Name)
			}
		default:
			t.Fatalf("option %v is %T, want a subcommand or group", opt, opt)
		}
	}
	if !slices.Equal(subs, []string{"status", "leaderboard", "raads/set", "raads/view", "raads/forget", "raads/take", "raads/leaderboard", "dossier/view"}) {
		t.Errorf("subcommands = %v", subs)
	}
	// /cia is for everyone: no default_member_permissions.
	if !cia.DefaultMemberPermissions.IsZero() {
		t.Errorf("DefaultMemberPermissions = %v, want unset", cia.DefaultMemberPermissions)
	}
}

func TestStatusMessage(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	withWords := store.DefaultSettings()
	withWords.Words = []store.Word{{Text: "bomb"}, {Text: "js", Mode: store.MatchSubstring}}
	withWords.BypassPrefix = ""
	withWords.EmbedsEnabled = false
	withWords.EmbedFixes = withWords.EmbedFixes[:1]

	off := store.DefaultSettings()
	off.Enabled = false
	off.PausedForever = true // off wins over paused

	pausedForever := store.DefaultSettings()
	pausedForever.PausedForever = true

	pausedUntil := store.DefaultSettings()
	pausedUntil.PausedUntil = now.Add(2 * time.Hour)

	pauseOver := store.DefaultSettings()
	pauseOver.PausedUntil = now.Add(-time.Minute)

	tests := []struct {
		name    string
		s       store.Settings
		tallies int
		want    string // full content, or a prefix when wantPrefix
		prefix  bool
	}{
		{name: "defaults", s: store.DefaultSettings(), tallies: 1, want: "**Redaction:** watching\n" +
			"**Chances:** 20% for the first trigger word, +15 per extra word, at most 90%\n" +
			"**Trigger words:** 0 · **Styles:** 15 · **Tallies:** 1\n" +
			"**Bypass:** messages starting with \">>\"\n" +
			"**Random redaction:** 0.5% of messages; 8% per word\n" +
			"**Tallies:** on · **Reactions to people:** on\n" +
			"**Embed fixes:** 6 sites, on (replace)"},
		{name: "words and no bypass", s: withWords, tallies: 3, want: "**Redaction:** watching\n" +
			"**Chances:** 20% for the first trigger word, +15 per extra word, at most 90%\n" +
			"**Trigger words:** 2 · **Styles:** 15 · **Tallies:** 3\n" +
			"**Bypass:** off\n" +
			"**Random redaction:** 0.5% of messages; 8% per word\n" +
			"**Tallies:** on · **Reactions to people:** on\n" +
			"**Embed fixes:** 1 site, off"},
		{name: "disabled", s: off, want: "**Redaction:** off\n", prefix: true},
		{name: "paused forever", s: pausedForever, want: "**Redaction:** paused until resumed\n", prefix: true},
		{name: "paused until", s: pausedUntil, want: fmt.Sprintf("**Redaction:** paused until <t:%d:f>\n", now.Add(2*time.Hour).Unix()), prefix: true},
		{name: "pause over", s: pauseOver, want: "**Redaction:** watching\n", prefix: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := statusMessage(tt.s, tt.tallies, now)
			if tt.prefix && !strings.HasPrefix(got.Content, tt.want) || !tt.prefix && got.Content != tt.want {
				t.Errorf("Content =\n%s\nwant (prefix=%v)\n%s", got.Content, tt.prefix, tt.want)
			}
			if got.Flags != discord.MessageFlagEphemeral {
				t.Errorf("Flags = %v, want ephemeral", got.Flags)
			}
			if got.AllowedMentions == nil || !reflect.DeepEqual(got.AllowedMentions, noMentions()) {
				t.Errorf("AllowedMentions = %+v, want none", got.AllowedMentions)
			}
		})
	}
}

func TestErrorMessageIsEphemeral(t *testing.T) {
	got := errorMessage()
	if got.Content == "" || got.Flags != discord.MessageFlagEphemeral {
		t.Errorf("errorMessage() = %+v, want ephemeral text", got)
	}
}

func TestRouterHandlesStatus(t *testing.T) {
	r := router(nil, slog.New(slog.DiscardHandler), config.DossiersRoster, nil, nil, "")
	slash := int(discord.ApplicationCommandTypeSlash)
	if !r.Match("/cia/status", discord.InteractionTypeApplicationCommand, slash) {
		t.Error("router has no handler for /cia/status")
	}
	if r.Match("/cia/nope", discord.InteractionTypeApplicationCommand, slash) {
		t.Error("router matched an unknown subcommand")
	}
}
