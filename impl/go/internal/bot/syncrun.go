package bot

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	disgobot "github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/cache"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/handler"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
	"github.com/gorilla/websocket"

	"github.com/nullposters/ciabot/impl/go/internal/config"
	"github.com/nullposters/ciabot/impl/go/internal/store"
)

// The Discord side of sync (spec section 13): checking the sync channel, reading its messages,
// sending this bot's changes, and telling whether this bot is the one to act on a message.

const (
	// syncSendEvery is how often changes go out (spec section 13.3 allows up to 10 seconds).
	syncSendEvery = 5 * time.Second
	// syncRereadEvery is how often the channel is read again even with nothing announced, so a
	// message the gateway never delivered still gets applied.
	syncRereadEvery = time.Minute
	// syncForgetEvery is how often remembered messages past syncRemember are deleted.
	syncForgetEvery = 24 * time.Hour
	// syncPage is how many messages one read of the channel's history asks for.
	syncPage = 100
	// syncReadTries is how often reading one sync message is tried before it is given up on.
	syncReadTries = 3
	// syncCallTimeout bounds one round of reading or sending.
	syncCallTimeout = 2 * time.Minute
)

// syncedGuild is the running sync, for the commands. Empty means none.
type syncedGuild struct{ sync atomic.Pointer[syncer] }

func (g *syncedGuild) set(s *syncer) { g.sync.Store(s) }

// in is the sync running in that server, or nil.
func (g *syncedGuild) in(id snowflake.ID) *syncer {
	if g == nil {
		return nil
	}
	if s := g.sync.Load(); s != nil && s.guild == id {
		return s
	}
	return nil
}

// syncAPI is the part of Discord's REST API sync uses. *rest.Rest implements it.
type syncAPI interface {
	GetMessages(channelID snowflake.ID, around snowflake.ID, before snowflake.ID, after snowflake.ID, limit int, opts ...rest.RequestOpt) ([]discord.Message, error)
	CreateMessage(channelID snowflake.ID, messageCreate discord.MessageCreate, opts ...rest.RequestOpt) (*discord.Message, error)
	stickerAPI
}

// syncGuildInfo is what sync needs to know about the sync channel's server.
type syncGuildInfo interface {
	// syncChannel checks the sync channel (spec section 13.1). It returns the channel's server,
	// or the problem that keeps the bot from syncing.
	syncChannel(ctx context.Context, channelID snowflake.ID) (guildID snowflake.ID, problem string)
	// online reports whether a user shows online in a server.
	online(guildID, userID snowflake.ID) bool
	// guildOf is the server a channel is in, when known.
	guildOf(channelID snowflake.ID) (snowflake.ID, bool)
}

// syncRunner runs sync for the configured channel.
type syncRunner struct {
	channel   snowflake.ID
	roleGuild snowflake.ID
	rolePeers []snowflake.ID
	roles     []string
	peers     []snowflake.ID
	// act is CIABOT_SYNC_ACT: whether this bot takes turns acting on messages.
	act bool
	// presences is whether the bot can see the other bots' status. Without it every peer counts
	// as offline.
	presences bool
	// dossiers is whether this deployment keeps the spec's opt-in dossiers.
	dossiers bool
	self     func() snowflake.ID
	st       *store.Store
	api      syncAPI
	info     syncGuildInfo
	fetch    func(ctx context.Context, url string, max int) ([]byte, error)
	now      func() time.Time
	log      *slog.Logger
	synced   *syncedGuild

	// sync is nil until the sync channel checks out.
	sync atomic.Pointer[syncer]
	// decided is set once the sync channel was checked, whether or not sync runs.
	decided atomic.Bool
	// wake asks the loop to read the channel now.
	wake chan struct{}
	once sync.Once
	// tries counts failed reads of the message the cursor is stuck before.
	triesFor snowflake.ID
	tries    int
}

// actsOn reports whether this bot is the one to act on a message (spec section 13.6): always,
// outside the synced server and while sync isn't running.
func (r *syncRunner) actsOn(in incoming) bool {
	s := r.sync.Load()
	if s == nil {
		// Still starting up: a bot that never takes a turn doesn't take one in the moment
		// before sync runs either, so a restart doesn't make it act alongside the others.
		if guildID, ok := r.info.guildOf(r.channel); !r.act && !r.decided.Load() && ok && guildID == in.GuildID {
			return false
		}
		return true
	}
	if in.GuildID != s.guild {
		return true
	}
	var candidates []snowflake.ID
	if r.act {
		candidates = append(candidates, s.self)
	}
	if r.presences {
		for _, peer := range r.peers {
			if r.info.online(s.guild, peer) {
				candidates = append(candidates, peer)
			}
		}
	}
	bot, ok := actingBot(in.Message.ID, candidates)
	return ok && bot == s.self
}

// start begins syncing, once: call it when the bot's servers are loaded. It returns at once; the
// work stops when ctx is done, and done is closed when it has.
func (r *syncRunner) start(ctx context.Context) (done <-chan struct{}) {
	finished := make(chan struct{})
	started := false
	r.once.Do(func() {
		started = true
		go func() {
			defer close(finished)
			r.run(ctx)
		}()
	})
	if !started {
		close(finished)
	}
	return finished
}

// announce tells the loop that the sync channel has something new to read.
func (r *syncRunner) announce() {
	select {
	case r.wake <- struct{}{}:
	default: // a read is already due
	}
}

func (r *syncRunner) run(ctx context.Context) {
	guildID, problem := r.info.syncChannel(ctx, r.channel)
	defer r.decided.Store(true)
	if problem != "" {
		r.log.Error("not syncing: the sync channel can't be used",
			slog.String("channel_id", r.channel.String()), slog.String("problem", problem))
		return
	}
	if _, err := r.st.EnsureGuild(ctx, guildID); err != nil {
		r.log.Error("not syncing: set up the synced server", slog.Any("err", err))
		return
	}
	s := &syncer{
		st: r.st, guild: guildID, self: r.self(), peers: r.peers, dossiers: r.dossiers, log: r.log,
		hasRole: func(id snowflake.ID) bool {
			if info, ok := r.info.(clientSyncInfo); ok {
				_, found := info.caches.Role(guildID, id)
				return found
			}
			return true
		},
		hasSticker: func(ctx context.Context, id snowflake.ID) bool {
			has, err := stickerCheck(ctx, r.api, guildID)
			if err != nil {
				r.log.Warn("sync: list the server's stickers, keeping the event's", slog.Any("err", safeErr(err)))
				return true
			}
			return has(id)
		},
		send: func(ctx context.Context, text string, body []byte) error {
			_, err := r.api.CreateMessage(r.channel, discord.MessageCreate{
				Content:         text,
				Files:           []*discord.File{discord.NewFile(syncFileName, "", bytes.NewReader(body))},
				AllowedMentions: noMentions(),
			}, rest.WithCtx(ctx))
			return err
		},
	}
	r.st.SetListener(s.changed)
	defer r.st.SetListener(nil)
	r.sync.Store(s)
	r.decided.Store(true)
	r.synced.set(s)
	defer r.synced.set(nil)
	defer r.sync.Store(nil)

	stopRoles := r.startRoles(ctx, guildID, s.self)
	defer stopRoles()
	r.forget(ctx)
	r.read(ctx, s)
	r.log.Info("syncing with other bots",
		slog.String("guild_id", guildID.String()), slog.Int("peers", len(r.peers)), slog.Bool("acts", r.act))

	send := time.NewTicker(syncSendEvery)
	defer send.Stop()
	reread := time.NewTicker(syncRereadEvery)
	defer reread.Stop()
	forget := time.NewTicker(syncForgetEvery)
	defer forget.Stop()
	for {
		select {
		case <-ctx.Done():
			// One last try for what's still waiting, so a clean restart loses nothing.
			if s.pending() {
				last, cancel := context.WithTimeout(context.WithoutCancel(ctx), closeTimeout)
				s.flush(last, r.now())
				cancel()
			}
			return
		case <-send.C:
			if s.pending() {
				call, cancel := context.WithTimeout(ctx, syncCallTimeout)
				s.flush(call, r.now())
				cancel()
			}
		case <-r.wake:
			r.read(ctx, s)
		case <-reread.C:
			r.read(ctx, s)
		case <-forget.C:
			r.forget(ctx)
		}
	}
}

// forget deletes the remembered messages that are too old to matter, with a day to spare.
func (r *syncRunner) forget(ctx context.Context) {
	before := snowflake.New(r.now().Add(-syncRemember - 24*time.Hour))
	if err := r.st.ForgetSeen(ctx, before); err != nil {
		r.log.Error("sync: forget old messages", slog.Any("err", err))
	}
}

// read applies the sync channel's messages after the newest one read before, oldest first
// (spec section 13.4). The first time, nothing sent before now applies. It stops at a message it
// can't read or apply, to try again on the next read, and gives up on one after syncReadTries.
func (r *syncRunner) read(ctx context.Context, s *syncer) {
	ctx, cancel := context.WithTimeout(ctx, syncCallTimeout)
	defer cancel()
	log := r.log.With(slog.String("channel_id", r.channel.String()))

	cursor, ok, err := r.st.SyncCursor(ctx, s.guild)
	if err != nil {
		log.Error("sync: read the cursor", slog.Any("err", err))
		return
	}
	if !ok {
		latest, err := r.api.GetMessages(r.channel, 0, 0, 0, 1, rest.WithCtx(ctx))
		if err != nil {
			log.Error("sync: find the newest message in the sync channel", slog.Any("err", safeErr(err)))
			return
		}
		if len(latest) > 0 {
			cursor = latest[0].ID
		}
		if err := r.st.SetSyncCursor(ctx, s.guild, cursor); err != nil {
			log.Error("sync: save the cursor", slog.Any("err", err))
			return
		}
	}
	for ctx.Err() == nil {
		page, err := r.api.GetMessages(r.channel, 0, 0, cursor, syncPage, rest.WithCtx(ctx))
		if err != nil {
			log.Error("sync: read the sync channel", slog.Any("err", safeErr(err)))
			return
		}
		slices.SortFunc(page, func(a, b discord.Message) int { return cmp.Compare(a.ID, b.ID) })
		for _, m := range page {
			if m.ID <= cursor {
				continue
			}
			if err := r.readMessage(ctx, s, m); err != nil {
				if r.triesFor != m.ID {
					r.triesFor, r.tries = m.ID, 0
				}
				r.tries++
				if r.tries < syncReadTries {
					log.Warn("sync: could not read a sync message, trying again later",
						slog.String("message_id", m.ID.String()), slog.Any("err", safeErr(err)))
					return
				}
				log.Error("sync: gave up on a sync message",
					slog.String("message_id", m.ID.String()), slog.Any("err", safeErr(err)))
			}
			cursor = m.ID
			if err := r.st.SetSyncCursor(ctx, s.guild, cursor); err != nil {
				log.Error("sync: save the cursor", slog.Any("err", err))
				return
			}
		}
		if len(page) < syncPage {
			return
		}
	}
}

// readMessage applies one message of the sync channel, if it is a sync message from this bot or
// a peer. Everything else in the channel is ignored. An error is worth another try.
func (r *syncRunner) readMessage(ctx context.Context, s *syncer, m discord.Message) error {
	if !s.accepts(m.Author.ID) {
		return nil
	}
	i := slices.IndexFunc(m.Attachments, func(a discord.Attachment) bool { return a.Filename == syncFileName })
	if i < 0 {
		return nil
	}
	log := r.log.With(slog.String("message_id", m.ID.String()))
	if m.Attachments[i].Size > maxSyncFile {
		log.Warn("sync: ignored a sync message: its sync.json is too big")
		return nil
	}
	data, err := r.fetch(ctx, m.Attachments[i].URL, maxSyncFile)
	var tooBig fileProblems
	if errors.As(err, &tooBig) {
		log.Warn("sync: ignored a sync message: its sync.json is too big")
		return nil
	}
	if err != nil {
		return err
	}
	events, ok := s.read(data)
	if !ok {
		log.Warn("sync: ignored a sync message: its sync.json isn't one for this server")
		return nil
	}
	return s.apply(ctx, m.ID, events, r.now())
}

// syncChannelProblem checks the permissions the sync channel needs (spec section 13.1): everyone
// is @everyone's permissions there and self the bot's, when selfKnown.
func syncChannelProblem(everyone, self discord.Permissions, selfKnown bool) string {
	if everyone.Has(discord.PermissionViewChannel) {
		return "@everyone can see it, and sync messages can carry dossiers and RAADS-R scores"
	}
	if !selfKnown {
		return ""
	}
	var missing []string
	for _, p := range []struct {
		perm discord.Permissions
		name string
	}{
		{discord.PermissionViewChannel, "View Channel"},
		{discord.PermissionSendMessages, "Send Messages"},
		{discord.PermissionAttachFiles, "Attach Files"},
		{discord.PermissionReadMessageHistory, "Read Message History"},
	} {
		if self.Missing(p.perm) {
			missing = append(missing, p.name)
		}
	}
	if len(missing) > 0 {
		return "this bot is missing " + strings.Join(missing, ", ") + " there"
	}
	return ""
}

// everyonePermissions are @everyone's permissions in a channel: the role's own, then the
// channel's overwrite for it. Administrator sees everything.
func everyonePermissions(role discord.Permissions, overwrites discord.PermissionOverwrites, guildID snowflake.ID) discord.Permissions {
	if role.Has(discord.PermissionAdministrator) {
		return discord.PermissionsAll
	}
	if o, ok := overwrites.Role(guildID); ok {
		role = role.Remove(o.Deny).Add(o.Allow)
	}
	return role
}

// disallowedIntents reports whether the gateway closed because Discord refused an intent the bot
// asked for (close code 4014).
func disallowedIntents(err error) bool {
	var closed *websocket.CloseError
	return errors.As(err, &closed) && closed.Code == 4014
}

// errPresenceRefused is Run's signal to itself to connect again without the Presence Intent.
var errPresenceRefused = fmt.Errorf("discord refused the Presence Intent")

// Replies of /cia-admin sync push (spec section 13.5).
const (
	syncOffReply    = "Sync isn't set up for this server."
	syncPushedReply = "Sent this bot's settings and data to the other bots. Every bot will match this one once it reads them."
	// A state event deletes what its data leaves out: a push without dossiers would delete them
	// everywhere.
	syncPushRefusedReply = "This bot can't push: it doesn't keep the dossiers the other bots do, so they would delete theirs to match it. " +
		"Push from one of the other bots instead. This bot applies their pushes."
)

// syncPushHandler answers /cia-admin sync push.
func syncPushHandler(synced *syncedGuild, log *slog.Logger) handler.CommandHandler {
	return func(e *handler.CommandEvent) error {
		guildID := e.GuildID()
		if guildID == nil {
			return e.CreateMessage(reply(syncOffReply))
		}
		s := synced.in(*guildID)
		if s == nil || !s.dossiers {
			return e.CreateMessage(syncPushReply(e.Ctx, s, log))
		}
		// Sending can take longer than Discord waits for a reply.
		if err := e.DeferCreateMessage(true); err != nil {
			return err
		}
		m := syncPushReply(e.Ctx, s, log)
		_, err := e.UpdateInteractionResponse(discord.MessageUpdate{Content: &m.Content, AllowedMentions: noMentions()})
		return err
	}
}

// syncPushReply pushes from the running sync, nil for none, and returns the reply.
func syncPushReply(ctx context.Context, s *syncer, log *slog.Logger) discord.MessageCreate {
	switch {
	case s == nil:
		return reply(syncOffReply)
	case !s.dossiers:
		return reply(syncPushRefusedReply)
	}
	ctx, cancel := context.WithTimeout(ctx, syncCallTimeout)
	defer cancel()
	if err := s.push(ctx, time.Now()); err != nil {
		return failureReply(log, "/cia-admin sync push", s.guild.String(), err)
	}
	return reply(syncPushedReply)
}

// syncReadyDelay is how long after connecting sync starts even if Discord never says every
// server is loaded (one of them may be unavailable).
const syncReadyDelay = 30 * time.Second

func newSyncRunner(cfg config.Config, client *disgobot.Client, st *store.Store, log *slog.Logger, synced *syncedGuild, presences bool) *syncRunner {
	return &syncRunner{
		channel:   cfg.SyncChannelID,
		roleGuild: cfg.SyncRoleGuild,
		rolePeers: cfg.SyncRolePeers,
		roles:     cfg.SyncRoles,
		peers:     cfg.SyncPeers,
		act:       cfg.SyncAct,
		presences: presences,
		dossiers:  cfg.Dossiers == config.DossiersEnlist,
		self:      client.ID,
		st:        st,
		api:       client.Rest,
		info:      clientSyncInfo{caches: client.Caches, channels: newCacheChannels(client.Caches, client.Rest)},
		fetch:     fetchAttachment,
		now:       time.Now,
		log:       log,
		synced:    synced,
		wake:      make(chan struct{}, 1),
	}
}

// listen hooks the runner up to the gateway: it starts syncing once the bot's servers are
// loaded, and reads the sync channel whenever a message arrives there. The returned stop
// function ends syncing and waits for the last changes to go out; call it before closing the
// client.
func (r *syncRunner) listen(ctx context.Context, client *disgobot.Client) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	var (
		mu   sync.Mutex
		done <-chan struct{}
	)
	start := func() {
		mu.Lock()
		defer mu.Unlock()
		if done == nil {
			done = r.start(ctx)
		} else {
			// Connected again without resuming: messages may have been missed meanwhile.
			r.announce()
		}
	}
	client.AddEventListeners(
		disgobot.NewListenerFunc(func(*events.Ready) {
			// A new session: Discord sends every server again, with who is online now. Drop
			// what was known, so a bot that went offline meanwhile doesn't stay online here.
			if s := r.sync.Load(); s != nil {
				for _, peer := range r.peers {
					client.Caches.RemovePresence(s.guild, peer)
				}
			}
			time.AfterFunc(syncReadyDelay, func() {
				if ctx.Err() == nil {
					start()
				}
			})
		}),
		disgobot.NewListenerFunc(func(*events.GuildsReady) { start() }),
		disgobot.NewListenerFunc(func(e *events.GuildMessageCreate) {
			if e.ChannelID == r.channel {
				r.announce()
			}
		}),
	)
	return func() {
		cancel()
		mu.Lock()
		wait := done
		mu.Unlock()
		if wait != nil {
			<-wait
		}
	}
}

// clientSyncInfo answers sync's questions about a server from the client's cache.
type clientSyncInfo struct {
	caches   cache.Caches
	channels *cacheChannels
}

func (c clientSyncInfo) syncChannel(ctx context.Context, channelID snowflake.ID) (snowflake.ID, string) {
	ch, ok := c.caches.Channel(channelID)
	if !ok {
		return 0, "it isn't a channel this bot can see"
	}
	text, ok := ch.(discord.GuildTextChannel)
	if !ok {
		return 0, "it isn't a text channel"
	}
	guildID := text.GuildID()
	// The @everyone role has the server's own ID.
	everyone, ok := c.caches.Role(guildID, guildID)
	if !ok {
		return 0, "its server's roles aren't known yet"
	}
	info, err := c.channels.channel(ctx, guildID, channelID)
	if err != nil {
		return 0, "its permissions can't be read: " + err.Error()
	}
	problem := syncChannelProblem(everyonePermissions(everyone.Permissions, text.PermissionOverwrites(), guildID), info.Perms, info.PermsKnown)
	return guildID, problem
}

func (c clientSyncInfo) guildOf(channelID snowflake.ID) (snowflake.ID, bool) {
	ch, ok := c.caches.Channel(channelID)
	if !ok {
		return 0, false
	}
	return ch.GuildID(), true
}

func (c clientSyncInfo) online(guildID, userID snowflake.ID) bool {
	p, ok := c.caches.Presence(guildID, userID)
	return ok && p.Status == discord.OnlineStatusOnline
}
