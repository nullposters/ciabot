package bot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"

	"github.com/nullposters/ciabot/impl/go/internal/store"
)

type rosterReply func(snowflake.ID) ([]discord.Member, error)

func (reply rosterReply) GetMembers(_ snowflake.ID, _ int, after snowflake.ID, _ ...rest.RequestOpt) ([]discord.Member, error) {
	return reply(after)
}

func TestDossierRoster(t *testing.T) {
	now := time.Now()
	earlier := now.Add(-time.Hour)
	later := now.Add(time.Minute)
	page := make([]discord.Member, dossierRosterPage)
	for i := range page {
		page[i] = discord.Member{User: discord.User{ID: snowflake.ID(dossierRosterPage - i)}, JoinedAt: &earlier}
	}
	page[5].Pending = true
	page[30].User.Bot = true
	page[42].JoinedAt = &later
	restFailure := errors.New("page unavailable")
	list := func(fail bool) rosterReply {
		return func(after snowflake.ID) ([]discord.Member, error) {
			switch after {
			case 0:
				return slices.Clone(page), nil
			case dossierRosterPage:
				if fail {
					return nil, restFailure
				}
				return []discord.Member{{User: discord.User{ID: dossierRosterPage + 2}, JoinedAt: &earlier}}, nil
			default:
				t.Errorf("unexpected cursor %d", after)
				return nil, errors.New("unexpected cursor")
			}
		}
	}
	roster, err := dossierRoster(t.Context(), list(false), 12, now, store.Settings{})
	if err != nil || len(roster) != len(page)-2 {
		t.Fatalf("roster len = %d, err = %v", len(roster), err)
	}
	if slices.Contains(roster, page[5].User.ID) || slices.Contains(roster, page[30].User.ID) ||
		slices.Contains(roster, page[42].User.ID) || !slices.Contains(roster, dossierRosterPage+2) {
		t.Fatal("snapshot included ineligible members or omitted final page")
	}
	roster, err = dossierRoster(t.Context(), list(true), 12, now, store.Settings{})
	if roster != nil || !errors.Is(err, restFailure) {
		t.Fatalf("failed snapshot returned %d members, err = %v", len(roster), err)
	}
}

type dossierVisibilityFixture struct {
	guild    *discord.RestGuild
	channels []discord.GuildChannel
}

func (f dossierVisibilityFixture) GetGuild(_ snowflake.ID, _ bool, _ ...rest.RequestOpt) (*discord.RestGuild, error) {
	return f.guild, nil
}

func (f dossierVisibilityFixture) GetGuildChannels(_ snowflake.ID, _ ...rest.RequestOpt) ([]discord.GuildChannel, error) {
	return f.channels, nil
}

func TestVisibleDossierChannels(t *testing.T) {
	const guild snowflake.ID = 100
	const reader snowflake.ID = 42
	makeChannel := func(id int, nsfw bool, deny discord.Permissions) discord.GuildTextChannel {
		t.Helper()
		raw := fmt.Sprintf(`{"type":0,"id":"%d","guild_id":"%d","nsfw":%t,"permission_overwrites":[{"type":0,"id":"%d","deny":"%d"}]}`,
			id, guild, nsfw, guild, deny)
		var channel discord.GuildTextChannel
		if err := json.Unmarshal([]byte(raw), &channel); err != nil {
			t.Fatal(err)
		}
		return channel
	}
	fixture := dossierVisibilityFixture{
		guild: &discord.RestGuild{
			Guild: discord.Guild{ID: guild, OwnerID: 9},
			Roles: []discord.Role{{ID: guild, Permissions: discord.PermissionViewChannel | discord.PermissionReadMessageHistory | discord.PermissionSendMessages}},
		},
		channels: []discord.GuildChannel{
			makeChannel(10, false, 0),
			makeChannel(11, false, discord.PermissionViewChannel),
			makeChannel(12, false, discord.PermissionSendMessages),
			makeChannel(13, true, 0),
			makeChannel(14, false, discord.PermissionReadMessageHistory),
			makeChannel(15, false, 0), // Outside collection.
		},
	}
	for _, tc := range []struct {
		share           bool
		source          snowflake.ID
		requested, want []snowflake.ID
	}{
		{source: 10, requested: []snowflake.ID{10, 11, 12, 13, 14}, want: []snowflake.ID{10, 12}},
		{source: 13, requested: []snowflake.ID{10, 13}, want: []snowflake.ID{10, 13}},
		{share: true, source: 10, requested: []snowflake.ID{10}, want: []snowflake.ID{10}},
		{share: true, source: 12, requested: []snowflake.ID{12}},
	} {
		member := discord.Member{User: discord.User{ID: reader}}
		got, err := visibleDossierChannels(context.Background(), fixture, guild, tc.source, member, tc.requested, tc.share)
		if err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("share %v and requested %v = %v, %v; want %v", tc.share, tc.requested, got, err, tc.want)
		}
	}
}

func TestDossierRenderFiltersTopics(t *testing.T) {
	now := time.Now()
	summary := store.DossierSummary{
		Messages: 22, Scored: 10, Redactions: 1,
		Topics:   map[string]int{"current": 3, "removed": 6, "one-off": 1},
		Channels: map[snowflake.ID]int{10: 22},
		Replies:  map[snowflake.ID]int{51: 2},
	}
	summary.Hours[23] = 12
	summary.Hours[0] = 10
	body := renderDossier("**example**", 12345, summary,
		[]store.DossierTopic{{Name: "current"}, {Name: "one-off"}}, now)
	for _, want := range []string{"FILE #2345", `\*\*EXAMPLE\*\*`, "current 30%", "22 messages", "<#10> 100%", "<@51> (2)", "**Assessment:**"} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q in %q", want, body)
		}
	}
	for _, absent := range []string{"removed", "one-off"} {
		if strings.Contains(body, absent) {
			t.Errorf("showed %q in %q", absent, body)
		}
	}
}
