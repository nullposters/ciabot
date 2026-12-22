package bot

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"

	"github.com/nullposters/ciabot/impl/go/internal/store"
)

// --- fakes ---

type increment struct {
	Tally string
	User  snowflake.ID
	At    time.Time
}

type fakeTallies struct {
	tallies []store.Tally
	err     error
	incErr  error
	counted bool // what Increment reports

	mu   sync.Mutex
	incs []increment
}

func (f *fakeTallies) Tallies(context.Context, snowflake.ID) ([]store.Tally, error) {
	return f.tallies, f.err
}

func (f *fakeTallies) Increment(_ context.Context, _ snowflake.ID, tally string, user snowflake.ID, at time.Time, _ snowflake.ID) (int, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.incs = append(f.incs, increment{tally, user, at})
	if f.incErr != nil {
		return 0, false, f.incErr
	}
	return len(f.incs), f.counted, nil
}

type reacted struct {
	Channel, Message snowflake.ID
	Emoji            string
}

type fakeReactions struct {
	mu      sync.Mutex
	got     []reacted
	errOn   string // AddReaction fails for this emoji
	errWith error
}

func (f *fakeReactions) AddReaction(ch, msg snowflake.ID, emoji string, _ ...rest.RequestOpt) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if emoji == f.errOn {
		return f.errWith
	}
	f.got = append(f.got, reacted{ch, msg, emoji})
	return nil
}

var (
	letterB = string(rune(0x1F1E7))
	letterA = string(rune(0x1F1E6))
	letterD = string(rune(0x1F1E9))
	bad     = letterB + letterA + letterD
	// keycapHash is #️⃣: "#", U+FE0F VARIATION SELECTOR-16, U+20E3 COMBINING ENCLOSING KEYCAP.
	keycapHash = "#" + string(rune(0xFE0F)) + string(rune(0x20E3))
)

type tallyHarness struct {
	store *fakeTallies
	api   *fakeReactions
	logs  *bytes.Buffer
	c     *tallyCounter
}

func newTallyHarness(tallies ...store.Tally) *tallyHarness {
	h := &tallyHarness{
		store: &fakeTallies{tallies: tallies, counted: true},
		api:   &fakeReactions{},
		logs:  &bytes.Buffer{},
	}
	h.c = &tallyCounter{
		tallies: h.store,
		api:     h.api,
		now:     func() time.Time { return time.Unix(5000, 0) },
		log:     slog.New(slog.NewTextHandler(h.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	}
	return h
}

func tallyMessage(content string) incoming {
	return incoming{GuildID: testGuild, Message: discord.Message{
		ID:        testMessage,
		ChannelID: testChannel,
		Content:   content,
		Author:    discord.User{ID: testAuthor},
		CreatedAt: time.Unix(1000, 0),
	}}
}

func jsTally() store.Tally { return store.DefaultTallies()[0] }

func dotnetTally() store.Tally {
	return store.Tally{Name: "dotnet", Words: []store.Word{{Text: ".net"}, {Text: "dotnet"}}, Reaction: "<:dotnet:77>"}
}

func TestTallyHookCountsOnceAndSpellsReaction(t *testing.T) {
	h := newTallyHarness(jsTally())
	h.c.hook(context.Background(), tallyMessage("js js, adjust that nodejs"), outcome{})

	if want := []increment{{"js", testAuthor, time.Unix(1000, 0)}}; !slices.Equal(h.store.incs, want) {
		t.Errorf("increments = %v, want %v", h.store.incs, want)
	}
	want := []reacted{
		{testChannel, testMessage, apiEmoji(letterB)},
		{testChannel, testMessage, apiEmoji(letterA)},
		{testChannel, testMessage, apiEmoji(letterD)},
	}
	if !slices.Equal(h.api.got, want) {
		t.Errorf("reactions = %v, want %v", h.api.got, want)
	}
}

func TestTallyHookReactsOnReplay(t *testing.T) {
	h := newTallyHarness(dotnetTally())
	replay := &discord.Message{ID: 9999}
	in := tallyMessage("asp.net!")
	in.Message.ChannelID = testThread
	h.c.hook(context.Background(), in, outcome{Replay: replay, ThreadID: testThread})

	if want := []reacted{{testThread, 9999, "dotnet:77"}}; !slices.Equal(h.api.got, want) {
		t.Errorf("reactions = %v, want %v", h.api.got, want)
	}
	if len(h.store.incs) != 1 || h.store.incs[0].User != testAuthor {
		t.Errorf("increments = %v, want one for the original author", h.store.incs)
	}
}

func TestTallyHookSeveralTallies(t *testing.T) {
	h := newTallyHarness(dotnetTally(), jsTally())
	h.c.hook(context.Background(), tallyMessage("dotnet beats js"), outcome{})

	var names []string
	for _, i := range h.store.incs {
		names = append(names, i.Tally)
	}
	if !slices.Equal(names, []string{"dotnet", "js"}) {
		t.Errorf("counted tallies = %v, want [dotnet js]", names)
	}
	if len(h.api.got) != 4 {
		t.Errorf("reactions = %v, want 1 + 3", h.api.got)
	}
}

func TestTallyHookSkipsURLMessages(t *testing.T) {
	h := newTallyHarness(jsTally())
	h.c.hook(context.Background(), tallyMessage("grab https://x.test/app.js"), outcome{})
	if len(h.store.incs) != 0 || len(h.api.got) != 0 {
		t.Errorf("URL message counted (%v) or reacted (%v)", h.store.incs, h.api.got)
	}
}

func TestTallyHookNoMatchDoesNothing(t *testing.T) {
	h := newTallyHarness(jsTally(), dotnetTally())
	h.c.hook(context.Background(), tallyMessage("nothing to see"), outcome{})
	if len(h.store.incs) != 0 || len(h.api.got) != 0 {
		t.Errorf("counted %v, reacted %v", h.store.incs, h.api.got)
	}
}

func TestTallyHookReactsDuringCooldown(t *testing.T) {
	h := newTallyHarness(jsTally())
	h.store.counted = false // the store's cooldown kept it from counting
	h.c.hook(context.Background(), tallyMessage("js"), outcome{})
	if len(h.api.got) != 3 {
		t.Errorf("reactions = %v, want all three letters", h.api.got)
	}
}

func TestTallyHookUsesNowWithoutTimestamp(t *testing.T) {
	h := newTallyHarness(jsTally())
	in := tallyMessage("js")
	in.Message.CreatedAt = time.Time{}
	h.c.hook(context.Background(), in, outcome{})
	if len(h.store.incs) != 1 || !h.store.incs[0].At.Equal(time.Unix(5000, 0)) {
		t.Errorf("increments = %v, want one at now", h.store.incs)
	}
}

func TestTallyHookReactionFailureStopsWordAndIsLogged(t *testing.T) {
	h := newTallyHarness(jsTally(), dotnetTally())
	h.api.errOn = apiEmoji(letterA)
	h.api.errWith = &rest.Error{Code: rest.JSONErrorCodeLackPermissionsToPerformAction, Message: "Missing Permissions"}
	h.c.hook(context.Background(), tallyMessage("js and dotnet"), outcome{})

	// js: B goes on, A fails, D is not tried. dotnet still reacts and both still count.
	want := []reacted{{testChannel, testMessage, apiEmoji(letterB)}, {testChannel, testMessage, "dotnet:77"}}
	if !slices.Equal(h.api.got, want) {
		t.Errorf("reactions = %v, want %v", h.api.got, want)
	}
	if len(h.store.incs) != 2 {
		t.Errorf("increments = %v, want 2", h.store.incs)
	}
	if !strings.Contains(h.logs.String(), "tallies: react failed") || !strings.Contains(h.logs.String(), `missing="Add Reactions"`) {
		t.Errorf("failure not logged:\n%s", h.logs)
	}
}

func TestTallyHookStoreErrorsAreLogged(t *testing.T) {
	t.Run("load", func(t *testing.T) {
		h := newTallyHarness(jsTally())
		h.store.err = errors.New("disk on fire")
		h.c.hook(context.Background(), tallyMessage("js"), outcome{})
		if len(h.api.got) != 0 || !strings.Contains(h.logs.String(), "tallies: load") {
			t.Errorf("reacted %v; logs:\n%s", h.api.got, h.logs)
		}
	})
	t.Run("count fails, reaction still goes on", func(t *testing.T) {
		h := newTallyHarness(jsTally())
		h.store.incErr = errors.New("locked")
		h.c.hook(context.Background(), tallyMessage("js"), outcome{})
		if len(h.api.got) != 3 || !strings.Contains(h.logs.String(), "tallies: count") {
			t.Errorf("reacted %v; logs:\n%s", h.api.got, h.logs)
		}
	})
	t.Run("bad stored reaction", func(t *testing.T) {
		broken := jsTally()
		broken.Reaction = "not an emoji"
		h := newTallyHarness(broken)
		h.c.hook(context.Background(), tallyMessage("js"), outcome{})
		if len(h.api.got) != 0 || len(h.store.incs) != 1 || !strings.Contains(h.logs.String(), "stored reaction is not valid") {
			t.Errorf("reacted %v, counted %v; logs:\n%s", h.api.got, h.store.incs, h.logs)
		}
	})
}

// Bypass skips the whole pipeline; pause and enabled only stop redaction.
func TestTallyHookRunsWhenCoverUpIsSkipped(t *testing.T) {
	for name, edit := range map[string]func(*store.Settings){
		"bypass prefix": func(s *store.Settings) {},
		"paused":        func(s *store.Settings) { s.PausedForever = true },
		"disabled":      func(s *store.Settings) { s.Enabled = false },
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, allPerms())
			h.settings.s.Words = []store.Word{{Text: "js"}}
			h.settings.s.BaseChance, h.settings.s.MaxChance = 100, 100
			edit(&h.settings.s)
			th := newTallyHarness(jsTally())
			h.p.hooks = append(h.p.hooks, th.c.hook)

			content := "js time"
			if name == "bypass prefix" {
				content = ">>js time"
			}
			h.p.handle(context.Background(), incoming{GuildID: testGuild, Message: message(content)})

			if len(h.api.executes) != 0 {
				t.Errorf("cover-up ran: %v", h.api.calls)
			}
			counts, reactions := 1, 3
			if name == "bypass prefix" {
				counts, reactions = 0, 0
			}
			if len(th.store.incs) != counts || len(th.api.got) != reactions {
				t.Errorf("tally counted %v, reacted %v; want %d and %d", th.store.incs, th.api.got, counts, reactions)
			}
		})
	}
}

func TestParseReactionErrorsAreUserErrors(t *testing.T) {
	for _, in := range []string{"", "bad", "a" + bad, letterB + letterB, ":x:", "<:x:1>"} {
		_, err := parseReaction(in)
		var ue userError
		if !errors.As(err, &ue) || ue.msg == "" {
			t.Errorf("parseReaction(%q) error = %v, want a userError", in, err)
		}
	}
}

func TestAPIEmoji(t *testing.T) {
	tests := map[string]string{
		"<:dotnet:123>": "dotnet:123",
		"<a:party:42>":  "party:42",
		letterB:         "%F0%9F%87%A7",
		keycapHash:      "%23%EF%B8%8F%E2%83%A3",
	}
	for in, want := range tests {
		if got := apiEmoji(in); got != want {
			t.Errorf("apiEmoji(%q) = %q, want %q", in, got, want)
		}
	}
}
