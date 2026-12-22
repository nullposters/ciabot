package bot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/disgoorg/disgo"
	disgobot "github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/handler"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"

	"github.com/nullposters/ciabot/impl/go/internal/config"
	"github.com/nullposters/ciabot/impl/go/internal/store"
)

// answers collects what the handlers answered their interactions with.
type answers struct {
	mu    sync.Mutex
	texts []string
	kinds []discord.InteractionResponseType
}

func (a *answers) respond(kind discord.InteractionResponseType, data discord.InteractionResponseData, _ ...rest.RequestOpt) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.kinds = append(a.kinds, kind)
	switch m := data.(type) {
	case discord.MessageCreate:
		a.texts = append(a.texts, m.Content)
	case discord.MessageUpdate:
		a.texts = append(a.texts, *m.Content)
	}
	return nil
}

func (a *answers) all() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.texts)
}

const (
	typeCommand      = 2
	typeComponent    = 3
	typeAutocomplete = 4
	typeModal        = 5
)

// interaction is an interaction event as the gateway delivers it. data is its type's data.
func interaction(t *testing.T, client *disgobot.Client, a *answers, kind int, guild snowflake.ID, data string) *events.InteractionCreate {
	t.Helper()
	raw := fmt.Sprintf(`{"id":"1","application_id":"2","type":%d,"token":"t","version":1,"guild_id":"%d",
		"channel":{"id":"5","type":0},"member":{"user":{"id":"7","username":"mod"},"permissions":"8","roles":[]},
		"message":{"id":"6","channel_id":"5"},"data":%s}`, kind, guild, data)
	i, err := discord.UnmarshalInteraction([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	return &events.InteractionCreate{GenericEvent: events.NewGenericEvent(client, 0, 0), Interaction: i, Respond: a.respond}
}

func command(name string) string { return fmt.Sprintf(`{"id":"3","type":1,"name":%q}`, name) }

func button(id string) string { return fmt.Sprintf(`{"component_type":2,"custom_id":%q}`, id) }

// testClient is a disgo client that isn't connected to a gateway: tests dispatch its events. Its
// REST calls go to api.
func testClient(t *testing.T, api http.HandlerFunc, opts ...disgobot.ConfigOpt) *disgobot.Client {
	t.Helper()
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	client, err := disgo.New("MTIz.made.up", append(opts,
		disgobot.WithLogger(slog.New(slog.DiscardHandler)),
		disgobot.WithRestClientConfigOpts(rest.WithURL(srv.URL)))...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close(context.Background()) })
	return client
}

func soon(t *testing.T, what string, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out: %s", what)
	}
}

// While handlers of each kind are stuck, messages and other commands go on, and other events are
// still handled one by one, in order.
func TestSlowHandlersHoldUpNothing(t *testing.T) {
	release, quick := make(chan struct{}), make(chan struct{})
	var started sync.WaitGroup
	started.Add(4)
	stuck := func() error { started.Done(); <-release; return nil }
	r := handler.New()
	r.Command("/slow", func(*handler.CommandEvent) error { return stuck() })
	r.Autocomplete("/slow", func(*handler.AutocompleteEvent) error { return stuck() })
	r.Component("/slow", func(*handler.ComponentEvent) error { return stuck() })
	r.Modal("/slow", func(*handler.ModalEvent) error { return stuck() })
	r.Command("/quick", func(*handler.CommandEvent) error { close(quick); return nil })
	d := newInteractions(r, slog.New(slog.DiscardHandler))

	var order []string
	client := testClient(t, http.NotFound, disgobot.WithEventListeners(d),
		disgobot.WithEventListenerFunc(func(*events.Ready) { order = append(order, "ready") }),
		disgobot.WithEventListenerFunc(func(*events.GuildReady) {
			time.Sleep(10 * time.Millisecond) // a listener that ran in its own goroutine would come late
			order = append(order, "guild")
		}),
		disgobot.WithEventListenerFunc(func(*events.GuildMessageCreate) { order = append(order, "message") }))

	dispatched := make(chan struct{})
	go func() {
		defer close(dispatched)
		var a answers
		send := client.EventManager.DispatchEvent
		send(interaction(t, client, &a, typeCommand, 1, command("slow")))
		send(interaction(t, client, &a, typeAutocomplete, 1, command("slow")))
		send(interaction(t, client, &a, typeComponent, 1, button("/slow")))
		send(interaction(t, client, &a, typeModal, 1, `{"custom_id":"/slow","components":[]}`))
		started.Wait()
		send(&events.Ready{GenericEvent: events.NewGenericEvent(client, 0, 0)})
		send(&events.GuildReady{GenericGuild: &events.GenericGuild{GenericEvent: events.NewGenericEvent(client, 0, 0)}})
		send(&events.GuildMessageCreate{GenericGuildMessage: &events.GenericGuildMessage{GenericEvent: events.NewGenericEvent(client, 0, 0)}})
		send(interaction(t, client, &a, typeCommand, 1, command("quick")))
	}()
	soon(t, "a stuck handler holds up the gateway loop", dispatched)
	soon(t, "a stuck handler holds up another command", quick)
	if want := []string{"ready", "guild", "message"}; !slices.Equal(order, want) {
		t.Errorf("events handled as %v, want %v", order, want)
	}
	close(release)
	d.stop()
}

// A server with too many commands at once gets no more than its share, and the rest of its
// commands are answered but not run, however late their turn would come.
func TestOneServerCantStarveOthers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		var running, ran atomic.Int32
		r := handler.New()
		r.Command("/slow", func(e *handler.CommandEvent) error {
			ran.Add(1)
			running.Add(1)
			defer running.Add(-1)
			<-release
			return e.CreateMessage(reply("done"))
		})
		r.Autocomplete("/slow", func(*handler.AutocompleteEvent) error { ran.Add(1); return nil })
		r.Command("/quick", func(e *handler.CommandEvent) error { return e.CreateMessage(reply("quick")) })
		d := newInteractions(r, slog.New(slog.DiscardHandler))

		var busy, other answers
		for range 3 * maxHandlers {
			d.OnEvent(interaction(t, nil, &busy, typeCommand, 1, command("slow")))
		}
		d.OnEvent(interaction(t, nil, &busy, typeAutocomplete, 1, command("slow")))
		synctest.Wait()
		if n := running.Load(); n != serverHandlers {
			t.Errorf("%d handlers of one server run at once, want %d", n, serverHandlers)
		}
		d.OnEvent(interaction(t, nil, &other, typeCommand, 2, command("quick")))
		synctest.Wait()
		if got := other.all(); !slices.Equal(got, []string{"quick"}) {
			t.Errorf("another server's command answered %q", got)
		}

		time.Sleep(handlerWait)
		synctest.Wait()
		if got := busy.all(); len(got) != 3*maxHandlers-serverHandlers || !strings.HasPrefix(got[0], "The agency is busy") {
			t.Errorf("%d answers while the server is busy, want %d: %.1q", len(got), 3*maxHandlers-serverHandlers, got)
		}
		close(release)
		d.stop()
		if n := ran.Load(); n != serverHandlers {
			t.Errorf("%d handlers ran, want %d: one ran after its user was told the bot is busy", n, serverHandlers)
		}
		if len(d.servers.m) != 0 || len(d.all) != 0 {
			t.Errorf("%d servers and %d slots still held", len(d.servers.m), len(d.all))
		}
	})
}

func TestHandlersAreBoundedInAll(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		var running atomic.Int32
		r := handler.New()
		r.Command("/slow", func(*handler.CommandEvent) error { running.Add(1); <-release; return nil })
		d := newInteractions(r, slog.New(slog.DiscardHandler))
		var a answers
		for i := range 2 * maxHandlers {
			d.OnEvent(interaction(t, nil, &a, typeCommand, snowflake.ID(i+1), command("slow")))
		}
		synctest.Wait()
		if n := running.Load(); n != maxHandlers {
			t.Errorf("%d handlers run at once, want %d", n, maxHandlers)
		}
		// A turn that comes in time is taken.
		close(release)
		synctest.Wait()
		d.stop()
		if n := running.Load(); n != 2*maxHandlers {
			t.Errorf("%d handlers ran, want the ones waiting to follow", n)
		}
	})
}

// A command that finds the bot's slots taken gives its server's slot back.
func TestCommandsTurnedAwayHoldNoSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		r := handler.New()
		r.Command("/slow", func(*handler.CommandEvent) error { <-release; return nil })
		d := newInteractions(r, slog.New(slog.DiscardHandler))
		var a answers
		for i := range maxHandlers + 5 {
			d.OnEvent(interaction(t, nil, &a, typeCommand, snowflake.ID(i+1), command("slow")))
		}
		time.Sleep(2 * handlerWait)
		if n := len(a.all()); n != 5 {
			t.Errorf("%d commands were told the bot is busy, want 5", n)
		}
		if n := len(d.servers.m); n != maxHandlers {
			t.Errorf("%d servers hold a slot, want the %d whose command runs", n, maxHandlers)
		}
		close(release)
		d.stop()
		if n := len(d.servers.m); n != 0 {
			t.Errorf("%d servers still hold a slot", n)
		}
	})
}

// A panic is logged, and leaves nothing locked: not the server's slot, nor the only database
// connection.
func TestPanicInHandler(t *testing.T) {
	st := openTestStore(t)
	var logs bytes.Buffer
	r := handler.New()
	r.Command("/panic", func(e *handler.CommandEvent) error {
		_, err := st.UpdateSettings(e.Ctx, *e.GuildID(), func(*store.Settings) error { panic("kaboom") })
		return err
	})
	fine := make(chan error, 1)
	r.Command("/fine", func(e *handler.CommandEvent) error {
		_, err := st.UpdateSettings(e.Ctx, *e.GuildID(), func(s *store.Settings) error { s.BaseChance = 12; return nil })
		fine <- err
		return nil
	})
	d := newInteractions(r, slog.New(slog.NewTextHandler(&logs, nil)))
	var a answers
	for range serverHandlers + 1 {
		d.OnEvent(interaction(t, nil, &a, typeCommand, 1, command("panic")))
	}
	// All of them first: /fine can overtake the one that waits for a slot, and stop would then turn
	// that one away.
	panicked := make(chan struct{})
	go func() { d.wg.Wait(); close(panicked) }()
	soon(t, "a command after a panic never got its turn", panicked)
	d.OnEvent(interaction(t, nil, &a, typeCommand, 1, command("fine")))
	select {
	case err := <-fine:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a command after a panic never finished")
	}
	d.stop()
	if n := strings.Count(logs.String(), "command handler panicked"); n != serverHandlers+1 || !strings.Contains(logs.String(), "kaboom") {
		t.Errorf("%d panics logged, want %d:\n%s", n, serverHandlers+1, logs.String())
	}
}

func TestStopWaitsForHandlers(t *testing.T) {
	const slow, stuck, deaf = "slow", "stuck", "deaf"
	for _, tt := range []struct {
		handler string
		want    time.Duration
	}{
		{slow, 20 * time.Second},  // finishes by itself
		{stuck, handlerStopTime},  // finishes when it's cancelled
		{deaf, coverUpTimeout},    // doesn't even then
		{"none", 0 * time.Second}, // nothing runs
	} {
		t.Run(tt.handler, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var ran atomic.Int32
				ended := make(chan error, serverHandlers)
				r := handler.New()
				r.Command("/slow", func(e *handler.CommandEvent) error { time.Sleep(20 * time.Second); ended <- e.Ctx.Err(); return nil })
				r.Command("/stuck", func(e *handler.CommandEvent) error { <-e.Ctx.Done(); ended <- e.Ctx.Err(); return nil })
				r.Command("/deaf", func(*handler.CommandEvent) error { time.Sleep(10 * time.Minute); return nil })
				r.Command("/count", func(*handler.CommandEvent) error { ran.Add(1); return nil })
				d := newInteractions(r, slog.New(slog.DiscardHandler))
				var a answers
				if tt.handler != "none" {
					for range serverHandlers {
						d.OnEvent(interaction(t, nil, &a, typeCommand, 1, command(tt.handler)))
					}
					synctest.Wait()
					// This one waits for its turn. It must not start once the bot is stopping.
					d.OnEvent(interaction(t, nil, &a, typeCommand, 1, command("count")))
					synctest.Wait()
				}
				start := time.Now()
				d.stop()
				if got := time.Since(start); got != tt.want {
					t.Errorf("stop took %v, want %v", got, tt.want)
				}
				if n := ran.Load(); n != 0 {
					t.Errorf("%d handlers started while stopping", n)
				}
				close(ended)
				for err := range ended {
					if tt.handler == slow && err != nil {
						t.Errorf("a handler that finishes in time was cancelled: %v", err)
					}
					if tt.handler == stuck && !errors.Is(err, context.Canceled) {
						t.Errorf("the stuck handler ended with %v", err)
					}
				}
				time.Sleep(10 * time.Minute) // let the deaf ones go
			})
		})
	}
}

// Until the gateway closes, commands that come too late to run are answered, and nothing stops those
// answers halfway.
func TestCommandsWhileStoppingAreAnswered(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var ran atomic.Int32
		r := handler.New()
		r.Command("/slow", func(*handler.CommandEvent) error { time.Sleep(20 * time.Second); return nil })
		r.Command("/count", func(*handler.CommandEvent) error { ran.Add(1); return nil })
		d := newInteractions(r, slog.New(slog.DiscardHandler))
		var a answers
		late := func() {
			e := interaction(t, nil, &a, typeCommand, 2, command("count"))
			e.Respond = func(kind discord.InteractionResponseType, data discord.InteractionResponseData, opts ...rest.RequestOpt) error {
				ctx := requestCtx(opts)
				select {
				case <-time.After(time.Second):
					return a.respond(kind, data)
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			d.OnEvent(e)
		}
		d.OnEvent(interaction(t, nil, &a, typeCommand, 1, command("slow")))
		stopped := make(chan struct{})
		go func() { d.stop(); close(stopped) }()
		synctest.Wait()
		late() // while a handler is still running
		time.Sleep(19500 * time.Millisecond)
		late() // stop returns before this one is answered
		<-stopped
		late() // while sync sends what's left
		d.close()
		if got := a.all(); len(got) != 3 || slices.ContainsFunc(got, func(s string) bool { return !strings.Contains(s, "busy") }) {
			t.Errorf("answers = %q, want all 3 to say the bot is busy", got)
		}
		if n := ran.Load(); n != 0 {
			t.Errorf("%d handlers started while stopping", n)
		}
		late() // the client is closing: there's nothing to answer with
		time.Sleep(time.Minute)
		if got := a.all(); len(got) != 3 {
			t.Errorf("answers = %q, want none after close", got)
		}
	})
}

// Mods who change one server's settings and tallies at the same time all get their change.
func TestCommandsAtOnceLoseNoChanges(t *testing.T) {
	st := openTestStore(t)
	log := slog.New(slog.DiscardHandler)
	if _, err := st.EnsureGuild(t.Context(), testGuild); err != nil {
		t.Fatal(err)
	}
	d := newInteractions(router(st, log, config.DossiersRoster, nil, nil, ""), log)
	var a answers
	for i := range serverHandlers {
		group, sub, options := "words", "add", fmt.Sprintf(`{"name":"text","type":3,"value":"word%d"}`, i)
		if i%2 == 1 {
			group, sub, options = "tally", "words-add", fmt.Sprintf(`{"name":"tally","type":3,"value":"js"},{"name":"words","type":3,"value":"word%d"}`, i)
		}
		d.OnEvent(interaction(t, nil, &a, typeCommand, testGuild, fmt.Sprintf(
			`{"id":"3","type":1,"name":"cia-admin","options":[{"name":%q,"type":2,"options":[{"name":%q,"type":1,"options":[%s]}]}]}`, group, sub, options)))
	}
	d.stop()
	if got := a.all(); len(got) != serverHandlers || slices.ContainsFunc(got, func(s string) bool { return !strings.HasPrefix(s, "Added ") }) {
		t.Errorf("answers = %q", got)
	}
	s, err := st.Settings(t.Context(), testGuild)
	if err != nil {
		t.Fatal(err)
	}
	js, err := st.Tally(t.Context(), testGuild, "js")
	if err != nil {
		t.Fatal(err)
	}
	for i := range serverHandlers {
		words := s.Words
		if i%2 == 1 {
			words = js.Words
		}
		if findWord(words, fmt.Sprintf("word%d", i)) < 0 {
			t.Errorf("word%d was lost", i)
		}
	}
}

// Import pressed again, or Cancel, while an import runs: it's imported once, and neither press
// covers up how it went.
func TestImportButtonsPressedWhileImporting(t *testing.T) {
	st := openTestStore(t)
	var mu sync.Mutex
	var edits []string
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		edits = append(edits, string(body))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"id":"6","channel_id":"5"}`)
	})
	log := slog.New(slog.DiscardHandler)
	a := newAdmin(st, log, "")
	importing, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	id := a.pending.add(pendingImport{userID: 7, expires: time.Now().Add(time.Hour), im: importer{
		st: st, guildID: testGuild, name: "f", content: []byte("format = 1\nenabled = false\nchannel_mode = \"allow\"\nchannels = [9]\n"),
		hasChannel: func(snowflake.ID) bool {
			once.Do(func() { close(importing) })
			<-release
			return true
		},
	}}, time.Now())
	r := handler.New()
	r.Component("/import-confirm/{id}", a.confirmImport)
	r.Component("/import-cancel/{id}", a.cancelImport)
	d := newInteractions(r, log)

	var first, later answers
	d.OnEvent(interaction(t, client, &first, typeComponent, testGuild, button("/import-confirm/"+id)))
	soon(t, "the import never started", importing)
	pressed := newInteractions(r, log)
	pressed.OnEvent(interaction(t, client, &later, typeComponent, testGuild, button("/import-confirm/"+id)))
	pressed.OnEvent(interaction(t, client, &later, typeComponent, testGuild, button("/import-cancel/"+id)))
	pressed.stop()
	if want := []discord.InteractionResponseType{discord.InteractionResponseTypeDeferredUpdateMessage, discord.InteractionResponseTypeDeferredUpdateMessage}; !slices.Equal(later.kinds, want) {
		t.Errorf("the later presses answered %v %q, want them to leave the message alone", later.kinds, later.texts)
	}
	close(release)
	d.stop()
	if len(edits) != 1 || !strings.Contains(edits[0], "Imported **f**") {
		t.Errorf("the message was edited to %q, want the import's result once", edits)
	}
	if s, err := st.Settings(t.Context(), testGuild); err != nil || s.Enabled {
		t.Errorf("enabled = %t, %v; want the file's", s.Enabled, err)
	}
}

// If Discord refuses the answer to a press, nothing was done and the buttons work again.
func TestImportButtonsWorkAfterAFailedAnswer(t *testing.T) {
	for _, tt := range []struct{ first, second, want string }{
		{"confirm", "confirm", "Imported **f**"},
		{"confirm", "cancel", "Not imported"},
		{"cancel", "confirm", "Imported **f**"},
	} {
		t.Run(tt.first+" then "+tt.second, func(t *testing.T) {
			st := openTestStore(t)
			var got answers
			client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				var m discord.MessageUpdate
				if err := json.NewDecoder(r.Body).Decode(&m); err != nil || m.Content == nil {
					t.Errorf("edit = %+v, %v", m, err)
				} else {
					got.respond(0, m)
				}
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, `{"id":"6","channel_id":"5"}`)
			})
			a := newAdmin(st, slog.New(slog.DiscardHandler), "")
			id := a.pending.add(pendingImport{userID: 7, expires: time.Now().Add(time.Hour), im: importer{
				st: st, guildID: testGuild, name: "f", content: []byte("format = 1\nenabled = false\n"),
			}}, time.Now())
			r := handler.New()
			r.Component("/import-confirm/{id}", a.confirmImport)
			r.Component("/import-cancel/{id}", a.cancelImport)

			first := interaction(t, client, &got, typeComponent, testGuild, button("/import-"+tt.first+"/"+id))
			first.Respond = func(discord.InteractionResponseType, discord.InteractionResponseData, ...rest.RequestOpt) error {
				return errors.New("unknown interaction")
			}
			r.OnEvent(first)
			if s, err := st.Settings(t.Context(), testGuild); err != nil || !s.Enabled {
				t.Errorf("after the failed answer: enabled = %t, %v; want it unchanged", s.Enabled, err)
			}
			r.OnEvent(interaction(t, client, &got, typeComponent, testGuild, button("/import-"+tt.second+"/"+id)))
			if texts := got.all(); len(texts) != 1 || !strings.Contains(texts[0], tt.want) {
				t.Errorf("answers = %q, want one with %q", texts, tt.want)
			}
			if s, err := st.Settings(t.Context(), testGuild); err != nil || s.Enabled != (tt.second == "cancel") {
				t.Errorf("after the second press: enabled = %t, %v", s.Enabled, err)
			}
		})
	}
}

// An expired import says so, however often its buttons are pressed.
func TestExpiredImportSaysSo(t *testing.T) {
	a := newAdmin(openTestStore(t), slog.New(slog.DiscardHandler), "")
	id := a.pending.add(pendingImport{userID: 7, expires: time.Now().Add(-time.Second)}, time.Now())
	r := handler.New()
	r.Component("/import-confirm/{id}", a.confirmImport)
	d := newInteractions(r, slog.New(slog.DiscardHandler))
	var got answers
	for range 2 {
		d.OnEvent(interaction(t, nil, &got, typeComponent, testGuild, button("/import-confirm/"+id)))
	}
	d.stop()
	if texts := got.all(); len(texts) != 2 || !strings.Contains(texts[0], "expired") || !strings.Contains(texts[1], "expired") {
		t.Errorf("answers = %q, want both to say it has expired", texts)
	}
}

// One server's dossier commands run one by one, and don't wait for another server's.
func TestDossierAdminRunsAloneInItsServer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := &dossierCommands{admins: newGuildSlots(1)}
		release := make(chan struct{})
		go c.alone(context.Background(), 1, func() (string, error) { <-release; return "", nil })
		synctest.Wait()
		if got, err := c.alone(context.Background(), 2, func() (string, error) { return "other", nil }); got != "other" || err != nil {
			t.Errorf("another server's command = %q, %v", got, err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), dossierCommandTimeout)
		defer cancel()
		_, err := c.alone(ctx, 1, func() (string, error) { t.Error("two ran at once"); return "", nil })
		wantUserError(t, err, "Another dossier command is still running")
		close(release)
		synctest.Wait()
		if got, err := c.alone(context.Background(), 1, func() (string, error) { return "next", nil }); got != "next" || err != nil {
			t.Errorf("the next command = %q, %v", got, err)
		}
	})
}
