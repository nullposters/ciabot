package bot

import (
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/handler"

	"github.com/nullposters/ciabot/impl/go/internal/config"
	"github.com/nullposters/ciabot/impl/go/internal/store"
)

// slashCommand is one top-level application command: its definition and the
// routes that handle its subcommands. Discord sets permissions per top-level
// command, so commands for anyone and mod-only commands are separate entries.
type slashCommand struct {
	create discord.SlashCommandCreate
	// routes registers the handlers under "/<name>".
	routes func(r handler.Router)
}

// with is the command with one more option and its routes.
func (c slashCommand) with(option discord.ApplicationCommandOption, routes func(handler.Router)) slashCommand {
	base := c.routes
	c.create.Options = append(c.create.Options, option)
	c.routes = func(r handler.Router) {
		base(r)
		routes(r)
	}
	return c
}

// withSetOption is the /cia-admin command with one more option on its set subcommand.
func (c slashCommand) withSetOption(option discord.ApplicationCommandOption) slashCommand {
	for i, o := range c.create.Options {
		if set, ok := o.(discord.ApplicationCommandOptionSubCommand); ok && set.Name == "set" {
			set.Options = append(set.Options, option)
			c.create.Options[i] = set
		}
	}
	return c
}

// commandSet is every command the bot serves. A new feature adds its commands
// here. st and log may be nil when only the definitions are needed.
// synced is the server sync is running in, if any; nil when sync isn't set up. raadsURL is
// config.Config.RaadsURL.
func commandSet(st *store.Store, log *slog.Logger, dossiers string, synced *syncedGuild, model *topicModel, raadsURL string) []slashCommand {
	raads := raadsCommands{st: st, log: log, link: raadsURL}
	cia := ciaCommand(st, log, dossiers, model).with(raadsOptions(), func(r handler.Router) { r.Route("/raads", raads.routes) })
	admin := adminCommand(st, log, dossiers, synced, model)
	switch dossiers {
	case config.DossiersRoster:
		d := &dossierCommands{st: st, log: log, admins: newGuildSlots(1)}
		cia = cia.with(dossierViewOptions(), func(r handler.Router) { r.Command("/dossier/view", d.view) })
		admin = admin.with(dossierAdminOptions(), func(r handler.Router) { r.Route("/dossier", d.adminRoutes) })
	case config.DossiersEnlist:
		d := &enlistCommands{st: st, log: log, model: model, now: time.Now}
		cia = cia.with(enlistOptions(), func(r handler.Router) { r.Route("/dossier", d.routes) })
		admin = admin.with(enlistAdminOptions(), func(r handler.Router) {
			r.Route("/dossiers", newAdmin(st, log, dossiers).enlistRoutes)
		}).withSetOption(discord.ApplicationCommandOptionBool{Name: "dossiers", Description: "Switch dossiers on or off (off keeps the files)"})
	}
	return []slashCommand{cia, admin}
}

// Commands is every application command the bot registers, with the commands of its kind of
// dossiers (config.Config.Dossiers).
func Commands(dossiers string) []discord.ApplicationCommandCreate {
	set := commandSet(nil, nil, dossiers, nil, nil, "")
	cmds := make([]discord.ApplicationCommandCreate, len(set))
	for i, c := range set {
		cmds[i] = c.create
	}
	return cmds
}

// router maps slash command paths to their handlers.
func router(st *store.Store, log *slog.Logger, dossiers string, synced *syncedGuild, model *topicModel, raadsURL string) *handler.Mux {
	r := handler.New()
	for _, c := range commandSet(st, log, dossiers, synced, model, raadsURL) {
		r.Route("/"+c.create.Name, c.routes)
	}
	return r
}

// guildOnly limits a command to servers: settings are per server, there is
// nothing to do in DMs.
var guildOnly = []discord.InteractionContextType{discord.InteractionContextTypeGuild}

func ciaCommand(st *store.Store, log *slog.Logger, dossiers string, model *topicModel) slashCommand {
	return slashCommand{
		create: discord.SlashCommandCreate{
			Name:        userCommandName,
			Description: "Agency business",
			Contexts:    guildOnly,
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionSubCommand{
					Name:        "status",
					Description: "Show what the agency is up to in this server",
				},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "leaderboard",
					Description: "Show a tally's leaderboard",
					Options:     []discord.ApplicationCommandOption{tallyOption("The tally to show")},
				},
			},
		},
		routes: func(r handler.Router) {
			r.Command("/status", statusHandler(st, log, dossiers, model))
			r.Command("/leaderboard", leaderboardHandler(st, log))
			r.Autocomplete("/leaderboard", tallyAutocomplete(st, log))
		},
	}
}

// reply is an ephemeral message that never pings anyone. Command replies show
// mod-controlled text (words, styles, prefixes), so mentions are always off.
func reply(content string) discord.MessageCreate {
	return discord.MessageCreate{
		Content:         content,
		Flags:           discord.MessageFlagEphemeral,
		AllowedMentions: noMentions(),
	}
}

// errorMessage is the short reply users see when something fails; details go to the log.
func errorMessage() discord.MessageCreate {
	return reply("The agency had a problem with that. Try again later.")
}

// userError is a problem with what the user asked for. Its text is shown to
// them as is; every other error is logged and replaced by errorMessage.
type userError struct{ msg string }

func (e userError) Error() string { return e.msg }

// userErrorf builds a userError.
func userErrorf(format string, args ...any) error {
	return userError{msg: fmt.Sprintf(format, args...)}
}

// failureReply turns err into the reply for the user. A userError is shown as
// is; anything else is logged (what names the command) and hidden behind
// errorMessage.
func failureReply(log *slog.Logger, what, guildID string, err error) discord.MessageCreate {
	var ue userError
	if errors.As(err, &ue) {
		return reply(ue.msg)
	}
	if log != nil {
		log.Error(what, slog.String("guild_id", guildID), slog.Any("err", err))
	}
	return errorMessage()
}

func statusHandler(st *store.Store, log *slog.Logger, dossiers string, model *topicModel) handler.CommandHandler {
	return func(e *handler.CommandEvent) error {
		guildID := e.GuildID()
		if guildID == nil {
			return e.CreateMessage(errorMessage())
		}
		settings, err := st.Settings(e.Ctx, *guildID)
		if err != nil {
			log.Error(userCmd+" status: load settings", slog.String("guild_id", guildID.String()), slog.Any("err", err))
			return e.CreateMessage(errorMessage())
		}
		tallies, err := st.Tallies(e.Ctx, *guildID)
		if err != nil {
			log.Error(userCmd+" status: load tallies", slog.String("guild_id", guildID.String()), slog.Any("err", err))
			return e.CreateMessage(errorMessage())
		}
		msg := statusMessage(settings, len(tallies), time.Now())
		if dossiers == config.DossiersEnlist {
			enlisted, err := st.EnlistedCount(e.Ctx, *guildID)
			if err != nil {
				return e.CreateMessage(failureReply(log, userCmd+" status: count dossiers", guildID.String(), err))
			}
			msg.Content += fmt.Sprintf("\n**Dossiers:** %s, %d enlisted", onOffText(settings.DossiersEnabled), enlisted)
		}
		if model != nil || settings.RandomMode == "keywords" {
			msg.Content += "\n**Topic model:** " + model.state(e.Ctx)
		}
		return e.CreateMessage(msg)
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
	fmt.Fprintf(&b, "**Bypass:** %s\n", bypass)
	fmt.Fprintf(&b, "**Random redaction:** %g%% of messages; %g%% per word\n", float64(s.RandomChance)/100, float64(s.RandomWordChance)/100)
	fmt.Fprintf(&b, "**Tallies:** %s · **Reactions to people:** %s\n", onOffText(s.TalliesEnabled), onOffText(s.ReactionsEnabled))
	fmt.Fprintf(&b, "**Embed fixes:** %s, %s", pluralCount(len(s.EmbedFixes), "site"), onOffText(s.EmbedsEnabled))
	if s.EmbedsEnabled {
		fmt.Fprintf(&b, " (%s)", s.EmbedsMode)
	}
	if s.TrackingSticker != 0 {
		fmt.Fprintf(&b, "\n**Tracking sticker:** %s", stickerRate(s))
	}
	return reply(b.String())
}
