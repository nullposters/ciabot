package bot

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"github.com/disgoorg/disgo"
	disgobot "github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"

	"github.com/nullposters/ciabot/impl/go/internal/config"
	"github.com/nullposters/ciabot/impl/go/internal/media"
	"github.com/nullposters/ciabot/impl/go/internal/store"
)

// --- the author's name ---

func TestWebhookUsername(t *testing.T) {
	tests := []struct{ in, want string }{
		{"Agent", "Agent"},
		{"Discord Fan", "Fan"},
		{"xXCLYDEXx", "xXXx"},
		{"disdiscordcord", "Citizen"},
		{"clclydeyde", "Citizen"},
		{"disclydecord", "Citizen"},
		{"a disclclydeydecord b", "a  b"},
		{"DI\u017fCORD fan", "fan"}, // long s folds to s
		{"D\u0130SCORD d\u0131scord fan", "fan"},
		{"\u200bdiscord", "Citizen"}, // nothing anyone could see
		{"\u3164\u2800clyde\u0301", "Citizen"},
		{strings.Repeat("a", 79) + " b", strings.Repeat("a", 79)},
		{"discord" + strings.Repeat("ü", 90), strings.Repeat("ü", 80)},
		{strings.Repeat("a", 75) + "discord" + "b", strings.Repeat("a", 75) + "b"},
	}
	for _, tt := range tests {
		if got := webhookUsername(tt.in); got != tt.want {
			t.Errorf("webhookUsername(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func FuzzWebhookUsername(f *testing.F) {
	for _, s := range []string{"", "disdiscordcord", "CLcLyDeYDE", " discord ", "\xffclyde"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, name string) {
		got := webhookUsername(name)
		n := utf8.RuneCountInString(got)
		for _, folded := range []string{strings.ToLower(got), strings.ToLower(strings.ToUpper(got))} {
			if strings.Contains(folded, "discord") || strings.Contains(folded, "clyde") {
				t.Errorf("%q still has a refused word: %q", name, got)
			}
		}
		if n == 0 || n > maxWebhookUsername || strings.TrimSpace(got) != got {
			t.Errorf("webhookUsername(%q) = %q", name, got)
		}
	})
}

func TestReplayUsesTheAllowedName(t *testing.T) {
	h := newHarness(t, allPerms())
	m := message("a bomb")
	nick := "Clyde the Discord Fan"
	m.Member.Nick = &nick

	h.run(m)

	if got := h.api.executes[0].Msg.Username; got != "the  Fan" {
		t.Errorf("replayed as %q", got)
	}
}

// --- deleting the original ---

// lost waits for a request to time out, like one whose answer never comes.
func lost(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

func TestDeleteWithoutAnAnswer(t *testing.T) {
	unknownMessage := discordErr(rest.JSONErrorCodeUnknownMessage)
	forbidden := discordErr(rest.JSONErrorCodeLackPermissionsToPerformAction)
	tests := []struct {
		name       string
		onDelete   func(ctx context.Context, try int) error
		getMsgErr  error
		wantCalls  []string
		wantReplay bool
	}{
		{
			name:      "never works: the replay is taken back",
			onDelete:  func(ctx context.Context, _ int) error { return lost(ctx) },
			wantCalls: []string{"DeleteMessage", "DeleteMessage", "GetMessage", "DeleteReplay", "GetMessage"},
		},
		{
			name: "second try works",
			onDelete: func(ctx context.Context, try int) error {
				if try == 1 {
					return lost(ctx)
				}
				return nil
			},
			wantCalls:  []string{"DeleteMessage", "DeleteMessage"},
			wantReplay: true,
		},
		{
			name: "the first try had worked: the replay is all that's left",
			onDelete: func(ctx context.Context, try int) error {
				if try == 1 {
					return lost(ctx)
				}
				return unknownMessage
			},
			wantCalls:  []string{"DeleteMessage", "DeleteMessage"},
			wantReplay: true,
		},
		{
			name: "second try is refused, still there",
			onDelete: func(ctx context.Context, try int) error {
				if try == 1 {
					return lost(ctx)
				}
				return forbidden
			},
			wantCalls: []string{"DeleteMessage", "DeleteMessage", "GetMessage", "DeleteReplay", "GetMessage"},
		},
		{
			name: "second try is refused, but the first had worked",
			onDelete: func(ctx context.Context, try int) error {
				if try == 1 {
					return lost(ctx)
				}
				return forbidden
			},
			getMsgErr:  unknownMessage,
			wantCalls:  []string{"DeleteMessage", "DeleteMessage", "GetMessage"},
			wantReplay: true,
		},
		{
			name:       "gone when looked up",
			onDelete:   func(ctx context.Context, _ int) error { return lost(ctx) },
			getMsgErr:  unknownMessage,
			wantCalls:  []string{"DeleteMessage", "DeleteMessage", "GetMessage"},
			wantReplay: true,
		},
		{
			name:      "Discord doesn't say: the replay may be the only copy",
			onDelete:  func(ctx context.Context, _ int) error { return lost(ctx) },
			getMsgErr: errors.New("connection reset"),
			wantCalls: []string{"DeleteMessage", "DeleteMessage", "GetMessage"},
		},
		{
			name:      "already deleted by someone else",
			onDelete:  func(context.Context, int) error { return unknownMessage },
			wantCalls: []string{"DeleteMessage", "DeleteReplay"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newHarness(t, allPerms())
				h.api.onDelete, h.api.getMsgErr = tt.onDelete, tt.getMsgErr

				out := h.run(message("a bomb"))

				if got := h.api.calls[3:]; !slices.Equal(got, tt.wantCalls) {
					t.Errorf("calls after the replay = %v, want %v", got, tt.wantCalls)
				}
				if (out.Replay != nil) != tt.wantReplay {
					t.Errorf("replay = %+v, want one: %v", out.Replay, tt.wantReplay)
				}
				wantBack := 0
				if slices.Contains(tt.wantCalls, "DeleteReplay") {
					wantBack = 1
				}
				if len(h.api.takeBack) != wantBack {
					t.Errorf("replays taken back = %v, want %d", h.api.takeBack, wantBack)
				}
			})
		})
	}
}

// --- replays without an answer ---

func TestLostReplayIsNotPostedAgain(t *testing.T) {
	for name, err := range map[string]error{
		"timeout":      context.DeadlineExceeded,
		"server error": &rest.Error{Response: &http.Response{StatusCode: http.StatusBadGateway}},
	} {
		t.Run(name, func(t *testing.T) {
			h, api := newReplaceHarness(t)
			h.api.executeErrs = []error{err}

			out := h.run(message("a bomb https://x.com/a/status/1"))

			if len(h.api.executes) != 1 || len(h.api.deleted) != 0 {
				t.Errorf("replays %d, originals deleted %v; want one try and no delete", len(h.api.executes), h.api.deleted)
			}
			if out.Replay != nil || len(api.replies) != 0 {
				t.Errorf("outcome %+v, link replies %d; want neither", out, len(api.replies))
			}
		})
	}
}

// A replay that couldn't be taken back still has the fixed links, so they aren't posted again.
func TestStuckReplayGetsNoLinkReply(t *testing.T) {
	h, api := newReplaceHarness(t)
	h.api.deleteErr = discordErr(rest.JSONErrorCodeMissingAccess)
	h.api.takeBackErr = errors.New("connection reset")

	h.run(message("https://x.com/a/status/1"))

	if len(h.api.executes) != 1 || len(api.replies) != 0 {
		t.Errorf("replays %d, link replies %d; want just the one replay", len(h.api.executes), len(api.replies))
	}
}

func TestRefusedReplayTriesTheCensoredText(t *testing.T) {
	h, _ := newReplaceHarness(t)
	h.api.executeErrs = []error{&rest.Error{Response: &http.Response{StatusCode: http.StatusBadRequest}}}

	out := h.run(message("a bomb https://x.com/a/status/1"))

	if len(h.api.executes) != 2 || out.Replay == nil || !strings.Contains(out.Replay.Content, "https://x.com/a/status/1") {
		t.Errorf("replays %d, outcome %+v; want a second one with the link as sent", len(h.api.executes), out)
	}
}

// --- webhooks ---

func TestOnlyOwnWebhooksAreReused(t *testing.T) {
	h := newHarness(t, allPerms())
	foreign := incomingWebhook(42, webhookName, "their-token")
	foreign.ApplicationID = 777
	byHand := incomingWebhook(43, webhookName, "hand-token")
	byHand.ApplicationID = 0
	h.api.existing = []discord.Webhook{foreign, byHand}

	h.run(message("a bomb"))

	if len(h.api.created) != 1 || h.api.executes[0].WebhookID != 501 {
		t.Errorf("created %v, posted through %s; want a new webhook", h.api.created, h.api.executes[0].WebhookID)
	}
}

func TestMovedWebhookIsReplaced(t *testing.T) {
	h := newHarness(t, allPerms())
	h.webhooks.m[testChannel] = store.Webhook{ChannelID: testChannel, ID: 77, Token: "moved-token"}
	h.api.postsIn = map[snowflake.ID]snowflake.ID{77: 999}

	out := h.run(message("a bomb"))

	if !equalCalls(h.api.calls, "Execute", "DeleteReplay", "GetWebhooks", "CreateWebhook", "Execute", "DeleteMessage") {
		t.Fatalf("calls = %v", h.api.calls)
	}
	if !slices.Equal(h.api.takeBack, []snowflake.ID{9001}) || out.Replay == nil || out.Replay.ID != 9002 {
		t.Errorf("taken back %v, outcome %+v; want the stray gone and a replay here", h.api.takeBack, out)
	}
	if got := h.webhooks.m[testChannel]; got.ID != 501 {
		t.Errorf("cached webhook = %v, want the new one", got)
	}
}

func TestReplayInTheWrongChannelTwiceLeavesTheOriginal(t *testing.T) {
	h := newHarness(t, allPerms())
	h.webhooks.m[testChannel] = store.Webhook{ChannelID: testChannel, ID: 77, Token: "moved-token"}
	h.api.postsIn = map[snowflake.ID]snowflake.ID{77: 999, 501: 999}

	out := h.run(message("a bomb"))

	if len(h.api.executes) != 2 || len(h.api.takeBack) != 2 || len(h.api.deleted) != 0 || out.Replay != nil {
		t.Errorf("replays %d, taken back %v, deleted %v, outcome %+v", len(h.api.executes), h.api.takeBack, h.api.deleted, out)
	}
}

// A stray replay that can't be removed is out already: posting again would put the text there twice.
func TestStrayReplayThatStaysIsNotPostedAgain(t *testing.T) {
	h := newHarness(t, allPerms())
	h.webhooks.m[testChannel] = store.Webhook{ChannelID: testChannel, ID: 77, Token: "moved-token"}
	h.api.postsIn = map[snowflake.ID]snowflake.ID{77: 999}
	h.api.takeBackErr = errors.New("connection reset")

	h.run(message("a bomb"))

	if len(h.api.executes) != 1 || len(h.api.deleted) != 0 {
		t.Errorf("replays %d, deleted %v; want one replay and the original kept", len(h.api.executes), h.api.deleted)
	}
	if w, ok := h.webhooks.m[testChannel]; ok {
		t.Errorf("still cached: %v", w)
	}
}

func TestUnknownThreadLooksForTheWebhookAgain(t *testing.T) {
	ch := allPerms()
	ch.ID, ch.ThreadID = testThread, testThread
	cached := store.Webhook{ChannelID: testChannel, ID: 77, Token: "cached-token"}

	t.Run("moved: replaced", func(t *testing.T) {
		h := newHarness(t, ch)
		h.webhooks.m[testChannel] = cached
		h.api.executeErrs = []error{discordErr(rest.JSONErrorCodeUnknownChannel)}
		if out := h.run(message("a bomb")); out.Replay == nil || h.api.executes[1].WebhookID != 501 {
			t.Errorf("outcome %+v; want a replay through a new webhook", out)
		}
	})
	t.Run("thread gone: the webhook stays", func(t *testing.T) {
		h := newHarness(t, ch)
		h.webhooks.m[testChannel] = cached
		h.api.existing = []discord.Webhook{incomingWebhook(77, webhookName, "cached-token")}
		h.api.executeErrs = []error{discordErr(rest.JSONErrorCodeUnknownChannel)}
		h.run(message("a bomb"))
		if len(h.api.executes) != 1 || len(h.api.created) != 0 || h.webhooks.m[testChannel] != cached {
			t.Errorf("replays %d, created %v, cached %v", len(h.api.executes), h.api.created, h.webhooks.m[testChannel])
		}
	})
}

// The take-back has time even when the message's own is up.
func TestTakeBackAfterTheMessagesTimeIsUp(t *testing.T) {
	h := newHarness(t, allPerms())
	ctx, cancel := context.WithCancel(context.Background())
	h.api.onDelete = func(context.Context, int) error {
		cancel()
		return discordErr(rest.JSONErrorCodeMissingAccess)
	}

	h.p.handle(ctx, incoming{GuildID: testGuild, Message: message("a bomb")})

	if len(h.api.takeBack) != 1 {
		t.Errorf("replays taken back = %v, want 1\n%s", h.api.takeBack, h.logs)
	}
}

// The pipeline as the bot starts it, against a stand-in for Discord: it knows its own webhook.
func TestStartedPipelineReusesItsWebhook(t *testing.T) {
	const botID = "5000"
	var mu sync.Mutex
	var requests []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		requests = append(requests, r.Method+" "+r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/webhooks"):
			fmt.Fprintf(w, `[{"type":1,"id":"42","name":"CIABot","token":"tok","application_id":%q}]`, botID)
		case r.Method == http.MethodGet:
			fmt.Fprint(w, `{"id":"2000","type":0,"guild_id":"1000","name":"general"}`)
		case r.Method == http.MethodPost && r.URL.Path == "/webhooks/42/tok":
			fmt.Fprint(w, `{"id":"9001","channel_id":"2000","author":{"id":"42","username":"x"}}`)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer srv.Close()

	st, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.SaveSettings(t.Context(), testGuild, testSettings()); err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.DiscardHandler)
	token := base64.RawStdEncoding.EncodeToString([]byte(botID)) + ".a.b"
	client, err := disgo.New(token, disgobot.WithLogger(log), disgobot.WithRestClientConfigOpts(rest.WithURL(srv.URL)))
	if err != nil {
		t.Fatal(err)
	}
	stop := startPipeline(t.Context(), client, st, nil, log, config.Config{}, nil, nil)
	client.EventManager.DispatchEvent(&events.GuildMessageCreate{GenericGuildMessage: &events.GenericGuildMessage{
		GenericEvent: events.NewGenericEvent(client, 0, 0), GuildID: testGuild, Message: message("a bomb"),
	}})
	stop()

	want := []string{"GET /channels/2000", "GET /channels/2000/webhooks", "POST /webhooks/42/tok", "DELETE /channels/2000/messages/3000"}
	if !slices.Equal(requests, want) {
		t.Errorf("requests = %q, want %q", requests, want)
	}
}

// --- one message can't take the bot down, or vanish silently ---

type panickingChannels struct{}

func (panickingChannels) channel(context.Context, snowflake.ID, snowflake.ID) (channelInfo, error) {
	panic("channel bug")
}

func TestPanicInTheCoverUpIsContained(t *testing.T) {
	h := newHarness(t, allPerms())
	h.p.channels = panickingChannels{}

	h.run(message("a bomb"))

	if !strings.Contains(h.logs.String(), "message pipeline panicked") {
		t.Errorf("log:\n%s", h.logs)
	}
}

func TestFailedChannelLookupIsLogged(t *testing.T) {
	h := newHarness(t, allPerms())
	h.p.channels = fakeChannels{err: errors.New("no such luck")}
	h.settings.s.ChannelsCover = "everything"
	h.settings.s.ChannelMode = store.ChannelsDeny

	h.run(message("hello"))

	if len(h.outcomes) != 0 || !strings.Contains(h.logs.String(), "no such luck") {
		t.Errorf("hooks ran %d times, log:\n%s", len(h.outcomes), h.logs)
	}

	// Without a list there is nothing to look up.
	h.settings.s.ChannelMode = store.ChannelsAll
	h.run(message("hello"))
	if len(h.outcomes) != 1 {
		t.Error("a message was skipped over a lookup it didn't need")
	}
}

// --- the fixed-link reply ---

func TestLinkReplyHasItsOwnTime(t *testing.T) {
	h := newEmbedHarness(embedPerms())
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // slow reactions took it all

	h.f.hook(ctx, incoming{GuildID: testGuild, Message: message("https://x.com/a/status/1")}, outcome{})

	if len(h.api.replies) != 1 {
		t.Fatalf("replies = %d, want the link", len(h.api.replies))
	}
	if left, ok := h.api.replies[0].left(); !ok || left < replyTimeout/2 {
		t.Errorf("the reply had %v left", left)
	}
}

func TestLinkReplyFitsInAMessage(t *testing.T) {
	link := func(id string, n int) string {
		prefix := "https://x.com/" + id + "/"
		return prefix + strings.Repeat("a", n-len(prefix))
	}
	fixed := func(l string) string { return strings.Replace(l, "x.com", "fxtwitter.com", 1) } // 8 longer
	tests := []struct {
		name      string
		links     []string
		want      []string // the lines of the reply; nil for none
		wantHides bool
	}{
		{"just fits", []string{link("a", 991), link("b", 992)}, []string{link("a", 991), link("b", 992)}, true},
		{"one too many characters", []string{link("a", 992), link("b", 992)}, []string{link("a", 992)}, false},
		{"a later one still fits", []string{link("a", 500), link("b", 1900), link("c", 500)}, []string{link("a", 500), link("c", 500)}, false},
		{"none fits", []string{link("a", 1995)}, nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newEmbedHarness(embedPerms())
			h.run(strings.Join(tt.links, " "), outcome{})

			var want []string
			if tt.want != nil {
				lines := make([]string, len(tt.want))
				for i, l := range tt.want {
					lines[i] = fixed(l)
				}
				want = []string{strings.Join(lines, "\n")}
			}
			var got []string
			for _, r := range h.api.replies {
				got = append(got, r.create.Content)
			}
			if !slices.Equal(got, want) {
				t.Errorf("replies = %q, want %q", got, want)
			}
			if hides := len(h.api.updates) > 0; hides != tt.wantHides {
				t.Errorf("previews hidden: %v, want %v", hides, tt.wantHides)
			}
		})
	}
}

// videosFunc is a video fetcher.
type videosFunc func(ctx context.Context, url string) (*media.Video, error)

func (f videosFunc) Fetch(ctx context.Context, url string, _ int64) (*media.Video, error) {
	return f(ctx, url)
}

func TestSlowServerLeavesAnUploadSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, _ := newUploadHarness(uploadPerms())
		h.f.slot = make(chan struct{}, maxUploads)
		running, most := 0, 0
		h.f.videos = videosFunc(func(ctx context.Context, url string) (*media.Video, error) {
			if strings.Contains(url, "slow") {
				running++
				most = max(most, running)
				defer func() { running-- }()
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return &media.Video{Name: "v.mp4", Data: []byte(url)}, nil
		})
		run := func(guild snowflake.ID, content string) {
			h.f.hook(context.Background(), incoming{GuildID: guild, Message: message(content)}, outcome{})
		}
		for i := range 5 {
			go run(testGuild, fmt.Sprintf("https://instagram.com/reel/slow%d", i))
		}
		synctest.Wait()

		start := time.Now()
		run(testGuild+1, "https://instagram.com/reel/quick")
		if waited := time.Since(start); waited != 0 {
			t.Errorf("another server's video waited %v", waited)
		}

		time.Sleep(10 * time.Minute) // let the slow ones finish
		synctest.Wait()
		if most != 1 {
			t.Errorf("%d videos of one server at once, want 1", most)
		}
	})
}

func TestPanicInAnUploadFreesTheServersTurn(t *testing.T) {
	h, _ := newUploadHarness(uploadPerms())
	h.f.slot = make(chan struct{}, maxUploads)
	p := &pipeline{log: h.f.log}
	fetches := 0
	h.f.videos = videosFunc(func(context.Context, string) (*media.Video, error) {
		if fetches++; fetches == 1 {
			panic("fetch bug")
		}
		return nil, errors.New("no video")
	})
	h.f.uploadFor = 50 * time.Millisecond

	for range 2 {
		p.runHook(t.Context(), h.f.hook, incoming{GuildID: testGuild, Message: message("https://instagram.com/reel/A")}, outcome{})
	}

	if fetches != 2 {
		t.Errorf("fetches = %d, want the second message's too", fetches)
	}
}

// --- topics ---

func TestBurstOfMessagesIsScored(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := fakeModel(&fakeAnalyzer{scores: map[string]float64{"pets": 1}, delay: 400 * time.Millisecond})
		tallies := []store.Tally{{Name: "pets", Topic: []string{"cat"}}}
		done := make(chan int)
		for range 6 {
			go func() { done <- len(matchWithTopics(t.Context(), m, tallies, "my kitten bit me")) }()
		}
		counted := 0
		for range 6 {
			counted += <-done
		}
		if counted != 6 {
			t.Errorf("%d of 6 messages counted", counted)
		}
	})
}

func TestUnscoredMessageIsLogged(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t, allPerms())
		m := fakeModel(&fakeAnalyzer{delay: time.Minute})
		m.log = h.p.log
		if got := matchWithTopics(t.Context(), m, []store.Tally{{Name: "pets", Topic: []string{"cat"}}}, "my kitten bit me"); len(got) != 0 {
			t.Errorf("counted %v", got)
		}
		if !strings.Contains(h.logs.String(), "too long to score") {
			t.Errorf("log:\n%s", h.logs)
		}
	})
}
