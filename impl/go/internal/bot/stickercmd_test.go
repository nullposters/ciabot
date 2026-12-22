package bot

import (
	"errors"
	"reflect"
	"testing"

	"github.com/disgoorg/disgo/discord"

	"github.com/nullposters/ciabot/impl/go/internal/store"
)

func TestChangeSticker(t *testing.T) {
	stickers := []discord.Sticker{{ID: 70, Name: "Caught"}, {ID: 71, Name: "nice_try"}}
	picked := func(s *store.Settings) {
		s.TrackingSticker, s.TrackingStickerChance, s.TrackingStickerCooldown = 70, 50, 3600
	}
	tests := []struct {
		name     string
		before   func(*store.Settings)
		o        stickerOptions
		sticker  int
		chance   int
		cooldown int
		msg      string
		refused  bool
	}{
		{"by name, any case", nil, stickerOptions{Sticker: ptr(" cAUGHT ")}, 70, 100, 0,
			"Links with tracking junk get the sticker **Caught**, 100% of the time, with no cooldown.", false},
		{"by ID, the rest kept", picked, stickerOptions{Sticker: ptr("71")}, 71, 50, 3600,
			"Links with tracking junk get the sticker **nice\\_try**, 50% of the time, with a 1h cooldown per person.", false},
		{"chance and cooldown only", picked, stickerOptions{Chance: ptr(10), Cooldown: ptr("off")}, 70, 10, 0,
			"Links with tracking junk get the sticker **Caught**, 10% of the time, with no cooldown.", false},
		{"rate without a sticker", nil, stickerOptions{Cooldown: ptr("7d")}, 0, 100, 604800,
			"Saved, but no tracking sticker is picked yet. Once one is, it's sent 100% of the time, with a 1w cooldown per person.", false},
		{"no options turn it off", picked, stickerOptions{}, 0, 50, 3600, "No more tracking sticker.", false},
		{"another server's sticker", picked, stickerOptions{Sticker: ptr("99")}, 70, 50, 3600, "", true},
		{"cooldown over 7 days", picked, stickerOptions{Cooldown: ptr("8d")}, 70, 50, 3600, "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := store.DefaultSettings()
			if tt.before != nil {
				tt.before(&s)
			}
			msg, err := changeSticker(tt.o, stickers)(&s)
			if tt.refused {
				if !errors.As(err, new(userError)) {
					t.Fatalf("got %q, %v; want it refused", msg, err)
				}
				return
			}
			if err != nil || msg != tt.msg {
				t.Errorf("reply %q, %v; want %q", msg, err, tt.msg)
			}
			if int(s.TrackingSticker) != tt.sticker || s.TrackingStickerChance != tt.chance || s.TrackingStickerCooldown != tt.cooldown {
				t.Errorf("saved %d, %d, %d; want %d, %d, %d", s.TrackingSticker, s.TrackingStickerChance, s.TrackingStickerCooldown, tt.sticker, tt.chance, tt.cooldown)
			}
		})
	}
}

func TestStickerChoices(t *testing.T) {
	got := stickerChoices([]discord.Sticker{{ID: 70, Name: "Caught"}, {ID: 71, Name: "nice_try"}}, " CAU")
	if want := []discord.AutocompleteChoice{discord.AutocompleteChoiceString{Name: "Caught", Value: "70"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("choices = %+v, want Caught", got)
	}
	if got := stickerChoices(make([]discord.Sticker, 60), ""); len(got) != maxAutocompleteChoices {
		t.Errorf("%d choices, want %d", len(got), maxAutocompleteChoices)
	}
}

func TestSetEmbedsMode(t *testing.T) {
	s := store.DefaultSettings()
	msg, err := setChange(setOptions{EmbedsMode: ptr(store.EmbedsReply)})(&s)
	if err != nil || msg != "Saved.\nEmbeds mode: replace → reply" || s.EmbedsMode != store.EmbedsReply {
		t.Errorf("reply %q, %v, mode %s", msg, err, s.EmbedsMode)
	}
}
