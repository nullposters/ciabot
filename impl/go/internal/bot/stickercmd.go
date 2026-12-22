package bot

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/handler"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"

	"github.com/nullposters/ciabot/impl/go/internal/store"
)

// stickerListTimeout bounds listing a server's stickers: Discord waits 3 seconds for a reply.
const stickerListTimeout = 2 * time.Second

// stickerAPI lists a server's stickers. They come over REST, not from the cache: Discord only
// announces new ones to bots with an intent this one doesn't ask for.
type stickerAPI interface {
	GetStickers(guildID snowflake.ID, opts ...rest.RequestOpt) ([]discord.Sticker, error)
}

func guildStickers(ctx context.Context, api stickerAPI, guildID snowflake.ID) ([]discord.Sticker, error) {
	ctx, cancel := context.WithTimeout(ctx, stickerListTimeout)
	defer cancel()
	return api.GetStickers(guildID, rest.WithCtx(ctx))
}

// stickerCheck returns whether the server has a sticker, as of now.
func stickerCheck(ctx context.Context, api stickerAPI, guildID snowflake.ID) (func(snowflake.ID) bool, error) {
	stickers, err := guildStickers(ctx, api, guildID)
	if err != nil {
		return nil, err
	}
	return func(id snowflake.ID) bool {
		return slices.ContainsFunc(stickers, func(s discord.Sticker) bool { return s.ID == id })
	}, nil
}

// stickerOptions are the /cia-admin embeds sticker options; nil means not given.
type stickerOptions struct {
	Sticker  *string
	Chance   *int
	Cooldown *string
}

// changeSticker sets the tracking sticker, by ID or name, its chance and its cooldown (spec section
// 6.1). With no options it turns the sticker off.
func changeSticker(o stickerOptions, stickers []discord.Sticker) settingsChange {
	return func(s *store.Settings) (string, error) {
		if o == (stickerOptions{}) {
			s.TrackingSticker = 0
			return "No more tracking sticker.", nil
		}
		if o.Sticker != nil {
			given := strings.TrimSpace(*o.Sticker)
			i := slices.IndexFunc(stickers, func(t discord.Sticker) bool {
				return t.ID.String() == given || strings.EqualFold(t.Name, given)
			})
			if i < 0 {
				return "", userErrorf("This server has no sticker called %s.", escapeMarkdown(given))
			}
			s.TrackingSticker = stickers[i].ID
		}
		if o.Chance != nil {
			s.TrackingStickerChance = *o.Chance
		}
		if o.Cooldown != nil {
			d, err := parseCooldown(*o.Cooldown)
			if err != nil {
				return "", err
			}
			s.TrackingStickerCooldown = int(d / time.Second)
		}
		if s.TrackingSticker == 0 {
			return fmt.Sprintf("Saved, but no tracking sticker is picked yet. Once one is, it's sent %s.", stickerRate(*s)), nil
		}
		name := "`" + s.TrackingSticker.String() + "`"
		if i := slices.IndexFunc(stickers, func(t discord.Sticker) bool { return t.ID == s.TrackingSticker }); i >= 0 {
			name = "**" + escapeMarkdown(stickers[i].Name) + "**"
		}
		return fmt.Sprintf("Links with tracking junk get the sticker %s, %s.", name, stickerRate(*s)) + embedsOffNote(*s), nil
	}
}

// stickerRate is how often the tracking sticker goes out, like "50% of the time, with a 1h cooldown
// per person".
func stickerRate(s store.Settings) string {
	cooldown := "no cooldown"
	if s.TrackingStickerCooldown > 0 {
		cooldown = "a " + formatDuration(time.Duration(s.TrackingStickerCooldown)*time.Second) + " cooldown per person"
	}
	return fmt.Sprintf("%d%% of the time, with %s", s.TrackingStickerChance, cooldown)
}

func (a admin) embedsSticker(e *handler.CommandEvent) error {
	guildID := e.GuildID()
	if guildID == nil {
		return e.CreateMessage(errorMessage())
	}
	const what = "embeds sticker"
	d := e.SlashCommandInteractionData()
	var o stickerOptions
	if v, ok := d.OptString("sticker"); ok {
		o.Sticker = &v
	}
	if v, ok := d.OptInt("chance"); ok {
		o.Chance = &v
	}
	if v, ok := d.OptString("cooldown"); ok {
		o.Cooldown = &v
	}
	var stickers []discord.Sticker
	if o != (stickerOptions{}) {
		var err error
		// Without a sticker to look up, the list only gives the reply a name.
		if stickers, err = guildStickers(e.Ctx, e.Client().Rest, *guildID); err != nil && o.Sticker != nil {
			return e.CreateMessage(failureReply(a.log, "/cia-admin "+what, guildID.String(), safeErr(err)))
		}
	}
	return a.change(e, what, *guildID, changeSticker(o, stickers))
}

// stickerAutocomplete suggests the server's stickers whose name contains what was typed so far.
func stickerAutocomplete(log *slog.Logger) handler.AutocompleteHandler {
	return func(e *handler.AutocompleteEvent) error {
		guildID := e.GuildID()
		if guildID == nil {
			return e.AutocompleteResult(nil)
		}
		stickers, err := guildStickers(e.Ctx, e.Client().Rest, *guildID)
		if err != nil {
			log.Error("sticker autocomplete", slog.String("guild_id", guildID.String()), slog.Any("err", safeErr(err)))
			return e.AutocompleteResult(nil)
		}
		return e.AutocompleteResult(stickerChoices(stickers, e.Data.String("sticker")))
	}
}

// stickerChoices are the autocomplete choices for typed, at most maxAutocompleteChoices. A choice's
// value is the sticker's ID.
func stickerChoices(stickers []discord.Sticker, typed string) []discord.AutocompleteChoice {
	typed = strings.ToLower(strings.TrimSpace(typed))
	choices := []discord.AutocompleteChoice{}
	for _, s := range stickers {
		if len(choices) == maxAutocompleteChoices {
			break
		}
		if strings.Contains(strings.ToLower(s.Name), typed) {
			choices = append(choices, discord.AutocompleteChoiceString{Name: s.Name, Value: s.ID.String()})
		}
	}
	return choices
}
