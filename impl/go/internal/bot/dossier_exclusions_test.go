package bot

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	disgobot "github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/handler"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"

	"github.com/nullposters/ciabot/impl/go/internal/store"
)

// excludeFromDossiers leaves user 50 and everyone with role 60 out of dossiers, and user 51 only out
// of tallies.
func excludeFromDossiers(t *testing.T, st *store.Store, guild snowflake.ID) store.Settings {
	t.Helper()
	s, err := st.UpdateSettings(t.Context(), guild, func(s *store.Settings) error {
		s.Exclusions = []store.Exclusion{
			{User: 50, Features: []store.Feature{store.FeatureDossiers}},
			{Role: 60, Features: []store.Feature{store.FeatureDossiers}},
			{User: 51, Features: []store.Feature{store.FeatureTallies}},
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestDossierRosterLeavesOutExcludedMembers(t *testing.T) {
	st := openTestStore(t)
	settings := excludeFromDossiers(t, st, 1)
	now := time.Now()
	joined := now.Add(-time.Hour)
	api := rosterReply(func(snowflake.ID) ([]discord.Member, error) {
		return []discord.Member{
			{User: discord.User{ID: 50}, JoinedAt: &joined},
			{User: discord.User{ID: 51}, JoinedAt: &joined},
			{User: discord.User{ID: 52}, JoinedAt: &joined, RoleIDs: []snowflake.ID{60}},
			{User: discord.User{ID: 53}, JoinedAt: &joined, RoleIDs: []snowflake.ID{61}},
		}, nil
	})
	roster, err := dossierRoster(t.Context(), api, 1, now, settings)
	if err != nil || !slices.Equal(roster, []snowflake.ID{51, 53}) {
		t.Errorf("roster = %v, %v; want only 51 and 53", roster, err)
	}
}

// fakeActivation is the REST calls of an activation.
type fakeActivation struct {
	rest.Rest
	rosterReply
	notices []string
}

func (f *fakeActivation) GetMembers(guild snowflake.ID, limit int, after snowflake.ID, opts ...rest.RequestOpt) ([]discord.Member, error) {
	return f.rosterReply.GetMembers(guild, limit, after, opts...)
}

func (f *fakeActivation) CreateMessage(_ snowflake.ID, m discord.MessageCreate, _ ...rest.RequestOpt) (*discord.Message, error) {
	f.notices = append(f.notices, m.Content)
	return &discord.Message{}, nil
}

func TestActivationLeavesOutExcludedMembers(t *testing.T) {
	const guild, channel snowflake.ID = 1, 3
	st := openTestStore(t)
	excludeFromDossiers(t, st, guild)
	joined := time.Now().Add(-time.Hour)
	api := &fakeActivation{rosterReply: func(snowflake.ID) ([]discord.Member, error) {
		return []discord.Member{{User: discord.User{ID: 50}, JoinedAt: &joined}, {User: discord.User{ID: 51}, JoinedAt: &joined}}, nil
	}}
	data := discord.SlashCommandInteractionData{
		Options: map[string]discord.SlashCommandOption{
			"share_channel": {Name: "share_channel", Type: discord.ApplicationCommandOptionTypeChannel, Value: []byte(`"3"`)},
		},
		Resolved: discord.ResolvedData{Channels: map[snowflake.ID]discord.ResolvedChannel{channel: {
			ID: channel, Type: discord.ChannelTypeGuildText,
			Permissions: discord.PermissionViewChannel | discord.PermissionReadMessageHistory,
		}}},
	}
	d := &dossierCommands{st: st}
	msg, err := d.activate(t.Context(), &handler.CommandEvent{ApplicationCommandInteractionCreate: &events.ApplicationCommandInteractionCreate{
		GenericEvent:                  events.NewGenericEvent(&disgobot.Client{Rest: api}, 0, 0),
		ApplicationCommandInteraction: discord.ApplicationCommandInteraction{Data: data},
	}}, guild)
	if err != nil || !strings.HasPrefix(msg, "Dossiers are active for 1 member in 1 channel.") {
		t.Errorf("activate = %q, %v; want one member", msg, err)
	}
	if len(api.notices) != 1 || !strings.Contains(api.notices[0], "except anyone excluded from dossiers") {
		t.Errorf("notices = %q", api.notices)
	}
}

func TestExcludedMembersCantBeAddedOrViewed(t *testing.T) {
	const guild, channel snowflake.ID = 1, 3
	st := openTestStore(t)
	now := time.Now()
	// They were enrolled before they were excluded.
	cfg := store.DossierSettings{Channels: []snowflake.ID{channel}, ShareChannel: channel}
	if _, err := st.ActivateDossiers(t.Context(), guild, cfg, []snowflake.ID{50, 51, 52}, now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	excludeFromDossiers(t, st, guild)
	d := &dossierCommands{st: st}
	member := func(id snowflake.ID, roles ...snowflake.ID) discord.Member {
		return discord.Member{User: discord.User{ID: id}, RoleIDs: roles}
	}
	add := func(m discord.Member) error {
		id := m.User.ID
		data := discord.SlashCommandInteractionData{
			Options: map[string]discord.SlashCommandOption{
				"user": {Name: "user", Type: discord.ApplicationCommandOptionTypeUser, Value: []byte(`"` + id.String() + `"`)},
			},
			Resolved: discord.ResolvedData{
				Users:   map[snowflake.ID]discord.User{id: m.User},
				Members: map[snowflake.ID]discord.ResolvedMember{id: {Member: m}},
			},
		}
		_, err := d.addUser(t.Context(), &handler.CommandEvent{ApplicationCommandInteractionCreate: &events.ApplicationCommandInteractionCreate{
			ApplicationCommandInteraction: discord.ApplicationCommandInteraction{Data: data},
		}}, guild)
		return err
	}
	wantUserError(t, add(member(50)), "excluded from dossiers")
	wantUserError(t, add(member(54, 60)), "excluded from dossiers")
	if err := add(member(53, 61)); err != nil {
		t.Errorf("adding someone who isn't excluded: %v", err)
	}

	view := func(m discord.Member) error {
		_, err := d.readFile(t.Context(), guild, m, []snowflake.ID{channel}, now)
		return err
	}
	if err := view(member(51)); err != nil {
		t.Errorf("viewing someone who isn't excluded from dossiers: %v", err)
	}
	absent := view(member(99))
	wantUserError(t, absent, "No dossier is available")
	for _, m := range []discord.Member{member(50), member(52, 60)} {
		// The same words as for someone without a file, so it doesn't tell who is excluded.
		if err := view(m); err == nil || err.Error() != absent.Error() {
			t.Errorf("viewing excluded %s: err = %v, want %v", m.User.ID, err, absent)
		}
	}
}

func TestServersDontWaitForEachOther(t *testing.T) {
	d := &dossierCommands{}
	holding, release := make(chan struct{}), make(chan struct{})
	slow := func(context.Context, *handler.CommandEvent, snowflake.ID) (string, error) {
		close(holding)
		<-release
		return "slow", nil
	}
	quick := func(context.Context, *handler.CommandEvent, snowflake.ID) (string, error) { return "quick", nil }
	done := make(chan error, 1)
	go func() {
		_, err := d.runAdmin(context.Background(), nil, 1, slow)
		done <- err
	}()
	<-holding

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if got, err := d.runAdmin(ctx, nil, 2, quick); got != "quick" || err != nil {
		t.Errorf("another server: %q, %v; want it to run at once", got, err)
	}
	// The same server waits, and gives up in time to reply.
	short, cancelShort := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancelShort()
	_, err := d.runAdmin(short, nil, 1, quick)
	if !errors.As(err, new(userError)) || !strings.Contains(err.Error(), "still running") {
		t.Errorf("the same server: err = %v, want it to say one is running", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Error(err)
	}
	if got, err := d.runAdmin(ctx, nil, 1, quick); got != "quick" || err != nil {
		t.Errorf("the same server afterwards: %q, %v", got, err)
	}
}
