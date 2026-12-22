package bot

import (
	"bufio"
	"context"
	"encoding/base64"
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

	"github.com/disgoorg/disgo"
	disgobot "github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"

	"github.com/nullposters/ciabot/impl/go/internal/config"
	"github.com/nullposters/ciabot/impl/go/internal/dossiertopics"
	"github.com/nullposters/ciabot/impl/go/internal/media"
	"github.com/nullposters/ciabot/impl/go/internal/store"
)

// --- a delete that lands late ---

func gatewayTimeout(context.Context) error {
	return &rest.Error{Response: &http.Response{StatusCode: http.StatusGatewayTimeout}}
}

func TestLateDeleteNeverLosesTheMessage(t *testing.T) {
	unknownMessage := discordErr(rest.JSONErrorCodeUnknownMessage)
	unclear := errors.New("connection reset")
	tests := []struct {
		name        string
		answer      func(context.Context) error // to each delete
		lands       time.Duration               // when the first delete is carried out; 0 is never
		lookupFails bool                        // once the replay was taken back
		takeBackErr error
		replayGone  bool    // the unanswered take-back worked
		executeErrs []error // for the replays after the first
		wantReplays int     // replays posted in all
		wantReplay  snowflake.ID
		wantMaybe   bool
	}{
		{name: "server error, 1 s late", answer: gatewayTimeout, lands: time.Second, wantReplays: 1, wantReplay: 9001},
		{name: "server error, 6 s late", answer: gatewayTimeout, lands: 6 * time.Second, wantReplays: 2, wantReplay: 9002},
		{name: "timeout, 25 s late", answer: lost, lands: 25 * time.Second, wantReplays: 2, wantReplay: 9002},
		{name: "never lands", answer: lost, wantReplays: 1},
		{name: "second look fails: both", answer: lost, lookupFails: true, wantReplays: 2, wantMaybe: true},
		{name: "take-back unanswered but done", answer: lost, lands: 25 * time.Second, takeBackErr: unclear, replayGone: true, wantReplays: 2, wantReplay: 9002},
		{name: "take-back failed, the replay is still there", answer: lost, lands: 25 * time.Second, takeBackErr: unclear, wantReplays: 1, wantReplay: 9001},
		{name: "take-back failed, both still there", answer: lost, takeBackErr: unclear, wantReplays: 1, wantMaybe: true},
		{name: "second replay refused once", answer: lost, lands: 25 * time.Second, executeErrs: []error{discordErr(1)}, wantReplays: 3, wantReplay: 9003},
		{name: "second replay unanswered, original gone", answer: lost, lands: 25 * time.Second, executeErrs: []error{unclear}, wantReplays: 3, wantReplay: 9003},
		{name: "second replay unanswered, original unclear", answer: lost, lookupFails: true, executeErrs: []error{unclear}, wantReplays: 2, wantMaybe: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newHarness(t, allPerms())
				start := time.Now()
				landed := func() bool { return tt.lands > 0 && time.Since(start) >= tt.lands }
				h.api.onDelete = func(ctx context.Context, _ int) error { return tt.answer(ctx) }
				h.api.executeErrs = append([]error{nil}, tt.executeErrs...)
				h.api.takeBackErr = tt.takeBackErr
				lookups := 0
				h.api.onGetMsg = func(id snowflake.ID) error {
					if id != testMessage {
						if tt.replayGone {
							return unknownMessage
						}
						return nil
					}
					if lookups++; lookups > 1 && tt.lookupFails {
						return unclear
					}
					if landed() {
						return unknownMessage
					}
					return nil
				}

				out := h.run(message("a bomb"))

				if len(h.api.executes) != tt.wantReplays {
					t.Errorf("replays = %d, want %d (%v)", len(h.api.executes), tt.wantReplays, h.api.calls)
				}
				var got snowflake.ID
				if out.Replay != nil {
					got = out.Replay.ID
				}
				if got != tt.wantReplay {
					t.Errorf("outcome's replay = %v, want %v", got, tt.wantReplay)
				}
			})
			// What the link reply goes by.
			synctest.Test(t, func(t *testing.T) {
				h, api := newReplaceHarness(t)
				h.api.onDelete = func(ctx context.Context, _ int) error { return tt.answer(ctx) }
				if !tt.wantMaybe {
					return
				}
				h.api.executeErrs = append([]error{nil}, tt.executeErrs...)
				h.api.takeBackErr = tt.takeBackErr
				lookups := 0
				h.api.onGetMsg = func(snowflake.ID) error {
					if lookups++; lookups > 1 && tt.lookupFails {
						return unclear
					}
					return nil
				}
				h.run(message("https://x.com/a/status/1"))
				if len(api.replies) != 0 {
					t.Errorf("the links went out again, next to a replay that has them")
				}
			})
		})
	}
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
	client, err := disgo.New(token, disgobot.WithLogger(log), disgobot.WithRestClientConfigOpts(rest.WithURL(srv.URL)))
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
