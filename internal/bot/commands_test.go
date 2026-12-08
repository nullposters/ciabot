package bot

import (
	"slices"
	"testing"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/gateway"
)

func TestIntents(t *testing.T) {
	want := []gateway.Intents{gateway.IntentGuilds, gateway.IntentGuildMessages, gateway.IntentMessageContent}
	if !slices.Equal(Intents, want) {
		t.Fatalf("Intents = %v, want %v", Intents, want)
	}
}

func TestCommands(t *testing.T) {
	cmds := Commands()
	if len(cmds) != 1 {
		t.Fatalf("got %d commands, want 1", len(cmds))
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
		sub, ok := opt.(discord.ApplicationCommandOptionSubCommand)
		if !ok {
			t.Fatalf("option %v is %T, want a subcommand", opt, opt)
		}
		subs = append(subs, sub.Name)
	}
	if !slices.Equal(subs, []string{"status"}) {
		t.Errorf("subcommands = %v, want [status]", subs)
	}
}

func TestStatusMessage(t *testing.T) {
	got := statusMessage()
	if got.Content == "" {
		t.Error("status reply is empty")
	}
	if got.Flags != discord.MessageFlagEphemeral {
		t.Errorf("Flags = %v, want ephemeral", got.Flags)
	}
}

func TestRouterHandlesStatus(t *testing.T) {
	r := router()
	slash := int(discord.ApplicationCommandTypeSlash)
	if !r.Match("/cia/status", discord.InteractionTypeApplicationCommand, slash) {
		t.Error("router has no handler for /cia/status")
	}
	if r.Match("/cia/nope", discord.InteractionTypeApplicationCommand, slash) {
		t.Error("router matched an unknown subcommand")
	}
}
