package bot

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/disgoorg/disgo/cache"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
)

// memberRefreshEvery limits how often the bot re-reads its own server member over REST when the
// cache says a permission is missing (the cache can lag behind role changes).
const memberRefreshEvery = time.Minute

// channelInfo is what the cover-up needs to know about the channel a message is in.
type channelInfo struct {
	// ID is the message's channel (a thread's own ID for a message in a thread).
	ID snowflake.ID
	// ThreadID is ID when the channel is a thread, else zero.
	ThreadID snowflake.ID
	// WebhookChannelID is where the replay webhook lives: the channel itself, or a thread's
	// parent (threads can't have webhooks; the parent's webhook posts into them).
	WebhookChannelID snowflake.ID
	// ForumPost: the channel is a post in a forum or media channel.
	ForumPost bool
	// PrivateThread cannot safely contribute to parent-channel dossier totals.
	PrivateThread bool
	// Perms are the bot's permissions in WebhookChannelID, when PermsKnown.
	Perms      discord.Permissions
	PermsKnown bool
}

// missing returns the names of the permissions the bot lacks, out of those given. With unknown
// permissions it returns nothing: Discord's errors decide then.
func (c channelInfo) missing(perms ...discord.Permissions) []string {
	if !c.PermsKnown {
		return nil
	}
	var out []string
	for _, p := range perms {
		if !c.Perms.Has(p) {
			out = append(out, p.String())
		}
	}
	return out
}

// channelSource looks up a message's channel.
type channelSource interface {
	channel(ctx context.Context, guildID, channelID snowflake.ID) (channelInfo, error)
}

// channelREST is the part of the REST API cacheChannels falls back on.
type channelREST interface {
	GetChannel(channelID snowflake.ID, opts ...rest.RequestOpt) (discord.Channel, error)
	GetMember(guildID snowflake.ID, userID snowflake.ID, opts ...rest.RequestOpt) (*discord.Member, error)
}

// cacheChannels answers from disgo's cache (guilds, channels, roles and the bot's own member),
// falling back on REST for channels it hasn't seen and to refresh the bot's member.
type cacheChannels struct {
	caches cache.Caches
	rest   channelREST

	mu        sync.Mutex
	refreshed map[snowflake.ID]time.Time // guild -> last REST read of the bot's member
	now       func() time.Time
}

func newCacheChannels(caches cache.Caches, r channelREST) *cacheChannels {
	return &cacheChannels{caches: caches, rest: r, refreshed: map[snowflake.ID]time.Time{}, now: time.Now}
}

func (c *cacheChannels) channel(ctx context.Context, guildID, channelID snowflake.ID) (channelInfo, error) {
	ch, err := c.guildChannel(ctx, channelID)
	if err != nil {
		return channelInfo{}, err
	}
	info := channelInfo{ID: channelID, WebhookChannelID: channelID}
	permChannel := ch
	if thread, ok := ch.(discord.GuildThread); ok {
		info.ThreadID = channelID
		info.PrivateThread = ch.Type() == discord.ChannelTypeGuildPrivateThread
		if thread.ParentID() == nil {
			return channelInfo{}, fmt.Errorf("thread %s has no parent", channelID)
		}
		info.WebhookChannelID = *thread.ParentID()
		parent, err := c.guildChannel(ctx, info.WebhookChannelID)
		if err != nil {
			return channelInfo{}, err
		}
		t := parent.Type()
		info.ForumPost = t == discord.ChannelTypeGuildForum || t == discord.ChannelTypeGuildMedia
		permChannel = parent
	}
	info.Perms, info.PermsKnown = c.selfPerms(ctx, guildID, permChannel)
	return info, nil
}

// guildChannel returns a server channel from the cache, or from REST when it isn't cached.
func (c *cacheChannels) guildChannel(ctx context.Context, channelID snowflake.ID) (discord.GuildChannel, error) {
	if ch, ok := c.caches.Channel(channelID); ok {
		return ch, nil
	}
	fetched, err := c.rest.GetChannel(channelID, rest.WithCtx(ctx))
	if err != nil {
		return nil, fmt.Errorf("get channel %s: %w", channelID, err)
	}
	gc, ok := fetched.(discord.GuildChannel)
	if !ok {
		return nil, fmt.Errorf("channel %s is not a server channel", channelID)
	}
	return gc, nil
}

// selfPerms computes the bot's permissions in a channel. When the cached answer lacks a
// permission the cover-up needs, it re-reads the bot's member over REST (at most once a minute
// per server) in case its roles changed. ok is false when the cache can't tell.
func (c *cacheChannels) selfPerms(ctx context.Context, guildID snowflake.ID, ch discord.GuildChannel) (discord.Permissions, bool) {
	if _, ok := c.caches.Guild(guildID); !ok {
		return 0, false
	}
	needed := []discord.Permissions{discord.PermissionManageMessages, discord.PermissionManageWebhooks}
	self, ok := c.caches.SelfMember(guildID)
	if ok {
		perms := c.caches.MemberPermissionsInChannel(ch, self)
		if perms.Has(needed...) {
			return perms, true
		}
	}
	if fresh, refreshed := c.refreshSelf(ctx, guildID); refreshed {
		self, ok = fresh, true
	}
	if !ok {
		return 0, false
	}
	return c.caches.MemberPermissionsInChannel(ch, self), true
}

// refreshSelf re-reads the bot's member in a server over REST, throttled per server.
func (c *cacheChannels) refreshSelf(ctx context.Context, guildID snowflake.ID) (discord.Member, bool) {
	selfUser, ok := c.caches.SelfUser()
	if !ok {
		return discord.Member{}, false
	}
	c.mu.Lock()
	now := c.now()
	if last, ok := c.refreshed[guildID]; ok && now.Sub(last) < memberRefreshEvery {
		c.mu.Unlock()
		return discord.Member{}, false
	}
	c.refreshed[guildID] = now
	c.mu.Unlock()

	m, err := c.rest.GetMember(guildID, selfUser.ID, rest.WithCtx(ctx))
	if err != nil || m == nil {
		return discord.Member{}, false
	}
	m.GuildID = guildID
	c.caches.AddMember(*m)
	return *m, true
}
