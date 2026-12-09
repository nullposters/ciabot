package bot

import (
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/handler"
)

// Commands is every application command the bot registers.
func Commands() []discord.ApplicationCommandCreate {
	return []discord.ApplicationCommandCreate{
		discord.SlashCommandCreate{
			Name:        "cia",
			Description: "Agency business",
			// Server-only: settings are per server, there is nothing to do in DMs.
			Contexts: []discord.InteractionContextType{discord.InteractionContextTypeGuild},
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionSubCommand{
					Name:        "status",
					Description: "Show what the agency is up to in this server",
				},
			},
		},
	}
}

// router maps slash command paths to their handlers.
func router() *handler.Mux {
	r := handler.New()
	r.Route("/cia", func(r handler.Router) {
		r.Command("/status", handleStatus)
	})
	return r
}

// statusMessage is the /cia status reply. A stub until the store (#57) lands.
func statusMessage() discord.MessageCreate {
	return discord.MessageCreate{
		Content: "The agency is watching. Nothing to report yet: redaction and tallies aren't wired up.",
		Flags:   discord.MessageFlagEphemeral,
	}
}

func handleStatus(e *handler.CommandEvent) error {
	return e.CreateMessage(statusMessage())
}
