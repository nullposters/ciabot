package bot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/handler"
	"github.com/disgoorg/snowflake/v2"

	"github.com/nullposters/ciabot/impl/go/internal/store"
)

// /cia raads (spec section 12): each person can save one self-reported RAADS-R total per server.
// The bot says nothing about what a score means. Everyone in the server can see the scores on the
// leaderboard, but they stay out of logs, and every reply is ephemeral.

// raadsBoardSize is how many people the leaderboard shows (spec section 12.1).
const raadsBoardSize = 10

const noRaadsReply = "No RAADS-R score saved in this server."

type raadsCommands struct {
	st  *store.Store
	log *slog.Logger
	// link is where people can take the RAADS-R (config.Config.RaadsURL), or empty.
	link string
}

func raadsOptions() discord.ApplicationCommandOptionSubCommandGroup {
	return discord.ApplicationCommandOptionSubCommandGroup{
		Name: "raads", Description: "Your RAADS-R score, and this server's leaderboard",
		Options: []discord.ApplicationCommandOptionSubCommand{
			{Name: "set", Description: "Save your RAADS-R score; anyone in this server can see it on the leaderboard",
				Options: []discord.ApplicationCommandOption{discord.ApplicationCommandOptionInt{
					Name: "score", Description: "Your RAADS-R total, from 0 to 240", Required: true,
					MinValue: ptr(0), MaxValue: ptr(store.MaxRaadsScore),
				}}},
			{Name: "view", Description: "Show your saved RAADS-R score, only to you"},
			{Name: "forget", Description: "Delete your RAADS-R score in this server"},
			{Name: "take", Description: "Get a link to a page where you can take the RAADS-R"},
			{Name: "leaderboard", Description: "Show this server's top 10 RAADS-R scores, only to you"},
		},
	}
}

func (c raadsCommands) routes(r handler.Router) {
	for _, sub := range raadsOptions().Options {
		r.Command("/"+sub.Name, func(e *handler.CommandEvent) error {
			guildID := e.GuildID()
			if guildID == nil {
				return e.CreateMessage(errorMessage())
			}
			score, _ := e.SlashCommandInteractionData().Option("score")
			return e.CreateMessage(c.answer(e.Ctx, *guildID, e.User().ID, sub.Name, score.Value))
		})
	}
}

// answer runs one of the commands for the person who used it and returns the reply. score is
// set's option as Discord sent it.
func (c raadsCommands) answer(ctx context.Context, guildID, userID snowflake.ID, command string, score json.RawMessage) discord.MessageCreate {
	text, err := c.run(ctx, guildID, userID, command, score)
	if err != nil {
		return failureReply(c.log, userCmd+" raads "+command, guildID.String(), err)
	}
	return reply(text)
}

func (c raadsCommands) run(ctx context.Context, guildID, userID snowflake.ID, command string, score json.RawMessage) (string, error) {
	switch command {
	case "set":
		// Discord already refuses anything else; this checks again.
		n, err := strconv.Atoi(string(score))
		if err != nil || n < 0 || n > store.MaxRaadsScore {
			return "", userErrorf("Enter a whole number from 0 to %d.", store.MaxRaadsScore)
		}
		if err := c.st.SetRaads(ctx, guildID, userID, n); err != nil {
			return "", err
		}
		return fmt.Sprintf("Saved your RAADS-R score: %d. Anyone in this server can see it with `"+userCmd+" raads leaderboard`.", n), nil
	case "view":
		n, err := c.st.Raads(ctx, guildID, userID)
		if errors.Is(err, store.ErrNotFound) {
			return noRaadsReply, nil
		}
		return fmt.Sprintf("Your RAADS-R score: %d.", n), err
	case "forget":
		err := c.st.DeleteRaads(ctx, guildID, userID)
		if errors.Is(err, store.ErrNotFound) {
			return noRaadsReply, nil
		}
		return "Deleted your RAADS-R score.", err
	case "take":
		if c.link == "" {
			return "This bot has no RAADS-R link set up.", nil
		}
		return fmt.Sprintf("Take the RAADS-R at <%s>, then save your total with `"+userCmd+" raads set`.", c.link), nil
	case "leaderboard":
		board, err := c.st.RaadsLeaderboard(ctx, guildID, raadsBoardSize)
		if err != nil {
			return "", err
		}
		if len(board) == 0 {
			return "Nobody has saved a RAADS-R score in this server yet.", nil
		}
		lines := []string{"RAADS-R leaderboard"}
		for i, r := range board {
			lines = append(lines, fmt.Sprintf("%d. <@%s> — %d", i+1, r.UserID, r.Score))
		}
		return strings.Join(lines, "\n"), nil
	}
	return "", fmt.Errorf("unknown command %q", command)
}
