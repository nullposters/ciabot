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
	// syncGiveUpAfter is how long reading one sync message is tried before it is given up on, so an
	// outage doesn't lose it, and syncReadTries how often at least.
	syncGiveUpAfter = 30 * time.Minute
	syncReadTries   = 5
	// syncRetryFirst is how long after a failure to read a sync message, or to start, comes the next
	// try. The wait doubles each time, up to syncRetryMost.
	syncRetryFirst = 5 * time.Second
	syncRetryMost  = time.Minute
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
	// syncChannel checks the sync channel (spec section 13.1). It returns the channel's server, or
	// the problem that keeps the bot from syncing. temporary is whether asking again can help.
	syncChannel(ctx context.Context, channelID snowflake.ID) (guildID snowflake.ID, problem string, temporary bool)
	// online reports whether a user shows online in a server.
	online(guildID, userID snowflake.ID) bool
	// guildOf is the server a channel is in, when known.
	guildOf(channelID snowflake.ID) (snowflake.ID, bool)
	// hasRole and hasChannel report whether a server has a role or channel, true if that can't be
	// told now.
	hasRole(guildID, roleID snowflake.ID) bool
	hasChannel(guildID, channelID snowflake.ID) bool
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
	// decided is set once sync has stopped, or turned out not to run.
	decided atomic.Bool
	// wake asks the loop to read the channel now.
	wake chan struct{}
	once sync.Once
	// stuck is the message the cursor is stuck before.
	stuck syncStuck
	// early holds what changes before sync runs.
	early earlySync
}

// syncStuck is a sync message that couldn't be read: how often, since when, and when to try again.
type syncStuck struct {
	message     snowflake.ID
	tries       int
	since, next time.Time
}

// syncBackoff is how long to wait after a number of failures in a row.
func syncBackoff(failures int) time.Duration {
	return min(syncRetryFirst<<min(failures-1, 10), syncRetryMost)
}

// earlySync keeps the changes made before sync runs, in any server: which one is synced isn't known
// until its channel is.
type earlySync struct {
	// held is what every server had before the first of the changes, nil if that isn't known.
	held map[snowflake.ID]store.SyncHolders

	mu      sync.Mutex
	changes []earlyChange
}

type earlyChange struct {
	guild  snowflake.ID
	change store.Change
}

func (e *earlySync) changed(guildID snowflake.ID, c store.Change) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.changes = append(e.changes, earlyChange{guildID, c})
}

// handOver passes the changes so far to fn, in order, and forgets them.
func (e *earlySync) handOver(fn func(snowflake.ID, store.Change)) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, c := range e.changes {
		fn(c.guild, c.change)
	}
	e.changes = nil
}

// actsOn reports whether this bot is the one to act on a message (spec section 13.6): always,
// outside the synced server and while sync isn't running. While sync is still starting, the bots
// take turns already: what this one counts goes out once it runs.
func (r *syncRunner) actsOn(in incoming) bool {
	var guildID snowflake.ID
	if s := r.sync.Load(); s != nil {
		guildID = s.guild
	} else if !r.decided.Load() {
		guildID, _ = r.info.guildOf(r.channel)
	}
	if guildID == 0 || in.GuildID != guildID {
		return true
	}
	var candidates []snowflake.ID
	if r.presences {
		for _, peer := range r.peers {
			if r.info.online(guildID, peer) {
				candidates = append(candidates, peer)
			}
		}
	}
	if !r.act {
		return false
	}
	if len(candidates) == 0 {
		return true
	}
	self := r.self()
	bot, _ := actingBot(in.Message.ID, append(candidates, self))
	return bot == self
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
			// Counted messages are remembered whether or not sync runs.
			go r.forgetOld(ctx)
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

// check checks the sync channel and sets up its server, again and again while what's wrong may pass.
// ok is false if the bot can't sync.
func (r *syncRunner) check(ctx context.Context) (guildID snowflake.ID, ok bool) {
	for failures := 1; ; failures++ {
		guildID, problem, temporary := r.info.syncChannel(ctx, r.channel)
		if problem == "" {
			_, err := r.st.EnsureGuild(ctx, guildID)
			if err == nil {
				return guildID, true
			}
			problem, temporary = "its server can't be set up: "+err.Error(), true
		}
		log := r.log.With(slog.String("channel_id", r.channel.String()), slog.String("problem", problem))
		if !temporary {
			log.Error("not syncing: the sync channel can't be used")
			return 0, false
		}
		wait := syncBackoff(failures)
		log.Warn("not syncing yet: the sync channel can't be used, trying again", slog.Duration("in", wait))
		select {
		case <-ctx.Done():
			return 0, false
		case <-time.After(wait):
		}
	}
}

func (r *syncRunner) run(ctx context.Context) {
	defer r.st.SetListener(nil)
	defer r.decided.Store(true)
	guildID, ok := r.check(ctx)
	if !ok {
		r.st.SetListener(nil)
		channelGuild, known := r.info.guildOf(r.channel)
		unsent := 0
		r.early.handOver(func(guildID snowflake.ID, _ store.Change) {
			if !known || guildID == channelGuild {
				unsent++
			}
		})
		if ctx.Err() != nil && unsent > 0 {
			r.log.Warn("sync: stopped before syncing began, so the other bots won't hear of the last changes here. Push from this bot to send everything",
				slog.Int("changes", unsent))
		}
		return
	}
	s := &syncer{
		st: r.st, guild: guildID, self: r.self(), peers: r.peers, dossiers: r.dossiers, log: r.log,
		hasRole:    func(id snowflake.ID) bool { return r.info.hasRole(guildID, id) },
		hasChannel: func(id snowflake.ID) bool { return r.info.hasChannel(guildID, id) },
		hasSticker: func(ctx context.Context, id snowflake.ID) bool {
			has, err := stickerCheck(ctx, r.api, guildID)
			if err != nil {
				r.log.Warn("sync: list the server's stickers, keeping the event's", slog.Any("err", safeErr(err)))
				return true
			}
			return has(id)
		},
		send: func(ctx context.Context, text string, body []byte) (snowflake.ID, error) {
			m, err := r.api.CreateMessage(r.channel, discord.MessageCreate{
				Content:         text,
				Files:           []*discord.File{discord.NewFile(syncFileName, "", bytes.NewReader(body))},
				AllowedMentions: noMentions(),
			}, rest.WithCtx(ctx))
			if err != nil {
				return 0, err
			}
			return m.ID, nil
		},
	}
	if err := r.hearChanges(ctx, s); err != nil {
		r.log.Error("sync: note what the server has, trying again as messages come", slog.Any("err", err))
	}
	r.sync.Store(s)
	defer r.sync.Store(nil)
	defer r.synced.set(nil)

	stopRoles := r.startRoles(ctx, guildID, s.self)
	defer stopRoles()
	r.log.Info("syncing with other bots",
		slog.String("guild_id", guildID.String()), slog.Int("peers", len(r.peers)), slog.Bool("acts", r.act))

	// Until there is a place in the channel to read from, nothing goes out: this bot would never read
	// it back. Only the last try at shutdown doesn't wait: the other bots can still read that.
	placed := false
	read := func() {
		if placed = r.read(ctx, s) || placed; placed {
			r.synced.set(s)
		}
	}
	read()

	send := time.NewTicker(syncSendEvery)
	defer send.Stop()
	reread := time.NewTicker(syncRereadEvery)
	defer reread.Stop()
	for {
		select {
		case <-ctx.Done():
			// One last try for what's still waiting, so a clean restart loses nothing. Then this bot reads
			// its own messages back: after a restart it wouldn't know they were unread.
			last, cancel := context.WithTimeout(context.WithoutCancel(ctx), closeTimeout)
			defer cancel()
			if s.pending() {
				s.flush(last, r.now())
			}
			if placed {
				r.stuck.next = time.Time{}
				r.read(last, s)
			}
			if n := s.unsettled(); n > 0 {
				r.log.Warn("sync: stopped before reading back this bot's own last messages, so it may end up different from the other bots. If it does, push from one of them",
					slog.Int("messages", n))
			}
			return
		case <-send.C:
			if r.stuck.message != 0 || !placed {
				read()
			}
			if placed && s.pending() {
				call, cancel := context.WithTimeout(ctx, syncCallTimeout)
				s.flush(call, r.now())
				cancel()
			}
		case <-r.wake:
			read()
		case <-reread.C:
			read()
		}
	}
}

// hearEarly keeps every change from now on for when sync runs.
func (r *syncRunner) hearEarly(ctx context.Context) {
	err := r.st.Still(func() (err error) {
		r.st.SetListener(r.early.changed)
		r.early.held, err = r.st.SyncHolders(ctx)
		return err
	})
	if err != nil {
		r.log.Error("sync: note what the servers have, trying again when sync starts", slog.Any("err", err))
	}
}

// hearChanges makes s hear every change from now on, after the ones made before sync ran.
func (r *syncRunner) hearChanges(ctx context.Context, s *syncer) error {
	return r.st.Still(func() error {
		r.early.handOver(s.changed)
		r.st.SetListener(s.changed)
		if r.early.held != nil {
			s.startFrom(r.early.held)
			return nil
		}
		return s.start(ctx)
	})
}

// forgetOld deletes the remembered messages that are too old to matter, with a day to spare, now and
// every day until ctx is done. What this bot counted and hasn't read back stays, or it would count
// again.
func (r *syncRunner) forgetOld(ctx context.Context) {
	tick := time.NewTicker(syncForgetEvery)
	defer tick.Stop()
	for {
		before := snowflake.New(r.now().Add(-syncRemember - 24*time.Hour))
		if s := r.sync.Load(); s != nil {
			before = s.oldestUnread(before)
		}
		if err := r.st.ForgetSeen(ctx, before); err != nil && ctx.Err() == nil {
			r.log.Error("sync: forget old messages", slog.Any("err", err))
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// read applies the sync channel's messages after the newest one read before, oldest first
// (spec section 13.4). The first time, nothing sent before now applies. It stops at a message it
// can't read or apply, to try again later, and gives up on one after syncGiveUpAfter. placed is
// whether there is a place in the channel to read from.
func (r *syncRunner) read(running context.Context, s *syncer) (placed bool) {
	ctx, cancel := context.WithTimeout(running, syncCallTimeout)
	defer cancel()
	if r.stuck.message != 0 && r.now().Before(r.stuck.next) {
		return true
	}
	log := r.log.With(slog.String("channel_id", r.channel.String()))

	cursor, ok, err := r.st.SyncCursor(ctx, s.guild)
	if err != nil {
		log.Error("sync: read the cursor", slog.Any("err", err))
		return false
	}
	if !ok {
		latest, err := r.api.GetMessages(r.channel, 0, 0, 0, 1, rest.WithCtx(ctx))
		if err != nil {
			log.Error("sync: find the newest message in the sync channel", slog.Any("err", safeErr(err)))
			return false
		}
		if len(latest) > 0 {
			cursor = latest[0].ID
		}
		if err := r.st.SetSyncCursor(ctx, s.guild, cursor); err != nil {
			log.Error("sync: save the cursor", slog.Any("err", err))
			return false
		}
	}
	for ctx.Err() == nil {
		page, err := r.api.GetMessages(r.channel, 0, 0, cursor, syncPage, rest.WithCtx(ctx))
		if err != nil {
			log.Error("sync: read the sync channel", slog.Any("err", safeErr(err)))
			return true
		}
		slices.SortFunc(page, func(a, b discord.Message) int { return cmp.Compare(a.ID, b.ID) })
		for _, m := range page {
			if m.ID <= cursor {
				continue
			}
			if err := r.readMessage(ctx, s, m); err != nil {
				if running.Err() != nil || !r.gaveUp(m.ID) {
					log.Warn("sync: could not read a sync message, trying again later",
						slog.String("message_id", m.ID.String()), slog.Any("err", safeErr(err)))
					return true
				}
				log.Error("sync: gave up on a sync message",
					slog.String("message_id", m.ID.String()), slog.Any("err", safeErr(err)))
				if m.Author.ID == s.self {
					if err := s.applyUnread(running, m.ID, r.now()); err != nil {
						log.Error("sync: apply this bot's own message", slog.Any("err", err))
						return true
					}
				}
			}
			// Not ctx: its time may be up when this gives up on a message.
			if err := r.st.SetSyncCursor(running, s.guild, m.ID); err != nil {
				log.Error("sync: save the cursor", slog.Any("err", err))
				return true
			}
			cursor, r.stuck = m.ID, syncStuck{}
		}
		if len(page) < syncPage {
			return true
		}
	}
	return true
}

// gaveUp notes that reading a message failed, and reports whether to go on without it.
func (r *syncRunner) gaveUp(message snowflake.ID) bool {
	now := r.now()
	if r.stuck.message != message {
		r.stuck = syncStuck{message: message, since: now}
	}
	r.stuck.tries++
	r.stuck.next = now.Add(syncBackoff(r.stuck.tries))
	return r.stuck.tries >= syncReadTries && now.Sub(r.stuck.since) >= syncGiveUpAfter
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
	return s.apply(ctx, m.Author.ID, m.ID, events, r.now())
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
		return failureReply(log, adminCmd+" sync push", s.guild.String(), err)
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
	// Messages count, and commands work, before sync runs.
	r.hearEarly(ctx)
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
		disgobot.NewListenerFunc(func(e *events.GuildReady) { markAvailable(client.Caches, e.GuildID) }),
		disgobot.NewListenerFunc(func(e *events.GuildAvailable) { markAvailable(client.Caches, e.GuildID) }),
		disgobot.NewListenerFunc(func(e *events.GuildJoin) { markAvailable(client.Caches, e.GuildID) }),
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

func (c clientSyncInfo) syncChannel(ctx context.Context, channelID snowflake.ID) (guildID snowflake.ID, problem string, temporary bool) {
	ch, ok := c.caches.Channel(channelID)
	if !ok {
		// Its server may be one Discord hasn't sent yet, as in an outage.
		loading := c.caches.UnreadyGuildsLen() > 0 || slices.ContainsFunc(c.caches.UnavailableGuildIDs(),
			func(id snowflake.ID) bool { return !c.loaded(id) })
		return 0, "it isn't a channel this bot can see", loading
	}
	text, ok := ch.(discord.GuildTextChannel)
	if !ok {
		return 0, "it isn't a text channel", false
	}
	guildID = text.GuildID()
	// The @everyone role has the server's own ID.
	everyone, ok := c.caches.Role(guildID, guildID)
	if !ok {
		return 0, "its server's roles aren't known yet", true
	}
	info, err := c.channels.channel(ctx, guildID, channelID)
	if err != nil {
		return 0, "its permissions can't be read: " + err.Error(), true
	}
	return guildID, syncChannelProblem(everyonePermissions(everyone.Permissions, text.PermissionOverwrites(), guildID), info.Perms, info.PermsKnown), false
}

func (c clientSyncInfo) guildOf(channelID snowflake.ID) (snowflake.ID, bool) {
	ch, ok := c.caches.Channel(channelID)
	if !ok {
		return 0, false
	}
	return ch.GuildID(), true
}

// markAvailable notes whether a server Discord just sent is up. disgo leaves one that comes back in a
// new session marked as unavailable, and takes one that is sent while still down for up. Only one that
// is up has its roles, @everyone at least, which has the server's own ID.
func markAvailable(caches cache.Caches, guildID snowflake.ID) {
	_, up := caches.Role(guildID, guildID)
	caches.SetGuildUnavailable(guildID, !up)
}

// loaded reports whether Discord has sent a server and it is up. Otherwise its roles and channels
// aren't in the cache, or not all of them, which doesn't mean they are gone. A server that comes back
// is unready or unavailable until everything is.
func (c clientSyncInfo) loaded(guildID snowflake.ID) bool {
	_, ok := c.caches.Guild(guildID)
	return ok && !c.caches.IsGuildUnready(guildID) && !c.caches.IsGuildUnavailable(guildID)
}

func (c clientSyncInfo) hasRole(guildID, roleID snowflake.ID) bool {
	_, ok := c.caches.Role(guildID, roleID)
	return ok || !c.loaded(guildID)
}

func (c clientSyncInfo) hasChannel(guildID, channelID snowflake.ID) bool {
	g, ok := c.guildOf(channelID)
	return ok && g == guildID || !c.loaded(guildID)
}

func (c clientSyncInfo) online(guildID, userID snowflake.ID) bool {
	p, ok := c.caches.Presence(guildID, userID)
	return ok && p.Status == discord.OnlineStatusOnline
}
