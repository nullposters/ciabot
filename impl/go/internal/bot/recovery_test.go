package bot

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	disgobot "github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/cache"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"

	"github.com/nullposters/ciabot/impl/go/internal/config"
	"github.com/nullposters/ciabot/impl/go/internal/dossiertopics"
	"github.com/nullposters/ciabot/impl/go/internal/media"
	"github.com/nullposters/ciabot/impl/go/internal/store"
)

// --- the original's delete, in every order of answers ---

// fate is how a request goes: answered (the zero value), refused, or without an answer, and then it may
// still be carried out later.
type fate struct {
	refused, silent bool
	fast            bool          // silent: a server error at once instead of a timeout
	lands           time.Duration // silent: when it's carried out; -1 is never
}

// fates are all ways a delete can go.
func fates() []fate {
	all := []fate{{}, {refused: true}}
	for _, fast := range []bool{true, false} {
		for _, lands := range []time.Duration{-1, 0, 3 * time.Second, 8 * time.Second, 15 * time.Second, 30 * time.Second, time.Minute} {
			all = append(all, fate{silent: true, fast: fast, lands: lands})
		}
	}
	return all
}

// fatefulAPI is a Discord whose deletes and lookups go as told, and which knows when the original and
// the replay disappear.
type fatefulAPI struct {
	*fakeAPI
	t                 *testing.T
	deletes, looks    []fate // the first is next
	back              fate
	originalEnd       time.Time // zero while it stays
	replayEnd         time.Time
	secondLook, taken time.Time
	lookCount         int
	lastDelete        time.Time
}

func passed(end time.Time) bool { return !end.IsZero() && !time.Now().Before(end) }

// request plays out one request against the message that ends at end; end is nil for a lookup.
func (f *fatefulAPI) request(how fate, end *time.Time, isGone bool, opts []rest.RequestOpt) error {
	ctx := requestCtx(opts)
	if by, ok := ctx.Deadline(); !ok || ctx.Err() != nil || time.Until(by) != cleanupTimeout {
		f.t.Errorf("a cleanup request doesn't have its own %v: err %v, left %v", cleanupTimeout, ctx.Err(), time.Until(by))
	}
	switch {
	case how.refused:
		return discordErr(rest.JSONErrorCodeLackPermissionsToPerformAction)
	case !how.silent && isGone:
		return discordErr(rest.JSONErrorCodeUnknownMessage)
	case !how.silent:
		if end != nil {
			*end = time.Now()
		}
		return nil
	}
	if end != nil && how.lands >= 0 {
		if at := time.Now().Add(how.lands); end.IsZero() || at.Before(*end) {
			*end = at
		}
	}
	if how.fast {
		return &rest.Error{Response: &http.Response{StatusCode: http.StatusGatewayTimeout}}
	}
	return lost(ctx)
}

func (f *fatefulAPI) DeleteMessage(_, _ snowflake.ID, opts ...rest.RequestOpt) error {
	how := f.deletes[0]
	f.deletes = f.deletes[1:]
	f.lastDelete = time.Now()
	return f.request(how, &f.originalEnd, passed(f.originalEnd), opts)
}

func (f *fatefulAPI) GetMessage(ch, id snowflake.ID, opts ...rest.RequestOpt) (*discord.Message, error) {
	how := f.looks[f.lookCount]
	if f.lookCount++; f.lookCount == 2 {
		f.secondLook = time.Now()
	}
	if err := f.request(how, nil, passed(f.originalEnd), opts); err != nil {
		return nil, err
	}
	return &discord.Message{ID: id, ChannelID: ch}, nil
}

func (f *fatefulAPI) DeleteWebhookMessage(_ snowflake.ID, _ string, _, _ snowflake.ID, opts ...rest.RequestOpt) error {
	f.taken = time.Now()
	return f.request(f.back, &f.replayEnd, passed(f.replayEnd), opts)
}

// The text is never posted twice, and never lost but to a delete that lands after the second look. The
// replay isn't touched before that look, so a bot killed at any time leaves the text there too.
func TestEveryOrderOfDeletesKeepsTheText(t *testing.T) {
	looks := []fate{{}, {silent: true, fast: true, lands: -1}, {silent: true, lands: -1}}
	orders, lateLosses := 0, 0
	check := func(first, second, look1, look2, back fate, shutdown bool) {
		orders++
		name := fmt.Sprintf("deletes %+v %+v, looks %+v %+v, take-back %+v, shutdown %v", first, second, look1, look2, back, shutdown)
		synctest.Test(t, func(t *testing.T) {
			h, links := newReplaceHarness(t)
			f := &fatefulAPI{fakeAPI: h.api, t: t, deletes: []fate{first, second}, looks: []fate{look1, look2}, back: back}
			h.p.api = f
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if shutdown {
				h.p.webhooks = cancelOnPut{h.webhooks, cancel} // the message's time is up right after
			}
			h.p.handle(ctx, incoming{GuildID: testGuild, Message: message("https://x.com/a/status/1")})
			out := h.outcomes[0]
			time.Sleep(5 * time.Minute)

			original, replay := f.originalEnd.IsZero(), f.replayEnd.IsZero()
			if len(h.api.executes) != 1 {
				t.Errorf("%s: posted %d times", name, len(h.api.executes))
			}
			if !original && !replay {
				lateLosses++
				if !f.originalEnd.After(f.secondLook) || f.originalEnd.Sub(f.lastDelete) < settleTime {
					t.Errorf("%s: lost the text", name)
				}
			}
			if first.silent && !f.taken.IsZero() && (f.lookCount != 2 || f.taken.Before(f.lastDelete.Add(settleTime))) {
				t.Errorf("%s: took the replay back too soon", name)
			}
			if out.Replay != nil && (original || !replay) {
				t.Errorf("%s: reported as replaced, original there %v, replay there %v", name, original, replay)
			}
			if original && replay && !out.MaybeFixed {
				t.Errorf("%s: both are there, and the links would go out again", name)
			}
			if original && replay && !look1.silent && !look2.silent && !back.silent && !back.refused {
				t.Errorf("%s: both stay although Discord answered in the end", name)
			}
			if out.MaybeFixed && len(links.replies) != 0 {
				t.Errorf("%s: the links went out next to the replay", name)
			}
		})
	}
	for _, shutdown := range []bool{false, true} {
		for _, first := range fates() {
			if !first.silent {
				for _, back := range fates() {
					check(first, fate{}, fate{}, fate{}, back, shutdown)
				}
				continue
			}
			for _, second := range fates() {
				for _, look1 := range looks[1:] { // no answer, so nothing comes after it
					check(first, second, look1, fate{}, fate{}, shutdown)
				}
				for _, look2 := range looks {
					for _, back := range fates() {
						check(first, second, fate{}, look2, back, shutdown)
					}
				}
			}
		}
	}
	t.Logf("%d orders, %d lose the text to a delete that lands after the second look", orders, lateLosses)
}

// cancelOnPut ends the message's context when the webhook is stored, right before the replay goes out.
type cancelOnPut struct {
	webhookCache
	cancel context.CancelFunc
}

func (c cancelOnPut) PutWebhook(ctx context.Context, w store.Webhook) error {
	defer c.cancel()
	return c.webhookCache.PutWebhook(ctx, w)
}

// --- a replay that was never sent ---

// realPosts posts replays through a real REST client.
type realPosts struct {
	*fakeAPI
	r rest.Rest
}

func (p realPosts) CreateWebhookMessage(id snowflake.ID, token string, m discord.WebhookMessageCreate, params rest.CreateWebhookMessageParams, opts ...rest.RequestOpt) (*discord.Message, error) {
	return p.r.CreateWebhookMessage(id, token, m, params, opts...)
}

func TestRateLimitedReplayKeepsItsLinks(t *testing.T) {
	var posts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		posts.Add(1)
		w.Header().Set("X-RateLimit-Bucket", "b")
		w.Header().Set("Via", "1.1 google")
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"message":"You are being rate limited.","retry_after":60}`)
	}))
	defer srv.Close()
	opts := append(restClientOpts(slog.New(slog.DiscardHandler)), rest.WithURL(srv.URL))
	h, api := newReplaceHarness(t)
	h.p.api = realPosts{h.api, rest.New(rest.NewClient("made-up", opts...))}
	h.webhooks.m[testChannel] = store.Webhook{ChannelID: testChannel, ID: 77, Token: "made-up"}

	for range 2 {
		ctx, cancel := context.WithTimeout(t.Context(), coverUpTimeout)
		h.p.handle(ctx, incoming{GuildID: testGuild, Message: message("https://x.com/a/status/1")})
		cancel()
	}

	if posts.Load() != 1 || len(api.replies) != 2 {
		t.Errorf("posts %d, link replies %d; want 1 refused post and both messages' links", posts.Load(), len(api.replies))
	}
}

func TestOnlyUnsentRequestsCountAsRefused(t *testing.T) {
	if !refused(fmt.Errorf("x: %w: %w", errNotSent, context.DeadlineExceeded)) {
		t.Error("a request that was never sent may have been done")
	}
	if refused(context.DeadlineExceeded) {
		t.Error("a request without an answer counts as refused")
	}
}

func TestClientsUseTheBotsRESTSetup(t *testing.T) {
	client, err := newClient(base64.RawStdEncoding.EncodeToString([]byte("5000"))+".a.b", slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	if client.Logger.Handler() != slog.DiscardHandler { // the bot's redacts webhook tokens
		t.Error("disgo doesn't log through the given logger")
	}
	if l, ok := client.Rest.RateLimiter().(sendLimiter); !ok {
		t.Errorf("rate limiter is %T", l)
	}
	if tr, ok := client.Rest.HTTPClient().Transport.(restTransport); !ok {
		t.Errorf("HTTP transport is %T", tr)
	}

	// The bot itself can't be started here, so make sure that it gets its client from newClient too.
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range files {
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if name != "resthttp.go" && !strings.HasSuffix(name, "_test.go") && strings.Contains(string(src), "disgo.New(") {
			t.Errorf("%s makes a client without newClient", name)
		}
	}
}

// Stopping the bot waits for a cleanup that's looking whether a delete landed.
func TestStopWaitsForTheCleanup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "test.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		if err := st.SaveSettings(t.Context(), testGuild, testSettings()); err != nil {
			t.Fatal(err)
		}
		f := &fatefulAPI{fakeAPI: &fakeAPI{nextHook: 500}, t: t, looks: []fate{{}, {}},
			deletes: []fate{{silent: true, fast: true, lands: -1}, {silent: true, fast: true, lands: -1}}}
		client := &disgobot.Client{ApplicationID: testApp, Rest: stubRest{api: f}, Caches: cache.New()}
		client.EventManager = disgobot.NewEventManager(client)
		ctx, cancel := context.WithCancel(t.Context())
		stop := startPipeline(ctx, client, st, nil, slog.New(slog.DiscardHandler), config.Config{}, nil, nil)
		client.EventManager.DispatchEvent(&events.GuildMessageCreate{GenericGuildMessage: &events.GenericGuildMessage{
			GenericEvent: events.NewGenericEvent(client, 0, 0), GuildID: testGuild, Message: message("a bomb"),
		}})
		time.Sleep(2*retryWait + settleTime/2) // in the wait before the second look
		stopped := time.Now()
		cancel()
		stop()
		if !f.lastDelete.Before(stopped) || !f.secondLook.After(stopped) || !f.taken.After(stopped) {
			t.Errorf("stopped at %v: last delete %v, second look %v, taken back %v; want the cleanup to go on and finish",
				stopped, f.lastDelete, f.secondLook, f.taken)
		}
	})
}

// stubRest answers the pipeline's requests from api, and has no other.
type stubRest struct {
	rest.Rest
	api *fatefulAPI
}

func (s stubRest) GetChannel(id snowflake.ID, _ ...rest.RequestOpt) (discord.Channel, error) {
	var ch discord.UnmarshalChannel
	err := json.Unmarshal(fmt.Appendf(nil, `{"id":%q,"type":0,"guild_id":%q,"name":"general"}`, id, testGuild), &ch)
	return ch.Channel, err
}

func (s stubRest) GetWebhooks(ch snowflake.ID, opts ...rest.RequestOpt) ([]discord.Webhook, error) {
	return s.api.GetWebhooks(ch, opts...)
}

func (s stubRest) CreateWebhook(ch snowflake.ID, c discord.WebhookCreate, opts ...rest.RequestOpt) (*discord.IncomingWebhook, error) {
	return s.api.CreateWebhook(ch, c, opts...)
}

func (s stubRest) CreateWebhookMessage(id snowflake.ID, token string, m discord.WebhookMessageCreate, params rest.CreateWebhookMessageParams, opts ...rest.RequestOpt) (*discord.Message, error) {
	return s.api.CreateWebhookMessage(id, token, m, params, opts...)
}

func (s stubRest) DeleteWebhookMessage(id snowflake.ID, token string, m, thread snowflake.ID, opts ...rest.RequestOpt) error {
	return s.api.DeleteWebhookMessage(id, token, m, thread, opts...)
}

func (s stubRest) DeleteMessage(ch, m snowflake.ID, opts ...rest.RequestOpt) error {
	return s.api.DeleteMessage(ch, m, opts...)
}

func (s stubRest) GetMessage(ch, m snowflake.ID, opts ...rest.RequestOpt) (*discord.Message, error) {
	return s.api.GetMessage(ch, m, opts...)
}

// --- a webhook moved to a forum ---

func TestWebhookMovedToAForumIsReplaced(t *testing.T) {
	h := newHarness(t, allPerms())
	h.webhooks.m[testChannel] = store.Webhook{ChannelID: testChannel, ID: 77, Token: "moved-token"}
	h.api.executeErrs = []error{discordErr(rest.JSONErrorCodeWebhooksPostedToForumChannelsMustHaveThreadNameOrID)}

	out := h.run(message("a bomb"))

	if out.Replay == nil || h.api.executes[1].WebhookID != 501 || h.webhooks.m[testChannel].ID != 501 {
		t.Errorf("outcome %+v, cached %v; want a replay through a new webhook", out, h.webhooks.m[testChannel])
	}
}

// --- the topic model's time ---

func TestTopicModelGetsItsFullTime(t *testing.T) {
	dir, err := os.MkdirTemp("", "cia") // t.TempDir's path is too long for a socket
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "s")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		c, err := l.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		_, _ = bufio.NewReader(c).ReadString('\n')
		time.Sleep(2300 * time.Millisecond)
		fmt.Fprintln(c, `{"version":1,"state":"ready","scores":[1],"rank":[]}`)
	}()

	m := newTopicModel(path, slog.New(slog.DiscardHandler))
	if _, ok := m.analyze(t.Context(), "my kitten bit me", []dossiertopics.Topic{{Name: "pets", Examples: []string{"cat"}}}, nil); !ok {
		t.Error("given up on an answer after 2.3 s")
	}
}

// --- the tally after a slow cover-up ---

// ctxTallies fails like the store does when its context has ended.
type ctxTallies struct{ *fakeTallies }

func (c ctxTallies) Tallies(ctx context.Context, g snowflake.ID) ([]store.Tally, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return c.fakeTallies.Tallies(ctx, g)
}

func (c ctxTallies) Increment(ctx context.Context, g snowflake.ID, tally string, u snowflake.ID, at time.Time, m snowflake.ID) (int, bool, error) {
	if err := ctx.Err(); err != nil {
		return 0, false, err
	}
	return c.fakeTallies.Increment(ctx, g, tally, u, at, m)
}

func TestTallyCountsWhenTheMessagesTimeIsUp(t *testing.T) {
	f := &fakeTallies{counted: true, tallies: []store.Tally{
		{Name: "word", Words: []store.Word{{Text: "kitten"}}, Reaction: "👍"},
		{Name: "topic", Topic: []string{"cat"}, Reaction: "👍"},
	}}
	c := &tallyCounter{tallies: ctxTallies{f}, api: &fakeReactions{}, now: time.Now, log: slog.New(slog.DiscardHandler),
		model: fakeModel(&fakeAnalyzer{scores: map[string]float64{"topic": 1}, delay: time.Millisecond})}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	c.hook(ctx, incoming{GuildID: testGuild, Message: message("my kitten bit me")}, outcome{})

	if len(f.incs) != 2 {
		t.Errorf("counted %v, want both tallies", f.incs)
	}
}

// --- tools ---

func TestReencodeRunsAlone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, _ := newUploadHarness(uploadPerms())
		h.f.slot, h.f.tools = make(chan struct{}, maxUploads), newToolGate(maxUploads)
		var mu sync.Mutex
		fetching, encoding, mostFetching := 0, 0, 0
		enter := func(n *int) func() {
			mu.Lock()
			defer mu.Unlock()
			*n++
			mostFetching = max(mostFetching, fetching)
			if encoding > 1 || (encoding == 1 && fetching > 0) {
				t.Errorf("%d re-encodes and %d fetches at once", encoding, fetching)
			}
			return func() { mu.Lock(); defer mu.Unlock(); *n-- }
		}
		h.f.videos = videosFunc(func(_ context.Context, url string) (*media.Video, error) {
			defer enter(&fetching)()
			time.Sleep(10 * time.Second)
			if !strings.Contains(url, "big") {
				return &media.Video{Name: "v.mp4", Data: []byte(url)}, nil
			}
			return nil, &fakeOffer{cause: media.ErrTooBig, run: func(context.Context) (*media.Video, error) {
				defer enter(&encoding)()
				time.Sleep(20 * time.Second)
				return reencoded(), nil
			}}
		})
		var wg sync.WaitGroup
		for i, link := range []string{"big1", "big2", "small1", "small2"} {
			wg.Go(func() {
				time.Sleep(time.Duration(i) * time.Millisecond)
				h.f.hook(context.Background(), incoming{GuildID: testGuild + snowflake.ID(i), Message: message("https://instagram.com/reel/" + link)}, outcome{})
			})
		}
		wg.Wait()
		if mostFetching != maxUploads {
			t.Errorf("at most %d fetches at once, want %d", mostFetching, maxUploads)
		}
		videos := 0
		for _, r := range h.api.replies {
			videos += len(r.create.Files)
		}
		if videos != 4 {
			t.Errorf("%d videos went out, want all 4\n%s", videos, h.logs)
		}
	})
}

// Someone waiting to re-encode gets the tools before fetches that came later.
func TestToolGateTakesTurns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newToolGate(2)
		first, err := g.fetch(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		var order []string
		var mu sync.Mutex
		use := func(name string, enter func(context.Context) (func(), error)) {
			done, err := enter(t.Context())
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			order = append(order, name)
			mu.Unlock()
			time.Sleep(time.Second)
			done()
		}
		go use("encode", g.encode)
		synctest.Wait()
		go use("fetch", g.fetch)
		synctest.Wait()

		short, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if _, err := g.fetch(short); err == nil {
			t.Error("a fetch went ahead of the others")
		}
		first()
		time.Sleep(time.Minute)
		synctest.Wait()
		if got := strings.Join(order, " "); got != "encode fetch" {
			t.Errorf("order = %q", got)
		}
		// Everything was given back, by the one that gave up too.
		if len(g.next) != 0 || len(g.places) != 0 {
			t.Errorf("still held: next %d, places %d", len(g.next), len(g.places))
		}
	})
}

// A re-encode that gives up while a fetch runs gives back the place it had already taken.
func TestToolGateGivesPlacesBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newToolGate(2)
		done, err := g.fetch(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		short, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if _, err := g.encode(short); err == nil {
			t.Error("a re-encode started beside a fetch")
		}
		done()
		if len(g.next) != 0 || len(g.places) != 0 {
			t.Errorf("still held: next %d, places %d", len(g.next), len(g.places))
		}
	})
}

// Two re-encodes that each held one of the places would wait for each other forever.
func TestToolGateReencodesDontBlockEachOther(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newToolGate(2)
		var fetches []func()
		for range 2 {
			done, err := g.fetch(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			fetches = append(fetches, done)
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		errs := make(chan error, 2)
		for range 2 {
			go func() {
				done, err := g.encode(ctx)
				if err == nil {
					done()
				}
				errs <- err
			}()
		}
		for _, done := range fetches {
			synctest.Wait()
			done()
		}
		for range 2 {
			if err := <-errs; err != nil {
				t.Errorf("a re-encode never got its turn: %v", err)
			}
		}
	})
}

// The bot as it starts lets two servers fetch at once, and gives a re-encode the tools alone.
func TestStartedPipelineUploadLimits(t *testing.T) {
	var holdPosts atomic.Bool
	posting, hold := make(chan string, 10), make(chan struct{})
	letGo := sync.OnceFunc(func() { close(hold) })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
			held := holdPosts.Load()
			posting <- r.URL.Path
			if held {
				<-hold
			}
		}
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			fmt.Fprintf(w, `{"id":%q,"type":0,"guild_id":"1000","name":"general"}`, path.Base(r.URL.Path))
			return
		}
		fmt.Fprint(w, `{"id":"9001","channel_id":"2000","author":{"id":"5000","username":"x"}}`)
	}))
	defer srv.Close()
	st, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	s := store.DefaultSettings()
	s.EmbedsMode = store.EmbedsReply
	guilds := []snowflake.ID{testGuild, testGuild + 1, testGuild + 2}
	for _, g := range guilds {
		if err := st.SaveSettings(t.Context(), g, s); err != nil {
			t.Fatal(err)
		}
	}
	token := base64.RawStdEncoding.EncodeToString([]byte("5000")) + ".a.b"
	log := slog.New(slog.DiscardHandler)
	client, err := newClient(token, log, disgobot.WithRestClientConfigOpts(rest.WithURL(srv.URL)))
	if err != nil {
		t.Fatal(err)
	}
	send := func(g snowflake.ID, link string) {
		m := message("https://instagram.com/reel/" + link)
		m.ChannelID = testChannel + g - testGuild // disgo posts one message at a time in a channel
		client.EventManager.DispatchEvent(&events.GuildMessageCreate{GenericGuildMessage: &events.GenericGuildMessage{
			GenericEvent: events.NewGenericEvent(client, 0, 0), GuildID: g, Message: m,
		}})
	}

	started, release := make(chan string, 10), make(chan struct{})
	defer letGo() // a failed test shouldn't hang
	encoded, finish := make(chan struct{}), make(chan struct{})
	videos := videosFunc(func(_ context.Context, url string) (*media.Video, error) {
		started <- url
		<-release
		if strings.HasSuffix(url, "Big") {
			return nil, &fakeOffer{cause: media.ErrTooBig, run: func(context.Context) (*media.Video, error) {
				close(encoded)
				<-finish
				return reencoded(), nil
			}}
		}
		if strings.Contains(url, "Post") {
			return &media.Video{Name: "v.mp4", Data: []byte(url)}, nil
		}
		return nil, errors.New("no video")
	})
	stop := startPipeline(t.Context(), client, st, videos, log, config.Config{}, nil, nil)
	within := func(what string, ch <-chan string) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(10 * time.Second):
			t.Fatal(what)
		}
	}
	quiet := func(what string) {
		t.Helper()
		select {
		case <-started:
			t.Error(what)
		case <-time.After(150 * time.Millisecond):
		}
	}

	send(guilds[0], "Big")
	send(guilds[1], "Small")
	within("the first fetch didn't start", started)
	within("a second server's fetch waited", started)
	send(guilds[2], "Third")
	quiet("a third fetch started")
	release <- struct{}{}
	release <- struct{}{}
	// The third may fetch before the re-encode starts, or has to wait for it.
	select {
	case <-started:
		release <- struct{}{}
		<-encoded
		send(guilds[2], "Fourth")
	case <-encoded:
	}
	quiet("a fetch started beside a re-encode")
	close(finish)
	within("no fetch after the re-encode", started)
	release <- struct{}{}

	within("the re-encoded video wasn't posted", posting)

	// A video being posted is in memory too, so it keeps its place.
	holdPosts.Store(true)
	for i := range 2 {
		send(guilds[i], fmt.Sprintf("Post%d", i))
		within("a video's fetch didn't start", started)
		release <- struct{}{}
		within("a video wasn't posted", posting)
	}
	send(guilds[2], "Post2")
	quiet("a third upload started while two were being posted")
	letGo()
	within("the third upload never started", started)
	release <- struct{}{}
	stop()
}
