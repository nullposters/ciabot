package bot

import (
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/handler"

	"github.com/nullposters/ciabot/impl/go/internal/store"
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
func router(st *store.Store, log *slog.Logger) *handler.Mux {
	r := handler.New()
	r.Route("/cia", func(r handler.Router) {
		r.Command("/status", statusHandler(st, log))
	})
	return r
}

// errorMessage is the short reply users see when something fails; details go to the log.
func errorMessage() discord.MessageCreate {
	return discord.MessageCreate{
		Content: "The agency had a problem with that. Try again later.",
		Flags:   discord.MessageFlagEphemeral,
	}
}

func statusHandler(st *store.Store, log *slog.Logger) handler.CommandHandler {
	return func(e *handler.CommandEvent) error {
		guildID := e.GuildID()
		if guildID == nil {
			return e.CreateMessage(errorMessage())
		}
		settings, err := st.Settings(e.Ctx, *guildID)
		if err != nil {
			log.Error("/cia status: load settings", slog.String("guild_id", guildID.String()), slog.Any("err", err))
			return e.CreateMessage(errorMessage())
		}
		tallies, err := st.Tallies(e.Ctx, *guildID)
		if err != nil {
			log.Error("/cia status: load tallies", slog.String("guild_id", guildID.String()), slog.Any("err", err))
			return e.CreateMessage(errorMessage())
		}
		return e.CreateMessage(statusMessage(settings, len(tallies), time.Now()))
	}
}

// statusMessage is the /cia status reply for a server's settings at now.
func statusMessage(s store.Settings, tallies int, now time.Time) discord.MessageCreate {
	var state string
	switch {
	case !s.Enabled:
		state = "off"
	case s.PausedForever:
		state = "paused until resumed"
	case s.Paused(now):
		state = fmt.Sprintf("paused until <t:%d:f>", s.PausedUntil.Unix())
	default:
		state = "watching"
	}
	bypass := "off"
	if s.BypassPrefix != "" {
		bypass = fmt.Sprintf("messages starting with %q", s.BypassPrefix)
	}

	var b strings.Builder
	fmt.Fprintf(&b, "**Redaction:** %s\n", state)
	fmt.Fprintf(&b, "**Chances:** %d%% for the first trigger word, +%d per extra word, at most %d%%\n",
		s.BaseChance, s.Escalation, s.MaxChance)
	fmt.Fprintf(&b, "**Trigger words:** %d · **Styles:** %d · **Tallies:** %d\n", len(s.Words), len(s.Styles), tallies)
	fmt.Fprintf(&b, "**Bypass:** %s", bypass)
	return discord.MessageCreate{
		Content: b.String(),
		Flags:   discord.MessageFlagEphemeral,
		// Settings text is mod-controlled; never let it ping anyone.
		AllowedMentions: &discord.AllowedMentions{},
	}
}
