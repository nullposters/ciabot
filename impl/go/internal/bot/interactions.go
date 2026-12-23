package bot

import (
	"context"
	"log/slog"
	"runtime/debug"
	"sync"
	"time"

	disgobot "github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/handler"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
)

const (
	// serverHandlers is how many handlers run at once for one server, and maxHandlers for all of
	// them: far more, so a busy server leaves room for the others.
	serverHandlers = 8
	maxHandlers    = 64
	// handlerWait is how long a handler waits for its turn. Discord drops an interaction that isn't
	// answered within 3 seconds, so running it later would change things behind the user's back.
	handlerWait = 2 * time.Second
	// handlerTimeout bounds one handler, its replies included. What takes long in one has a shorter
	// limit of its own, syncCallTimeout at most, which leaves time to say what went wrong.
	handlerTimeout = syncCallTimeout + time.Minute
	// handlerStopTime is how long shutdown lets handlers finish before it cancels them. They get the
	// rest of coverUpTimeout, which the pipeline's messages have too, to return.
	handlerStopTime = coverUpTimeout - 5*time.Second
)

// interactions runs the router's handlers (commands, autocomplete, components and modals), each in
// its own goroutine: disgo calls listeners one by one on the gateway's read loop, so a slow handler
// would hold up every message and command in every server. Other events stay on that loop, since
// server setup and sync rely on their order.
type interactions struct {
	router *handler.Mux
	log    *slog.Logger

	servers *guildSlots
	all     chan struct{}

	// ctx is every handler's, and waiting that of the ones waiting for their turn.
	ctx, waiting        context.Context
	cancel, stopWaiting context.CancelFunc

	mu sync.Mutex
	// stopped: new interactions are only told that the bot is busy. closed: not even that.
	stopped, closed bool
	wg              sync.WaitGroup
	// late has the answers sent while stopped. They come while stop waits for wg, which can't be
	// added to then.
	late sync.WaitGroup
}

func newInteractions(router *handler.Mux, log *slog.Logger) *interactions {
	d := &interactions{
		router:  router,
		log:     log,
		servers: newGuildSlots(serverHandlers),
		all:     make(chan struct{}, maxHandlers),
	}
	d.ctx, d.cancel = context.WithCancel(context.Background())
	d.waiting, d.stopWaiting = context.WithCancel(d.ctx)
	router.Use(func(next handler.Handler) handler.Handler {
		return func(e *handler.InteractionEvent) error {
			// Cancelling also ends a transaction that a panic left open, which would otherwise keep
			// the only database connection.
			ctx, cancel := context.WithTimeout(d.ctx, handlerTimeout)
			defer cancel()
			e.Ctx = ctx
			return next(e)
		}
	})
	return d
}

// OnEvent starts an interaction's handler, or once stopped its busy answer, and returns at once.
func (d *interactions) OnEvent(event disgobot.Event) {
	e, ok := event.(*events.InteractionCreate)
	if !ok {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	switch {
	case d.closed:
	case d.stopped:
		d.late.Go(func() { d.busy(e, guildOf(e)) })
	default:
		d.wg.Go(func() { d.run(e) })
	}
}

// guildOf is the server an interaction comes from, or 0 outside servers.
func guildOf(e *events.InteractionCreate) snowflake.ID {
	if id := e.GuildID(); id != nil {
		return *id
	}
	return 0
}

// run runs an interaction's handler when it's its turn; a panic in it is logged instead of taking
// the bot down.
func (d *interactions) run(e *events.InteractionCreate) {
	guild := guildOf(e)
	defer func() {
		if r := recover(); r != nil {
			d.log.Error("command handler panicked", slog.String("guild_id", guild.String()),
				slog.Any("panic", r), slog.String("stack", string(debug.Stack())))
		}
	}()
	free, ok := d.turn(guild)
	if !ok {
		d.busy(e, guild)
		return
	}
	defer free()
	d.router.OnEvent(e)
}

// turn waits for a server's turn to run a handler. The server's own slot comes first, so the
// handlers waiting for one of the bot's slots are few from any one server.
func (d *interactions) turn(guild snowflake.ID) (free func(), ok bool) {
	ctx, cancel := context.WithTimeout(d.waiting, handlerWait)
	defer cancel()
	leave, ok := d.servers.take(ctx, guild)
	if !ok {
		return nil, false
	}
	if !takeSlot(ctx, d.all) {
		leave()
		return nil, false
	}
	return func() { <-d.all; leave() }, true
}

// busy answers an interaction whose handler didn't get to run.
func (d *interactions) busy(e *events.InteractionCreate, guild snowflake.ID) {
	d.log.Warn("too many commands at once or shutting down, one wasn't run", slog.String("guild_id", guild.String()))
	if e.Type() == discord.InteractionTypeAutocomplete {
		return // it can't show a message
	}
	// Not a child of d.ctx, which stop cancels while late answers may still be on their way.
	ctx, cancel := context.WithTimeout(context.Background(), handlerWait)
	defer cancel()
	err := e.Respond(discord.InteractionResponseTypeCreateMessage, reply("The agency is busy right now. Try again in a moment."), rest.WithCtx(ctx))
	if err != nil {
		d.log.Warn("could not say the bot is busy", slog.Any("err", safeErr(err)))
	}
}

// stop runs no new interactions and waits for the running handlers, at most coverUpTimeout. Call it
// before stopping sync, so what they changed still goes out. New ones are told that the bot is busy
// until close.
func (d *interactions) stop() {
	d.mu.Lock()
	d.stopped = true
	d.mu.Unlock()
	d.stopWaiting()
	defer d.cancel()

	done := make(chan struct{})
	go func() {
		d.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return
	case <-time.After(handlerStopTime):
		d.log.Warn("shutting down: cancelling the commands still running")
		d.cancel()
	}
	select {
	case <-done:
	case <-time.After(coverUpTimeout - handlerStopTime):
		d.log.Error("shutting down without waiting any longer for a command")
	}
}

// close waits for the last busy answers, which take handlerWait at most. Call it after stop, right
// before closing the client.
func (d *interactions) close() {
	d.mu.Lock()
	d.closed = true
	d.mu.Unlock()
	d.late.Wait()
}

// guildSlots lets a number of things run at once per server.
type guildSlots struct {
	n  int
	mu sync.Mutex
	m  map[snowflake.ID]*guildSlot
}

type guildSlot struct {
	taken chan struct{}
	// users is how many hold a slot or wait for one; without any the server is forgotten.
	users int
}

func newGuildSlots(n int) *guildSlots {
	return &guildSlots{n: n, m: map[snowflake.ID]*guildSlot{}}
}

// take waits for one of the server's slots until ctx is done. Call free to give it back.
func (g *guildSlots) take(ctx context.Context, guild snowflake.ID) (free func(), ok bool) {
	g.mu.Lock()
	s := g.m[guild]
	if s == nil {
		s = &guildSlot{taken: make(chan struct{}, g.n)}
		g.m[guild] = s
	}
	s.users++
	g.mu.Unlock()
	leave := func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		if s.users--; s.users == 0 {
			delete(g.m, guild)
		}
	}
	if !takeSlot(ctx, s.taken) {
		leave()
		return nil, false
	}
	return func() { <-s.taken; leave() }, true
}

// takeSlot takes one of the slots, waiting for it until ctx is done. A free one is taken even then.
func takeSlot(ctx context.Context, slots chan struct{}) bool {
	select {
	case slots <- struct{}{}:
		return true
	default:
	}
	select {
	case slots <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}
