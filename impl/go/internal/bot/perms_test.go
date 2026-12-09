package bot

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/disgoorg/disgo/cache"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
)

const (
	selfID    snowflake.ID = 7000
	modRole   snowflake.ID = 7100
	forumID   snowflake.ID = 2100
	forumPost snowflake.ID = 2600
)

const coverUpPerms = discord.PermissionManageMessages | discord.PermissionManageWebhooks

type fakeChannelREST struct {
	channels    map[snowflake.ID]discord.Channel
	member      *discord.Member
	memberCalls int
}

func (f *fakeChannelREST) GetChannel(id snowflake.ID, _ ...rest.RequestOpt) (discord.Channel, error) {
	if ch, ok := f.channels[id]; ok {
		return ch, nil
	}
	return nil, &rest.Error{Code: rest.JSONErrorCodeUnknownChannel, Message: "Unknown Channel"}
}

func (f *fakeChannelREST) GetMember(_, _ snowflake.ID, _ ...rest.RequestOpt) (*discord.Member, error) {
	f.memberCalls++
	if f.member == nil {
		return nil, &rest.Error{Code: rest.JSONErrorCodeUnknownMember, Message: "Unknown Member"}
	}
	m := *f.member
	return &m, nil
}

func guildChannel(t *testing.T, raw string) discord.GuildChannel {
	t.Helper()
	var u discord.UnmarshalChannel
	if err := json.Unmarshal([]byte(raw), &u); err != nil {
		t.Fatal(err)
	}
	gc, ok := u.Channel.(discord.GuildChannel)
	if !ok {
		t.Fatalf("%T is not a guild channel", u.Channel)
	}
	return gc
}

func textChannel(t *testing.T, id snowflake.ID, overwrites string) discord.GuildChannel {
	return guildChannel(t, fmt.Sprintf(`{"id":"%s","type":0,"guild_id":"%s","name":"general","permission_overwrites":[%s]}`, id, testGuild, overwrites))
}

// testCaches is a server where the bot's role has Manage Messages and Manage Webhooks.
func testCaches(t *testing.T, selfRoles ...snowflake.ID) cache.Caches {
	t.Helper()
	c := cache.New(cache.WithCaches(cache.FlagGuilds, cache.FlagChannels, cache.FlagRoles, cache.FlagMembers))
	c.SetSelfUser(discord.OAuth2User{User: discord.User{ID: selfID, Bot: true}})
	c.AddGuild(discord.CacheGuild{Guild: discord.Guild{ID: testGuild, OwnerID: 1}})
	c.AddRole(discord.Role{ID: testGuild, GuildID: testGuild, Permissions: discord.PermissionViewChannel})
	c.AddRole(discord.Role{ID: modRole, GuildID: testGuild, Permissions: coverUpPerms})
	c.AddMember(discord.Member{User: discord.User{ID: selfID}, GuildID: testGuild, RoleIDs: selfRoles})
	return c
}

func TestChannelPermsFromCache(t *testing.T) {
	c := testCaches(t, modRole)
	c.AddChannel(textChannel(t, testChannel, ""))
	r := &fakeChannelREST{}

	got, err := newCacheChannels(c, r).channel(context.Background(), testGuild, testChannel)
	if err != nil {
		t.Fatal(err)
	}

	want := channelInfo{ID: testChannel, WebhookChannelID: testChannel, Perms: coverUpPerms | discord.PermissionViewChannel, PermsKnown: true}
	if got != want {
		t.Errorf("channel = %+v, want %+v", got, want)
	}
	if missing := got.missing(discord.PermissionManageMessages, discord.PermissionManageWebhooks); len(missing) != 0 {
		t.Errorf("missing = %v", missing)
	}
	if r.memberCalls != 0 {
		t.Errorf("REST member reads = %d, want 0", r.memberCalls)
	}
}

func TestChannelOverwriteDenyIsMissingAndRefreshIsThrottled(t *testing.T) {
	c := testCaches(t, modRole)
	deny := fmt.Sprintf(`{"id":"%s","type":0,"allow":"0","deny":"%d"}`, modRole, discord.PermissionManageWebhooks)
	c.AddChannel(textChannel(t, testChannel, deny))
	r := &fakeChannelREST{member: &discord.Member{User: discord.User{ID: selfID}, RoleIDs: []snowflake.ID{modRole}}}
	cc := newCacheChannels(c, r)
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	cc.now = func() time.Time { return now }

	got, err := cc.channel(context.Background(), testGuild, testChannel)
	if err != nil {
		t.Fatal(err)
	}
	if missing := got.missing(discord.PermissionManageMessages, discord.PermissionManageWebhooks); !reflect.DeepEqual(missing, []string{"Manage Webhooks"}) {
		t.Errorf("missing = %v, want [Manage Webhooks]", missing)
	}

	// The cache said "missing", so the bot re-read its member once; within a minute it doesn't again.
	if _, err := cc.channel(context.Background(), testGuild, testChannel); err != nil {
		t.Fatal(err)
	}
	if r.memberCalls != 1 {
		t.Errorf("REST member reads = %d, want 1", r.memberCalls)
	}
	now = now.Add(memberRefreshEvery)
	if _, err := cc.channel(context.Background(), testGuild, testChannel); err != nil {
		t.Fatal(err)
	}
	if r.memberCalls != 2 {
		t.Errorf("REST member reads after a minute = %d, want 2", r.memberCalls)
	}
}

func TestChannelStaleSelfMemberIsRefreshed(t *testing.T) {
	c := testCaches(t) // cached member predates the role grant
	c.AddChannel(textChannel(t, testChannel, ""))
	r := &fakeChannelREST{member: &discord.Member{User: discord.User{ID: selfID}, RoleIDs: []snowflake.ID{modRole}}}

	got, err := newCacheChannels(c, r).channel(context.Background(), testGuild, testChannel)
	if err != nil {
		t.Fatal(err)
	}
	if !got.PermsKnown || !got.Perms.Has(coverUpPerms) {
		t.Errorf("perms = %v (known %v), want the refreshed role's", got.Perms, got.PermsKnown)
	}
	if self, _ := c.SelfMember(testGuild); !reflect.DeepEqual(self.RoleIDs, []snowflake.ID{modRole}) {
		t.Errorf("cached self member roles = %v, want refreshed", self.RoleIDs)
	}
}

func TestChannelForumPostUsesParent(t *testing.T) {
	c := testCaches(t, modRole)
	c.AddChannel(guildChannel(t, fmt.Sprintf(`{"id":"%s","type":15,"guild_id":"%s","name":"forum","permission_overwrites":[]}`, forumID, testGuild)))
	c.AddChannel(guildChannel(t, fmt.Sprintf(`{"id":"%s","type":11,"guild_id":"%s","parent_id":"%s","name":"post","thread_metadata":{}}`, forumPost, testGuild, forumID)))

	got, err := newCacheChannels(c, &fakeChannelREST{}).channel(context.Background(), testGuild, forumPost)
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != forumPost || got.ThreadID != forumPost || got.WebhookChannelID != forumID || !got.ForumPost || !got.Perms.Has(coverUpPerms) {
		t.Errorf("channel = %+v", got)
	}
}

func TestChannelNotCachedFallsBackToREST(t *testing.T) {
	c := testCaches(t, modRole)
	r := &fakeChannelREST{channels: map[snowflake.ID]discord.Channel{testChannel: textChannel(t, testChannel, "")}}

	got, err := newCacheChannels(c, r).channel(context.Background(), testGuild, testChannel)
	if err != nil {
		t.Fatal(err)
	}
	if got.WebhookChannelID != testChannel || !got.Perms.Has(coverUpPerms) {
		t.Errorf("channel = %+v", got)
	}

	if _, err := newCacheChannels(c, r).channel(context.Background(), testGuild, 404); err == nil {
		t.Error("unknown channel: no error")
	}
}

func TestChannelGuildNotCachedPermsUnknown(t *testing.T) {
	c := cache.New(cache.WithCaches(cache.FlagGuilds, cache.FlagChannels, cache.FlagRoles, cache.FlagMembers))
	c.AddChannel(textChannel(t, testChannel, ""))

	got, err := newCacheChannels(c, &fakeChannelREST{}).channel(context.Background(), testGuild, testChannel)
	if err != nil {
		t.Fatal(err)
	}
	if got.PermsKnown || got.missing(coverUpPerms) != nil {
		t.Errorf("channel = %+v, want unknown permissions and nothing reported missing", got)
	}
}
