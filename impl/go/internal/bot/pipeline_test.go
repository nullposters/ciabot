package bot

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"

	"github.com/nullposters/ciabot/impl/go/internal/store"
)

const (
	testGuild   snowflake.ID = 1000
	testChannel snowflake.ID = 2000
	testThread  snowflake.ID = 2500
	testMessage snowflake.ID = 3000
	testAuthor  snowflake.ID = 4000
)

// --- fakes ---

type fakeSettings struct {
	s   store.Settings
	err error
}

func (f *fakeSettings) Settings(context.Context, snowflake.ID) (store.Settings, error) {
	return f.s, f.err
}

type fakeWebhooks struct {
	mu sync.Mutex
	m  map[snowflake.ID]store.Webhook
}

func (f *fakeWebhooks) Webhook(_ context.Context, ch snowflake.ID) (store.Webhook, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w, ok := f.m[ch]
	if !ok {
		return store.Webhook{}, store.ErrNotFound
	}
	return w, nil
}

func (f *fakeWebhooks) PutWebhook(_ context.Context, w store.Webhook) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.m[w.ChannelID] = w
	return nil
}

func (f *fakeWebhooks) DeleteWebhook(_ context.Context, ch snowflake.ID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.m, ch)
	return nil
}

type fakeChannels struct {
	info channelInfo
	err  error
}

func (f fakeChannels) channel(context.Context, snowflake.ID, snowflake.ID) (channelInfo, error) {
	return f.info, f.err
}

type executed struct {
	WebhookID snowflake.ID
	Token     string
	Msg       discord.WebhookMessageCreate
	Params    rest.CreateWebhookMessageParams
}

type fakeAPI struct {
	mu    sync.Mutex
	calls []string

	existing    []discord.Webhook
	getErr      error
	createErr   error
	executeErrs []error // popped one per execute call
	deleteErr   error
	onDelete    func(ctx context.Context, try int) error // instead of deleteErr; try counts from 1
	takeBackErr error
	getMsgErr   error                         // the answer when looking up the original
	onGetMsg    func(id snowflake.ID) error   // instead of getMsgErr
	postsIn     map[snowflake.ID]snowflake.ID // webhooks that post in another channel
	nextHook    snowflake.ID

	created  []snowflake.ID // channels webhooks were created in
	executes []executed
	deleted  []snowflake.ID // original messages deleted
	takeBack []snowflake.ID // replay messages deleted
	deletes  int            // tries at deleting the original, with onDelete
}

func (f *fakeAPI) record(call string) {
	f.calls = append(f.calls, call)
}

func (f *fakeAPI) GetWebhooks(ch snowflake.ID, _ ...rest.RequestOpt) ([]discord.Webhook, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("GetWebhooks")
	return f.existing, f.getErr
}

func (f *fakeAPI) CreateWebhook(ch snowflake.ID, c discord.WebhookCreate, _ ...rest.RequestOpt) (*discord.IncomingWebhook, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("CreateWebhook")
	if f.createErr != nil {
		return nil, f.createErr
	}
	if c.Name != webhookName {
		return nil, fmt.Errorf("webhook name %q, want %q", c.Name, webhookName)
	}
	f.nextHook++
	f.created = append(f.created, ch)
	w := incomingWebhook(f.nextHook, c.Name, fmt.Sprintf("secret-token-%d", f.nextHook))
	return &w, nil
}

func (f *fakeAPI) CreateWebhookMessage(id snowflake.ID, token string, m discord.WebhookMessageCreate, p rest.CreateWebhookMessageParams, _ ...rest.RequestOpt) (*discord.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("Execute")
	f.executes = append(f.executes, executed{WebhookID: id, Token: token, Msg: m, Params: p})
	if len(f.executeErrs) > 0 {
		err := f.executeErrs[0]
		f.executeErrs = f.executeErrs[1:]
		if err != nil {
			return nil, err
		}
	}
	ch := testChannel
	if p.ThreadID != 0 {
		ch = p.ThreadID
	}
	if other, ok := f.postsIn[id]; ok {
		ch = other
	}
	return &discord.Message{ID: 9000 + snowflake.ID(len(f.executes)), ChannelID: ch, Content: m.Content}, nil
}

func (f *fakeAPI) DeleteWebhookMessage(id snowflake.ID, token string, msgID, threadID snowflake.ID, opts ...rest.RequestOpt) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("DeleteReplay")
	if err := cmp.Or(requestCtx(opts).Err(), f.takeBackErr); err != nil {
		return err
	}
	f.takeBack = append(f.takeBack, msgID)
	return nil
}

func (f *fakeAPI) GetMessage(ch, msg snowflake.ID, opts ...rest.RequestOpt) (*discord.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("GetMessage")
	if f.onGetMsg != nil {
		if err := f.onGetMsg(msg); err != nil {
			return nil, err
		}
	}
	if err := cmp.Or(requestCtx(opts).Err(), f.getMsgErr); err != nil {
		return nil, err
	}
	return &discord.Message{ID: msg, ChannelID: ch}, nil
}

func (f *fakeAPI) DeleteMessage(ch, msg snowflake.ID, opts ...rest.RequestOpt) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("DeleteMessage")
	if f.onDelete != nil {
		f.deletes++
		if err := f.onDelete(requestCtx(opts), f.deletes); err != nil {
			return err
		}
	}
	if f.deleteErr != nil {
		return f.deleteErr
	}
	f.deleted = append(f.deleted, msg)
	return nil
}

// constRand always draws n (0: every roll redacts when the chance is above 0, style 0).
type constRand int

func (r constRand) IntN(int) int { return int(r) }

func incomingWebhook(id snowflake.ID, name, token string) discord.IncomingWebhook {
	var w discord.IncomingWebhook
	raw := fmt.Sprintf(`{"type":1,"id":"%s","name":%q,"token":%q,"application_id":"%s"}`, id, name, token, testApp)
	if err := json.Unmarshal([]byte(raw), &w); err != nil {
		panic(err)
	}
	return w
}

func discordErr(code rest.JSONErrorCode) error {
	return &rest.Error{Code: code, Message: "test error"}
}

// --- harness ---

type harness struct {
	p        *pipeline
	api      *fakeAPI
	settings *fakeSettings
	webhooks *fakeWebhooks
	logs     *bytes.Buffer
	outcomes []outcome
}

func testSettings() store.Settings {
	s := store.DefaultSettings()
	s.Words = []store.Word{{Text: "bomb"}}
	s.BaseChance, s.Escalation, s.MaxChance = 100, 0, 100
	s.Styles = []string{"[X]"}
	return s
}

func allPerms() channelInfo {
	return channelInfo{
		ID: testChannel, WebhookChannelID: testChannel,
		Perms:      discord.PermissionManageMessages | discord.PermissionManageWebhooks | discord.PermissionViewChannel,
		PermsKnown: true,
	}
}

func newHarness(t *testing.T, ch channelInfo) *harness {
	t.Helper()
	h := &harness{
		api:      &fakeAPI{nextHook: 500},
		settings: &fakeSettings{s: testSettings()},
		webhooks: &fakeWebhooks{m: map[snowflake.ID]store.Webhook{}},
		logs:     &bytes.Buffer{},
	}
	var mu sync.Mutex
	h.p = &pipeline{
		settings: h.settings,
		webhooks: h.webhooks,
		api:      h.api,
		appID:    testApp,
		channels: fakeChannels{info: ch},
		rng:      constRand(0),
		now:      func() time.Time { return time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC) },
		log:      slog.New(slog.NewTextHandler(&lockedWriter{w: h.logs}, &slog.HandlerOptions{Level: slog.LevelDebug})),
		hooks: []messageHook{func(_ context.Context, _ incoming, out outcome) {
			mu.Lock()
			defer mu.Unlock()
			h.outcomes = append(h.outcomes, out)
		}},
	}
	return h
}

type lockedWriter struct {
	mu sync.Mutex
	w  *bytes.Buffer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

func message(content string) discord.Message {
	nick := "Agent Nick"
	global := "Agent Global"
	return discord.Message{
		ID:        testMessage,
		ChannelID: testChannel,
		Content:   content,
		Type:      discord.MessageTypeDefault,
		Author:    discord.User{ID: testAuthor, Username: "agent", GlobalName: &global},
		Member:    &discord.Member{Nick: &nick},
	}
}

func (h *harness) run(m discord.Message) outcome {
	h.p.handle(context.Background(), incoming{GuildID: testGuild, Message: m})
	if len(h.outcomes) == 0 {
		return outcome{}
	}
	return h.outcomes[len(h.outcomes)-1]
}

func equalCalls(got []string, want ...string) bool {
	return strings.Join(got, ",") == strings.Join(want, ",")
}

// --- considered and skipReason ---

func TestConsidered(t *testing.T) {
	forward := message("a bomb")
	forward.MessageReference = &discord.MessageReference{Type: discord.MessageReferenceTypeForward}
	snapshot := message("")
	snapshot.MessageSnapshots = []discord.MessageSnapshot{{}}
	webhookID := snowflake.ID(7)

	tests := []struct {
		name string
		edit func(*discord.Message)
		want bool
	}{
		{"regular message", func(*discord.Message) {}, true},
		{"reply", func(m *discord.Message) { m.Type = discord.MessageTypeReply }, true},
		{"bot author", func(m *discord.Message) { m.Author.Bot = true }, false},
		{"system author", func(m *discord.Message) { m.Author.System = true }, false},
		{"webhook (our own replays)", func(m *discord.Message) { m.WebhookID = &webhookID }, false},
		{"system message", func(m *discord.Message) { m.Type = discord.MessageTypeChannelPinnedMessage }, false},
		{"forward", func(m *discord.Message) { *m = forward }, false},
		{"forward snapshot", func(m *discord.Message) { *m = snapshot }, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := message("a bomb")
			tt.edit(&m)
			if got := considered(m); got != tt.want {
				t.Errorf("considered = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestSkipReason(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	thread := channelInfo{ID: testThread, ThreadID: testThread, WebhookChannelID: testChannel}
	forumPost := thread
	forumPost.ForumPost = true

	tests := []struct {
		name     string
		settings func(*store.Settings)
		msg      func(*discord.Message)
		ch       channelInfo
		want     string
	}{
		{"nothing to skip", nil, nil, allPerms(), ""},
		{"bypass prefix", nil, func(m *discord.Message) { m.Content = ">> a bomb" }, allPerms(), "bypass prefix"},
		{"bypass prefix off", func(s *store.Settings) { s.BypassPrefix = "" }, func(m *discord.Message) { m.Content = ">> a bomb" }, allPerms(), ""},
		{"prefix not at the start", nil, func(m *discord.Message) { m.Content = "a >> bomb" }, allPerms(), ""},
		{"attachment", nil, func(m *discord.Message) { m.Attachments = []discord.Attachment{{ID: 1}} }, allPerms(), "attachments, stickers or poll"},
		{"sticker", nil, func(m *discord.Message) { m.StickerItems = []discord.MessageSticker{{ID: 1}} }, allPerms(), "attachments, stickers or poll"},
		{"poll", nil, func(m *discord.Message) { m.Poll = &discord.Poll{} }, allPerms(), "attachments, stickers or poll"},
		{"disabled", func(s *store.Settings) { s.Enabled = false }, nil, allPerms(), "disabled"},
		{"paused until later", func(s *store.Settings) { s.PausedUntil = now.Add(time.Minute) }, nil, allPerms(), "paused"},
		{"pause over", func(s *store.Settings) { s.PausedUntil = now.Add(-time.Minute) }, nil, allPerms(), ""},
		{"paused forever", func(s *store.Settings) { s.PausedForever = true }, nil, allPerms(), "paused"},
		{"allow list, not listed", func(s *store.Settings) {
			s.ChannelMode, s.Channels = store.ChannelsAllow, []snowflake.ID{99}
		}, nil, allPerms(), "channel list"},
		{"allow list, listed", func(s *store.Settings) {
			s.ChannelMode, s.Channels = store.ChannelsAllow, []snowflake.ID{testChannel}
		}, nil, allPerms(), ""},
		{"allow list, thread of a listed channel", func(s *store.Settings) {
			s.ChannelMode, s.Channels = store.ChannelsAllow, []snowflake.ID{testChannel}
		}, nil, thread, ""},
		{"allow list, listed thread", func(s *store.Settings) {
			s.ChannelMode, s.Channels = store.ChannelsAllow, []snowflake.ID{testThread}
		}, nil, thread, ""},
		{"deny list, listed", func(s *store.Settings) {
			s.ChannelMode, s.Channels = store.ChannelsDeny, []snowflake.ID{testChannel}
		}, nil, allPerms(), "channel list"},
		{"deny list, thread of a listed channel", func(s *store.Settings) {
			s.ChannelMode, s.Channels = store.ChannelsDeny, []snowflake.ID{testChannel}
		}, nil, thread, "channel list"},
		{"deny list, not listed", func(s *store.Settings) {
			s.ChannelMode, s.Channels = store.ChannelsDeny, []snowflake.ID{99}
		}, nil, allPerms(), ""},
		{"list ignored in mode all", func(s *store.Settings) { s.Channels = []snowflake.ID{99} }, nil, allPerms(), ""},
		{"forum post opener", nil, func(m *discord.Message) { m.ID = testThread }, forumPost, "forum post opener"},
		{"later message in a forum post", nil, nil, forumPost, ""},
		{"thread opener outside forums", nil, func(m *discord.Message) { m.ID = testThread }, thread, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := testSettings()
			if tt.settings != nil {
				tt.settings(&s)
			}
			m := message("a bomb")
			if tt.msg != nil {
				tt.msg(&m)
			}
			if got := skipReason(s, m, tt.ch, now); got != tt.want {
				t.Errorf("skipReason = %q, want %q", got, tt.want)
			}
		})
	}
}

// --- the cover-up ---

func TestCoverUpReplaysThenDeletes(t *testing.T) {
	h := newHarness(t, allPerms())

	out := h.run(message("a bomb @everyone"))

	if !equalCalls(h.api.calls, "GetWebhooks", "CreateWebhook", "Execute", "DeleteMessage") {
		t.Fatalf("calls = %v", h.api.calls)
	}
	ex := h.api.executes[0]
	wantAvatar := discord.User{ID: testAuthor}.EffectiveAvatarURL()
	if ex.WebhookID != 501 || ex.Token != "secret-token-501" ||
		ex.Msg.Content != "a `[X]` @everyone" || ex.Msg.Username != "Agent Nick" || ex.Msg.AvatarURL != wantAvatar ||
		ex.Params != (rest.CreateWebhookMessageParams{Wait: true}) {
		t.Errorf("execute = %+v, avatar want %q", ex, wantAvatar)
	}
	mentions, err := json.Marshal(ex.Msg.AllowedMentions)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(mentions), `"parse":[]`) || strings.Contains(string(mentions), `"replied_user":true`) {
		t.Errorf("allowed_mentions = %s, want nothing allowed", mentions)
	}
	if len(h.api.deleted) != 1 || h.api.deleted[0] != testMessage {
		t.Errorf("deleted = %v, want [%s]", h.api.deleted, testMessage)
	}
	if got := h.webhooks.m[testChannel]; got != (store.Webhook{ChannelID: testChannel, ID: 501, Token: "secret-token-501"}) {
		t.Errorf("cached webhook = %v", got)
	}
	if out.Replay == nil || out.Replay.ID != 9001 || out.ThreadID != 0 {
		t.Errorf("outcome = %+v, want the replay", out)
	}
}

func TestCoverUpReusesCachedWebhook(t *testing.T) {
	h := newHarness(t, allPerms())
	h.run(message("a bomb"))
	h.api.calls = nil

	h.run(message("another bomb"))

	if !equalCalls(h.api.calls, "Execute", "DeleteMessage") {
		t.Errorf("calls = %v, want the cached webhook used", h.api.calls)
	}
	if len(h.api.created) != 1 {
		t.Errorf("webhooks created = %d, want 1", len(h.api.created))
	}
}

func TestCoverUpReusesOwnExistingWebhook(t *testing.T) {
	h := newHarness(t, allPerms())
	h.api.existing = []discord.Webhook{
		incomingWebhook(41, "Other bot", "other-token"),
		incomingWebhook(42, webhookName, ""), // someone else's: no token shown
		incomingWebhook(43, webhookName, "own-token"),
	}

	h.run(message("a bomb"))

	if !equalCalls(h.api.calls, "GetWebhooks", "Execute", "DeleteMessage") {
		t.Fatalf("calls = %v", h.api.calls)
	}
	if ex := h.api.executes[0]; ex.WebhookID != 43 || ex.Token != "own-token" {
		t.Errorf("executed webhook %s, want 43", ex.WebhookID)
	}
	if got := h.webhooks.m[testChannel]; got != (store.Webhook{ChannelID: testChannel, ID: 43, Token: "own-token"}) {
		t.Errorf("cached webhook = %v", got)
	}
}

func TestCoverUpReplacesGoneWebhook(t *testing.T) {
	for _, code := range []rest.JSONErrorCode{rest.JSONErrorCodeUnknownWebhook, rest.JSONErrorCodeInvalidWebhookToken} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			h := newHarness(t, allPerms())
			h.webhooks.m[testChannel] = store.Webhook{ChannelID: testChannel, ID: 77, Token: "stale-token"}
			// The stale webhook still shows up in a listing (e.g. a lagging API); it must not be reused.
			h.api.existing = []discord.Webhook{incomingWebhook(77, webhookName, "stale-token")}
			h.api.executeErrs = []error{discordErr(code)}

			out := h.run(message("a bomb"))

			if !equalCalls(h.api.calls, "Execute", "GetWebhooks", "CreateWebhook", "Execute", "DeleteMessage") {
				t.Fatalf("calls = %v", h.api.calls)
			}
			if ex := h.api.executes[1]; ex.WebhookID != 501 {
				t.Errorf("retry used webhook %s, want the new 501", ex.WebhookID)
			}
			if got := h.webhooks.m[testChannel]; got.ID != 501 {
				t.Errorf("cached webhook = %v, want the new one", got)
			}
			if out.Replay == nil {
				t.Error("no replay after the retry")
			}
		})
	}
}

func TestCoverUpGivesUpAfterOneRetry(t *testing.T) {
	h := newHarness(t, allPerms())
	h.webhooks.m[testChannel] = store.Webhook{ChannelID: testChannel, ID: 77, Token: "stale-token"}
	h.api.executeErrs = []error{discordErr(rest.JSONErrorCodeUnknownWebhook), discordErr(rest.JSONErrorCodeUnknownWebhook)}

	out := h.run(message("a bomb"))

	if !equalCalls(h.api.calls, "Execute", "GetWebhooks", "CreateWebhook", "Execute") {
		t.Fatalf("calls = %v, want one retry and no delete", h.api.calls)
	}
	if out.Replay != nil {
		t.Error("outcome has a replay")
	}
}

func TestCoverUpInThreadUsesParentWebhook(t *testing.T) {
	ch := allPerms()
	ch.ID, ch.ThreadID = testThread, testThread
	h := newHarness(t, ch)
	m := message("a bomb")
	m.ChannelID = testThread

	out := h.run(m)

	if len(h.api.created) != 1 || h.api.created[0] != testChannel {
		t.Errorf("webhook created in %v, want the parent %s", h.api.created, testChannel)
	}
	if p := h.api.executes[0].Params; p.ThreadID != testThread || !p.Wait {
		t.Errorf("params = %+v, want thread %s", p, testThread)
	}
	if out.ThreadID != testThread {
		t.Errorf("outcome thread = %s", out.ThreadID)
	}
}

func TestCoverUpReplyGetsQuoteLine(t *testing.T) {
	h := newHarness(t, allPerms())
	m := message("a bomb")
	m.Type = discord.MessageTypeReply
	refID := snowflake.ID(2999)
	m.MessageReference = &discord.MessageReference{MessageID: &refID}
	m.ReferencedMessage = &discord.Message{ID: refID, Author: discord.User{ID: 4001}}

	h.run(m)

	want := "> ↪ Replying to <@4001>: https://discord.com/channels/1000/2000/2999" + "\n" + "a `[X]`"
	if got := h.api.executes[0].Msg.Content; got != want {
		t.Errorf("content = %q, want %q", got, want)
	}
}

func TestCoverUpMissingPermissionsLeavesMessage(t *testing.T) {
	tests := []struct {
		name    string
		perms   discord.Permissions
		missing string
	}{
		{"no Manage Webhooks", discord.PermissionManageMessages, "Manage Webhooks"},
		{"no Manage Messages", discord.PermissionManageWebhooks, "Manage Messages"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ch := allPerms()
			ch.Perms = tt.perms
			h := newHarness(t, ch)

			out := h.run(message("a bomb"))

			if len(h.api.calls) != 0 {
				t.Errorf("calls = %v, want none", h.api.calls)
			}
			if out.Replay != nil || len(h.outcomes) != 1 {
				t.Errorf("outcomes = %+v, want one empty", h.outcomes)
			}
			if !strings.Contains(h.logs.String(), tt.missing) || !strings.Contains(h.logs.String(), "level=WARN") {
				t.Errorf("log doesn't name %q as a warning:\n%s", tt.missing, h.logs)
			}
		})
	}
}

func TestCoverUpUnknownPermissionsRelyOnDiscord(t *testing.T) {
	h := newHarness(t, channelInfo{ID: testChannel, WebhookChannelID: testChannel})
	h.api.createErr = discordErr(rest.JSONErrorCodeLackPermissionsToPerformAction)

	out := h.run(message("a bomb"))

	if !equalCalls(h.api.calls, "GetWebhooks", "CreateWebhook") {
		t.Errorf("calls = %v, want no execute or delete", h.api.calls)
	}
	if out.Replay != nil {
		t.Error("outcome has a replay")
	}
	if !strings.Contains(h.logs.String(), `missing="Manage Webhooks"`) {
		t.Errorf("log doesn't name Manage Webhooks:\n%s", h.logs)
	}
}

func TestCoverUpDeleteFailsTakesReplayBack(t *testing.T) {
	h := newHarness(t, allPerms())
	h.api.deleteErr = discordErr(rest.JSONErrorCodeLackPermissionsToPerformAction)

	out := h.run(message("a bomb"))

	if !equalCalls(h.api.calls, "GetWebhooks", "CreateWebhook", "Execute", "DeleteMessage", "DeleteReplay") {
		t.Fatalf("calls = %v", h.api.calls)
	}
	if len(h.api.takeBack) != 1 || h.api.takeBack[0] != 9001 {
		t.Errorf("replays taken back = %v, want [9001]", h.api.takeBack)
	}
	if out.Replay != nil {
		t.Error("outcome has a replay")
	}
	if !strings.Contains(h.logs.String(), `missing="Manage Messages"`) {
		t.Errorf("log doesn't name Manage Messages:\n%s", h.logs)
	}
}

func TestCoverUpReplayFailsLeavesOriginal(t *testing.T) {
	h := newHarness(t, allPerms())
	h.api.executeErrs = []error{errors.New("boom")}

	out := h.run(message("a bomb"))

	if !equalCalls(h.api.calls, "GetWebhooks", "CreateWebhook", "Execute") {
		t.Errorf("calls = %v, want no delete", h.api.calls)
	}
	if out.Replay != nil {
		t.Error("outcome has a replay")
	}
}

func TestCoverUpTooLongLeavesMessage(t *testing.T) {
	h := newHarness(t, allPerms())
	// 2001 code points; replacing "bomb" with "`[X]`" makes it 2002.
	content := strings.Repeat("é", 1996) + " bomb"

	out := h.run(message(content))

	if len(h.api.calls) != 0 || out.Replay != nil {
		t.Errorf("calls = %v, want none", h.api.calls)
	}
}

func TestCoverUpNothingToDo(t *testing.T) {
	tests := []struct {
		name     string
		settings func(*store.Settings)
		content  string
	}{
		{"no trigger word", nil, "hello"},
		{"rolled no redaction", func(s *store.Settings) { s.BaseChance, s.MaxChance = 0, 0 }, "a bomb"},
		{"no trigger words configured", func(s *store.Settings) { s.Words = nil }, "a bomb"},
		{"paused", func(s *store.Settings) { s.PausedForever = true }, "a bomb"},
		{"trigger word in code", nil, "a `bomb`"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t, allPerms())
			h.settings.s.RandomChance = 0
			if tt.settings != nil {
				tt.settings(&h.settings.s)
			}

			h.run(message(tt.content))

			if len(h.api.calls) != 0 {
				t.Errorf("calls = %v, want none", h.api.calls)
			}
			// Hooks (tallies) still see the message: these settings only stop redaction.
			if len(h.outcomes) != 1 || h.outcomes[0].Replay != nil {
				t.Errorf("outcomes = %+v, want one empty", h.outcomes)
			}
		})
	}
}

func TestHooksSkipBotsAndWebhooks(t *testing.T) {
	h := newHarness(t, allPerms())
	m := message("a bomb")
	m.Author.Bot = true

	h.run(m)

	if len(h.outcomes) != 0 || len(h.api.calls) != 0 {
		t.Errorf("bot message reached hooks (%d) or Discord (%v)", len(h.outcomes), h.api.calls)
	}
}

func TestCoverUpSettingsErrorLeavesMessage(t *testing.T) {
	h := newHarness(t, allPerms())
	h.settings.err = errors.New("db down")

	h.run(message("a bomb"))

	if len(h.api.calls) != 0 {
		t.Errorf("calls = %v, want none", h.api.calls)
	}
}

func TestConcurrentFirstUseCreatesOneWebhook(t *testing.T) {
	h := newHarness(t, allPerms())
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			m := message("a bomb")
			m.ID = testMessage + snowflake.ID(i)
			h.p.coverUp(context.Background(), incoming{GuildID: testGuild, Message: m})
		}()
	}
	wg.Wait()

	if len(h.api.created) != 1 || len(h.api.executes) != 8 {
		t.Errorf("created %d webhooks for %d replays, want 1", len(h.api.created), len(h.api.executes))
	}
}

func TestWebhookTokenNeverLogged(t *testing.T) {
	h := newHarness(t, allPerms())
	h.webhooks.m[testChannel] = store.Webhook{ChannelID: testChannel, ID: 77, Token: "stale-token"}
	h.api.executeErrs = []error{
		discordErr(rest.JSONErrorCodeUnknownWebhook),
		&url.Error{Op: "Post", URL: "https://discord.test/api/webhooks/501/secret-token-501", Err: errors.New("connection reset")},
	}

	h.run(message("a bomb"))
	h.api.deleteErr = discordErr(rest.JSONErrorCodeUnknownMessage)
	h.run(message("a bomb"))

	logs := h.logs.String()
	if logs == "" {
		t.Fatal("nothing logged")
	}
	for _, secret := range []string{"stale-token", "secret-token"} {
		if strings.Contains(logs, secret) {
			t.Errorf("log contains a webhook token %q:\n%s", secret, logs)
		}
	}
}

// --- identity and reply helpers ---

func TestReplayIdentity(t *testing.T) {
	avatarHash := "a1b2c3"
	nick := "Nick"
	global := "Global"
	long := strings.Repeat("ü", 90)

	tests := []struct {
		name       string
		msg        discord.Message
		wantName   string
		wantAvatar string
	}{
		{
			name:       "server nickname and server avatar",
			msg:        discord.Message{Author: discord.User{ID: testAuthor, Username: "user"}, Member: &discord.Member{Nick: &nick, Avatar: &avatarHash}},
			wantName:   "Nick",
			wantAvatar: "https://cdn.discordapp.com/guilds/1000/users/4000/avatars/a1b2c3.png",
		},
		{
			name:       "no nickname: display name, user avatar",
			msg:        discord.Message{Author: discord.User{ID: testAuthor, Username: "user", GlobalName: &global, Avatar: &avatarHash}, Member: &discord.Member{}},
			wantName:   "Global",
			wantAvatar: "https://cdn.discordapp.com/avatars/4000/a1b2c3.png",
		},
		{
			name:       "no member: username",
			msg:        discord.Message{Author: discord.User{ID: testAuthor, Username: "user"}},
			wantName:   "user",
			wantAvatar: discord.User{ID: testAuthor}.EffectiveAvatarURL(),
		},
		{
			name:       "long names are cut to 80 characters",
			msg:        discord.Message{Author: discord.User{ID: testAuthor, Username: long}},
			wantName:   strings.Repeat("ü", 80),
			wantAvatar: discord.User{ID: testAuthor}.EffectiveAvatarURL(),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			name, avatar := replayIdentity(testGuild, tt.msg)
			if name != tt.wantName || avatar != tt.wantAvatar {
				t.Errorf("identity = %q, %q; want %q, %q", name, avatar, tt.wantName, tt.wantAvatar)
			}
		})
	}
}

func TestReplyTo(t *testing.T) {
	refID := snowflake.ID(2999)
	otherGuild, otherChannel := snowflake.ID(1001), snowflake.ID(2001)
	hookID := snowflake.ID(8)

	reply := func(edit func(*discord.Message)) discord.Message {
		m := message("x")
		m.Type = discord.MessageTypeReply
		m.MessageReference = &discord.MessageReference{MessageID: &refID}
		if edit != nil {
			edit(&m)
		}
		return m
	}
	tests := []struct {
		name string
		msg  discord.Message
		want *replyRef
	}{
		{"not a reply", message("x"), nil},
		{"reply without a reference", reply(func(m *discord.Message) { m.MessageReference = nil }), nil},
		{"replied-to message unknown", reply(nil), &replyRef{GuildID: testGuild, ChannelID: testChannel, MessageID: refID}},
		{"replied-to author", reply(func(m *discord.Message) {
			m.ReferencedMessage = &discord.Message{Author: discord.User{ID: 4001}}
		}), &replyRef{GuildID: testGuild, ChannelID: testChannel, MessageID: refID, AuthorID: 4001}},
		{"replied-to webhook message", reply(func(m *discord.Message) {
			m.ReferencedMessage = &discord.Message{Author: discord.User{ID: hookID}, WebhookID: &hookID}
		}), &replyRef{GuildID: testGuild, ChannelID: testChannel, MessageID: refID}},
		{"reference names its channel and server", reply(func(m *discord.Message) {
			m.MessageReference.GuildID, m.MessageReference.ChannelID = &otherGuild, &otherChannel
		}), &replyRef{GuildID: otherGuild, ChannelID: otherChannel, MessageID: refID}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := replyTo(testGuild, tt.msg)
			if (got == nil) != (tt.want == nil) || (got != nil && *got != *tt.want) {
				t.Errorf("replyTo = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestSafeErrDropsURL(t *testing.T) {
	err := fmt.Errorf("execute webhook: %w", &url.Error{Op: "Post", URL: "https://discord.test/api/webhooks/1/tok", Err: errors.New("timeout")})
	if got := safeErr(err).Error(); strings.Contains(got, "tok") || !strings.Contains(got, "timeout") {
		t.Errorf("safeErr = %q", got)
	}
	if got := safeErr(discordErr(rest.JSONErrorCodeUnknownWebhook)).Error(); got != "10015: test error" {
		t.Errorf("safeErr(rest error) = %q", got)
	}
}

func TestHookPanicIsContained(t *testing.T) {
	h := newHarness(t, allPerms())
	ran := false
	h.p.hooks = []messageHook{
		func(context.Context, incoming, outcome) { panic("tally bug") },
		func(context.Context, incoming, outcome) { ran = true },
	}

	h.run(message("hello"))

	if !ran || !strings.Contains(h.logs.String(), "message hook panicked") {
		t.Errorf("later hook ran = %v, log:\n%s", ran, h.logs)
	}
}
func TestSharedMessageGatesKeepDossierBehindSync(t *testing.T) {
	for _, tc := range []struct {
		name, content, covers string
		act                   bool
		wantHooks             int
	}{
		{"non-owner", "a message", "redaction", false, 0},
		{"bypass", " >> a message", "redaction", true, 0},
		{"outside all features", "a message", "everything", true, 0},
		{"outside redaction only", "a message", "redaction", true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, allPerms())
			s := &h.settings.s
			s.RandomChance = 0
			s.ChannelMode = store.ChannelsAllow
			s.Channels = []snowflake.ID{99999}
			s.ChannelsCover = tc.covers
			h.p.acts = func(incoming) bool { return tc.act }
			h.run(message(strings.TrimSpace(tc.content)))
			if len(h.outcomes) != tc.wantHooks || len(h.api.calls) != 0 {
				t.Fatalf("hooks %v, REST %v, want %d hooks and no REST", h.outcomes, h.api.calls, tc.wantHooks)
			}
		})
	}
}
