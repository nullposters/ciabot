package bot

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"

	"github.com/nullposters/ciabot/impl/go/internal/media"
	"github.com/nullposters/ciabot/impl/go/internal/store"
)

type sentReply struct {
	channel snowflake.ID
	create  discord.MessageCreate
	// ctx is the context the request was given, and at when.
	ctx context.Context
	at  time.Time
}

// left is how long the reply's request had when it was made; ok is false if it had no deadline.
func (r sentReply) left() (time.Duration, bool) {
	deadline, ok := r.ctx.Deadline()
	return deadline.Sub(r.at), ok
}

// requestCtx is the context a call's options give its request; context.TODO, as in disgo, if none
// does.
func requestCtx(opts []rest.RequestOpt) context.Context {
	ctx := context.TODO()
	for _, opt := range opts {
		if c := applyTo(opt).Ctx; c != nil {
			ctx = c
		}
	}
	return ctx
}

// applyTo is what opt makes of an empty T. disgo keeps a request's settings in a type it doesn't
// export; T is found from what the option takes.
func applyTo[T any](opt func(*T)) *T {
	var settings T
	opt(&settings)
	return &settings
}

type suppressed struct {
	channel, message snowflake.ID
	flags            discord.MessageFlags
}

type fakeEmbedAPI struct {
	mu        sync.Mutex // guards replies and updates
	replies   []sentReply
	updates   []suppressed
	createErr error
	fileErr   error  // for messages with files only
	onFile    func() // called as a message with files is sent
	updateErr error
	typing    atomic.Int32
}

func (f *fakeEmbedAPI) CreateMessage(ch snowflake.ID, m discord.MessageCreate, opts ...rest.RequestOpt) (*discord.Message, error) {
	if f.createErr != nil {
		return nil, f.createErr
	}
	if len(m.Files) > 0 && f.onFile != nil {
		f.onFile()
	}
	if f.fileErr != nil && len(m.Files) > 0 {
		return nil, f.fileErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.replies = append(f.replies, sentReply{ch, m, requestCtx(opts), time.Now()})
	return &discord.Message{ID: 9999, ChannelID: ch}, nil
}

func (f *fakeEmbedAPI) SendTyping(snowflake.ID, ...rest.RequestOpt) error {
	f.typing.Add(1)
	return nil
}

// fakeVideos stands in for the media fetcher: every link has a video unless errs says otherwise.
type fakeVideos struct {
	calls []fetchCall
	errs  map[string]error
	hang  bool // wait for the context to end, like a stuck fetch
}

type fetchCall struct {
	url   string
	limit int64
}

func (f *fakeVideos) Fetch(ctx context.Context, url string, limit int64) (*media.Video, error) {
	f.calls = append(f.calls, fetchCall{url, limit})
	if f.hang {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if err := f.errs[url]; err != nil {
		return nil, err
	}
	return &media.Video{Name: "v.mp4", Data: []byte("video of " + url), How: "progressive"}, nil
}

func (f *fakeEmbedAPI) UpdateMessage(ch, msg snowflake.ID, u discord.MessageUpdate, _ ...rest.RequestOpt) (*discord.Message, error) {
	if f.updateErr != nil {
		return nil, f.updateErr
	}
	var flags discord.MessageFlags
	if u.Flags != nil {
		flags = *u.Flags
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.updates = append(f.updates, suppressed{ch, msg, flags})
	return &discord.Message{ID: msg, ChannelID: ch}, nil
}

type embedHarness struct {
	settings *fakeSettings
	api      *fakeEmbedAPI
	logs     *bytes.Buffer
	f        *embedFixer
}

// embedPerms are the permissions embed fixes use, in a regular channel.
func embedPerms() channelInfo {
	return channelInfo{
		ID: testChannel, WebhookChannelID: testChannel,
		Perms:      discord.PermissionSendMessages | discord.PermissionEmbedLinks | discord.PermissionManageMessages,
		PermsKnown: true,
	}
}

func newEmbedHarness(ch channelInfo) *embedHarness {
	h := &embedHarness{
		settings: &fakeSettings{s: store.DefaultSettings()},
		api:      &fakeEmbedAPI{},
		logs:     &bytes.Buffer{},
	}
	h.f = &embedFixer{
		settings: h.settings,
		channels: fakeChannels{info: ch},
		api:      h.api,
		log:      slog.New(slog.NewTextHandler(h.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		rng:      constRand(0),
	}
	h.settings.s.EmbedsMode = store.EmbedsReply
	return h
}

func (h *embedHarness) run(content string, out outcome) {
	m := message(content)
	h.f.hook(context.Background(), incoming{GuildID: testGuild, Message: m}, out)
}

func TestEmbedFixRepliesAndHidesPreviews(t *testing.T) {
	h := newEmbedHarness(embedPerms())
	h.run("look https://www.instagram.com/reel/AbC/?igsh=x and https://x.com/a/status/1", outcome{})

	if len(h.api.replies) != 1 {
		t.Fatalf("replies = %d, want 1", len(h.api.replies))
	}
	r := h.api.replies[0]
	// The tracking query is swapped for a fake one.
	if want := regexp.MustCompile(`^https://kkinstagram\.com/reel/AbC/\?igsh=[a-z]\nhttps://fxtwitter\.com/a/status/1$`); !want.MatchString(r.create.Content) {
		t.Errorf("reply = %q, want it to match %s", r.create.Content, want)
	}
	ref := r.create.MessageReference
	if r.channel != testChannel || ref == nil || *ref.MessageID != testMessage || *ref.ChannelID != testChannel || *ref.GuildID != testGuild {
		t.Errorf("reply goes to channel %s with reference %+v, want a reply to message %s", r.channel, ref, testMessage)
	}
	am := r.create.AllowedMentions
	if am == nil || am.Parse == nil || len(am.Parse) != 0 || am.RepliedUser {
		t.Errorf("allowed mentions = %+v, want none (no reply ping)", am)
	}
	if want := []suppressed{{testChannel, testMessage, discord.MessageFlagSuppressEmbeds}}; len(h.api.updates) != 1 || h.api.updates[0] != want[0] {
		t.Errorf("updates = %+v, want %+v", h.api.updates, want)
	}
}

func TestEmbedFixRepliesToReplay(t *testing.T) {
	h := newEmbedHarness(embedPerms())
	replay := &discord.Message{ID: 7777, ChannelID: testChannel, Flags: discord.MessageFlagCrossposted}
	h.run("https://instagram.com/p/AbC bomb", outcome{Replay: replay})

	if len(h.api.replies) != 1 || *h.api.replies[0].create.MessageReference.MessageID != replay.ID {
		t.Fatalf("replies = %+v, want one reply to the replay", h.api.replies)
	}
	want := suppressed{testChannel, replay.ID, discord.MessageFlagCrossposted | discord.MessageFlagSuppressEmbeds}
	if len(h.api.updates) != 1 || h.api.updates[0] != want {
		t.Errorf("updates = %+v, want %+v (other flags kept)", h.api.updates, want)
	}
}

func TestEmbedFixKeepsPreviewsWhenSomeLinkIsNotFixed(t *testing.T) {
	h := newEmbedHarness(embedPerms())
	h.run("https://instagram.com/p/AbC https://youtu.be/xyz", outcome{})
	if len(h.api.replies) != 1 {
		t.Fatalf("replies = %d, want 1", len(h.api.replies))
	}
	if len(h.api.updates) != 0 {
		t.Errorf("updates = %+v, want previews kept", h.api.updates)
	}
}

func TestEmbedFixNothingToDo(t *testing.T) {
	tests := []struct {
		name string
		edit func(*store.Settings)
		text string
	}{
		{"no links", func(*store.Settings) {}, "hello there"},
		{"link to another site", func(*store.Settings) {}, "https://youtu.be/xyz"},
		{"link without preview", func(*store.Settings) {}, "<https://instagram.com/p/AbC>"},
		{"switched off", func(s *store.Settings) { s.EmbedsEnabled = false }, "https://instagram.com/p/AbC"},
		{"no rules", func(s *store.Settings) { s.EmbedFixes = []store.EmbedFix{} }, "https://instagram.com/p/AbC"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newEmbedHarness(embedPerms())
			tt.edit(&h.settings.s)
			h.run(tt.text, outcome{})
			if len(h.api.replies) != 0 || len(h.api.updates) != 0 {
				t.Errorf("replies %+v, updates %+v; want nothing", h.api.replies, h.api.updates)
			}
		})
	}
}

func TestEmbedFixIgnoresRedactionSettings(t *testing.T) {
	// Spec 8.3: enabled, the pause, the bypass prefix and the channel lists don't stop embed fixes.
	h := newEmbedHarness(embedPerms())
	h.settings.s.Enabled = false
	h.settings.s.PausedForever = true
	h.settings.s.ChannelMode, h.settings.s.Channels = store.ChannelsDeny, []snowflake.ID{testChannel}
	h.run(">>https://instagram.com/p/AbC", outcome{})
	if len(h.api.replies) != 1 {
		t.Errorf("replies = %d, want 1", len(h.api.replies))
	}
}

func TestEmbedFixMissingPermissions(t *testing.T) {
	tests := []struct {
		name        string
		ch          channelInfo
		wantReplies int
		wantUpdates int
		wantLog     string
	}{
		{"no embed links", channelInfo{ID: testChannel, WebhookChannelID: testChannel, Perms: discord.PermissionSendMessages | discord.PermissionManageMessages, PermsKnown: true}, 0, 0, "Embed Links"},
		{"no send messages", channelInfo{ID: testChannel, WebhookChannelID: testChannel, Perms: discord.PermissionEmbedLinks | discord.PermissionManageMessages, PermsKnown: true}, 0, 0, "Send Messages"},
		{"no manage messages", channelInfo{ID: testChannel, WebhookChannelID: testChannel, Perms: discord.PermissionSendMessages | discord.PermissionEmbedLinks, PermsKnown: true}, 1, 0, "Manage Messages"},
		{"thread needs send in threads", channelInfo{ID: testThread, ThreadID: testThread, WebhookChannelID: testChannel, Perms: discord.PermissionSendMessages | discord.PermissionEmbedLinks | discord.PermissionManageMessages, PermsKnown: true}, 0, 0, "Send Messages in Threads"},
		{"thread with send in threads", channelInfo{ID: testThread, ThreadID: testThread, WebhookChannelID: testChannel, Perms: discord.PermissionSendMessagesInThreads | discord.PermissionEmbedLinks | discord.PermissionManageMessages, PermsKnown: true}, 1, 1, ""},
		{"unknown permissions rely on Discord", channelInfo{ID: testChannel, WebhookChannelID: testChannel}, 1, 1, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newEmbedHarness(tt.ch)
			h.run("https://instagram.com/p/AbC", outcome{})
			if len(h.api.replies) != tt.wantReplies || len(h.api.updates) != tt.wantUpdates {
				t.Errorf("replies %d, updates %d; want %d, %d", len(h.api.replies), len(h.api.updates), tt.wantReplies, tt.wantUpdates)
			}
			if tt.wantLog != "" && !strings.Contains(h.logs.String(), tt.wantLog) {
				t.Errorf("log doesn't name %s:\n%s", tt.wantLog, h.logs)
			}
		})
	}
}

func TestEmbedFixReplyFailsSkipsHiding(t *testing.T) {
	h := newEmbedHarness(embedPerms())
	h.api.createErr = discordErr(rest.JSONErrorCodeMissingAccess)
	h.run("https://instagram.com/p/AbC", outcome{})
	if len(h.api.updates) != 0 {
		t.Errorf("updates = %+v; previews must stay when the reply failed", h.api.updates)
	}
	if !strings.Contains(h.logs.String(), "reply failed") {
		t.Errorf("failure not logged:\n%s", h.logs)
	}
}

func TestEmbedFixHidingFailsIsLogged(t *testing.T) {
	h := newEmbedHarness(embedPerms())
	h.api.updateErr = errors.New("boom")
	h.run("https://instagram.com/p/AbC", outcome{})
	if len(h.api.replies) != 1 {
		t.Errorf("replies = %d, want the reply kept", len(h.api.replies))
	}
	if !strings.Contains(h.logs.String(), "hiding previews failed") {
		t.Errorf("failure not logged:\n%s", h.logs)
	}
}

func TestEmbedFixSettingsErrorDoesNothing(t *testing.T) {
	h := newEmbedHarness(embedPerms())
	h.settings.err = errors.New("db gone")
	h.run("https://instagram.com/p/AbC", outcome{})
	if len(h.api.replies) != 0 {
		t.Errorf("replies = %d, want 0", len(h.api.replies))
	}
}

// uploadPerms are embedPerms with Attach Files, for video uploads.
func uploadPerms() channelInfo {
	ch := embedPerms()
	ch.Perms |= discord.PermissionAttachFiles
	return ch
}

func newUploadHarness(ch channelInfo) (*embedHarness, *fakeVideos) {
	h := newEmbedHarness(ch)
	v := &fakeVideos{}
	h.f.videos = v
	return h, v
}

// replyText is a reply's text, or "<file: data>" for a video reply.
func replyText(t *testing.T, r sentReply) string {
	t.Helper()
	if len(r.create.Files) == 0 {
		return r.create.Content
	}
	if len(r.create.Files) != 1 || r.create.Content != "" {
		t.Errorf("video reply has %d files and text %q, want one file and no text", len(r.create.Files), r.create.Content)
	}
	data, err := io.ReadAll(r.create.Files[0].Reader)
	if err != nil {
		t.Fatal(err)
	}
	return "<" + r.create.Files[0].Name + ": " + string(data) + ">"
}

func replyTexts(t *testing.T, h *embedHarness) []string {
	t.Helper()
	var out []string
	for _, r := range h.api.replies {
		out = append(out, replyText(t, r))
	}
	return out
}

func TestEmbedFixUploadsVideosFirst(t *testing.T) {
	// Spec 8.8: each video is its own reply, in link order, then one reply with the links that
	// weren't uploaded; previews are hidden after all of them.
	h, v := newUploadHarness(uploadPerms())
	h.run("https://x.com/a/status/1 then https://www.instagram.com/reel/AbC/?igsh=track and https://instagram.com/p/Two", outcome{})

	wantCalls := []fetchCall{
		{"https://www.instagram.com/reel/AbC/", defaultUploadLimit}, // no tracking query
		{"https://instagram.com/p/Two", defaultUploadLimit},
	}
	if !slices.Equal(v.calls, wantCalls) {
		t.Errorf("fetches = %+v, want %+v", v.calls, wantCalls)
	}
	want := []string{
		"<v.mp4: video of https://www.instagram.com/reel/AbC/>",
		"<v.mp4: video of https://instagram.com/p/Two>",
		"https://fxtwitter.com/a/status/1",
	}
	if got := replyTexts(t, h); !slices.Equal(got, want) {
		t.Errorf("replies = %q, want %q", got, want)
	}
	for _, r := range h.api.replies {
		ref, am := r.create.MessageReference, r.create.AllowedMentions
		if r.channel != testChannel || ref == nil || *ref.MessageID != testMessage {
			t.Errorf("reply %+v isn't a reply to the message", r)
		}
		if am == nil || len(am.Parse) != 0 || am.RepliedUser {
			t.Errorf("allowed mentions = %+v, want none", am)
		}
	}
	if len(h.api.updates) != 1 {
		t.Errorf("updates = %+v, want previews hidden once", h.api.updates)
	}
	if h.api.typing.Load() == 0 {
		t.Error("no typing indicator while fetching")
	}
}

func TestEmbedFixOnlyVideosSendsNoLinkReply(t *testing.T) {
	h, _ := newUploadHarness(uploadPerms())
	h.run("https://instagram.com/reel/AbC", outcome{})
	if got := replyTexts(t, h); len(got) != 1 || !strings.HasPrefix(got[0], "<v.mp4:") {
		t.Errorf("replies = %q, want the video alone", got)
	}
	if len(h.api.updates) != 1 {
		t.Errorf("updates = %+v, want previews hidden: an uploaded link counts as fixed", h.api.updates)
	}
}

func TestEmbedFixUploadFallsBackToLink(t *testing.T) {
	// Spec 8.8: a video that can't be fetched, or whose reply fails, gets its fixed link instead.
	t.Run("fetch fails", func(t *testing.T) {
		h, v := newUploadHarness(uploadPerms())
		v.errs = map[string]error{"https://instagram.com/reel/Big": media.ErrTooBig}
		h.run("https://instagram.com/reel/Big https://instagram.com/reel/Ok", outcome{})
		want := []string{"<v.mp4: video of https://instagram.com/reel/Ok>", "https://kkinstagram.com/reel/Big"}
		if got := replyTexts(t, h); !slices.Equal(got, want) {
			t.Errorf("replies = %q, want %q", got, want)
		}
		if len(h.api.updates) != 1 {
			t.Errorf("updates = %+v, want previews hidden", h.api.updates)
		}
	})
	t.Run("video reply fails", func(t *testing.T) {
		h, _ := newUploadHarness(uploadPerms())
		h.api.fileErr = discordErr(rest.JSONErrorCodeMissingAccess)
		h.run("https://instagram.com/reel/AbC", outcome{})
		if got := replyTexts(t, h); !slices.Equal(got, []string{"https://kkinstagram.com/reel/AbC"}) {
			t.Errorf("replies = %q, want the link", got)
		}
		if !strings.Contains(h.logs.String(), "video reply failed") {
			t.Errorf("failure not logged:\n%s", h.logs)
		}
	})
}

func TestEmbedFixNoUploads(t *testing.T) {
	tests := []struct {
		name    string
		ch      channelInfo
		edit    func(*embedHarness)
		wantLog string
	}{
		{"no Attach Files", embedPerms(), func(*embedHarness) {}, "Attach Files"},
		{"rule doesn't upload", uploadPerms(), func(h *embedHarness) { h.settings.s.EmbedFixes[0].Upload = false }, ""},
		{"no fetcher", uploadPerms(), func(h *embedHarness) { h.f.videos = nil }, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, v := newUploadHarness(tt.ch)
			tt.edit(h)
			h.run("https://instagram.com/reel/AbC", outcome{})
			if len(v.calls) != 0 {
				t.Errorf("fetched %+v, want nothing", v.calls)
			}
			if got := replyTexts(t, h); !slices.Equal(got, []string{"https://kkinstagram.com/reel/AbC"}) {
				t.Errorf("replies = %q, want the link", got)
			}
			if tt.wantLog != "" && !strings.Contains(h.logs.String(), tt.wantLog) {
				t.Errorf("log doesn't name %s:\n%s", tt.wantLog, h.logs)
			}
		})
	}
}

func TestEmbedFixUploadsWithUnknownPermissions(t *testing.T) {
	h, v := newUploadHarness(channelInfo{ID: testChannel, WebhookChannelID: testChannel})
	h.run("https://instagram.com/reel/AbC", outcome{})
	if len(v.calls) != 1 || len(h.api.replies) != 1 || len(h.api.replies[0].create.Files) != 1 {
		t.Errorf("fetches %+v, replies %+v; want the upload tried, Discord decides", v.calls, h.api.replies)
	}
}

func TestEmbedFixUploadUsesServerLimit(t *testing.T) {
	h, v := newUploadHarness(uploadPerms())
	h.f.limit = func(g snowflake.ID) int64 {
		if g != testGuild {
			t.Errorf("limit asked for guild %s", g)
		}
		return 50 << 20
	}
	h.run("https://instagram.com/reel/AbC", outcome{})
	if len(v.calls) != 1 || v.calls[0].limit != 50<<20 {
		t.Errorf("fetches = %+v, want the server's 50 MiB limit", v.calls)
	}
}

func TestEmbedFixUploadsReplyToReplay(t *testing.T) {
	h, _ := newUploadHarness(uploadPerms())
	replay := &discord.Message{ID: 7777, ChannelID: testChannel}
	h.run("https://instagram.com/reel/AbC bomb", outcome{Replay: replay})
	if len(h.api.replies) != 1 || *h.api.replies[0].create.MessageReference.MessageID != replay.ID {
		t.Errorf("replies = %+v, want the video replying to the replay", h.api.replies)
	}
}

func TestEmbedFixLinksSurviveSlowVideos(t *testing.T) {
	// The videos' time running out, or the pipeline's, never costs the links (spec 8.8 step 4).
	h, v := newUploadHarness(uploadPerms())
	v.hang = true
	h.f.uploadFor = 50 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // the pipeline's deadline is long gone by the time the links go out
	h.f.hook(ctx, incoming{GuildID: testGuild, Message: message("https://instagram.com/reel/A https://instagram.com/reel/B")}, outcome{})

	want := []string{"https://kkinstagram.com/reel/A\nhttps://kkinstagram.com/reel/B"}
	if got := replyTexts(t, h); !slices.Equal(got, want) {
		t.Errorf("replies = %q, want %q", got, want)
	}
	if len(h.api.updates) != 1 {
		t.Errorf("updates = %+v, want previews hidden", h.api.updates)
	}
}

func TestEmbedFixShutdownStopsVideos(t *testing.T) {
	h, v := newUploadHarness(uploadPerms())
	v.hang = true
	stopping, stop := context.WithCancel(context.Background())
	h.f.stopping = stopping
	stop()
	done := make(chan struct{})
	go func() {
		h.run("https://instagram.com/reel/A", outcome{})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the hook is still fetching after shutdown")
	}
	if got := replyTexts(t, h); !slices.Equal(got, []string{"https://kkinstagram.com/reel/A"}) {
		t.Errorf("replies = %q, want the link", got)
	}
}

func TestEmbedFixHoldsTheSlotThroughThePost(t *testing.T) {
	// One video at a time is in memory: the slot is only free once the video is posted.
	h, _ := newUploadHarness(uploadPerms())
	h.f.slot = make(chan struct{}, 1)
	h.api.onFile = func() {
		if len(h.f.slot) != 1 {
			t.Error("the slot was free while a video was being posted")
		}
	}
	h.run("https://instagram.com/reel/A https://instagram.com/reel/B", outcome{})
	if len(h.f.slot) != 0 {
		t.Error("the slot is still held after the hook")
	}
	if n := len(h.api.replies); n != 2 {
		t.Errorf("replies = %d, want both videos", n)
	}
}

func TestEmbedFixWaitsForTheSlot(t *testing.T) {
	h, v := newUploadHarness(uploadPerms())
	h.f.slot = make(chan struct{}, 1)
	h.f.slot <- struct{}{} // another message's video, never done
	h.f.uploadFor = 50 * time.Millisecond
	h.run("https://instagram.com/reel/A", outcome{})
	if len(v.calls) != 0 {
		t.Errorf("fetched %+v without the slot", v.calls)
	}
	if got := replyTexts(t, h); !slices.Equal(got, []string{"https://kkinstagram.com/reel/A"}) {
		t.Errorf("replies = %q, want the link", got)
	}
}

func TestEmbedFixLinksWithoutAVideoDontWait(t *testing.T) {
	// A rule that uploads, for a site videos aren't fetched from, or for a page that isn't a video's:
	// the links go out at once, whatever another message's video is doing.
	h, v := newUploadHarness(uploadPerms())
	h.f.slot = make(chan struct{}, 1)
	h.f.slot <- struct{}{} // another message's video, never done
	h.f.uploadFor = time.Minute
	start := time.Now()
	h.run("https://instagram.com/someone", outcome{})
	if took := time.Since(start); len(v.calls) != 0 || took > 10*time.Second || h.api.typing.Load() != 0 {
		t.Errorf("fetched %+v, typed %d times, took %v; want none of it", v.calls, h.api.typing.Load(), took)
	}
	if got := replyTexts(t, h); !slices.Equal(got, []string{"https://kkinstagram.com/someone"}) {
		t.Errorf("replies = %q, want the link", got)
	}
}

func TestEmbedFixNoTypingWithoutUploads(t *testing.T) {
	h, _ := newUploadHarness(uploadPerms())
	h.run("https://x.com/a/status/1", outcome{})
	if n := h.api.typing.Load(); n != 0 {
		t.Errorf("typing sent %d times for a message with nothing to upload", n)
	}
}

func TestEmbedFixFetchErrorLogHasNoAddress(t *testing.T) {
	h, v := newUploadHarness(uploadPerms())
	v.errs = map[string]error{"https://instagram.com/reel/A": &url.Error{Op: "Get", URL: "https://cdn.example/v.mp4?sig=secret", Err: errors.New("timeout")}}
	h.run("https://instagram.com/reel/A", outcome{})
	if strings.Contains(h.logs.String(), "secret") {
		t.Errorf("log holds the signed address:\n%s", h.logs)
	}
}

// fakeOffer is a fetch's error that offers a re-encode, as the media fetcher's does.
type fakeOffer struct {
	cause error
	secs  float64
	run   func(ctx context.Context) (*media.Video, error)
}

func (o *fakeOffer) Error() string                                 { return o.cause.Error() + " (a re-encode may fit)" }
func (o *fakeOffer) Unwrap() error                                 { return o.cause }
func (o *fakeOffer) Run(ctx context.Context) (*media.Video, error) { return o.run(ctx) }
func (o *fakeOffer) Seconds() float64                              { return o.secs }

// reencoded is what a fakeOffer's run returns when it works.
func reencoded() *media.Video {
	return &media.Video{Name: "v.mp4", Data: []byte("re-encoded"), How: "re-encoded 480p 810 kbps", Format: "hd"}
}

// untilDone waits for ctx to end, as an encode that never finishes would, and returns its error.
func untilDone(ctx context.Context) (*media.Video, error) {
	select {
	case <-ctx.Done():
		return nil, fmt.Errorf("re-encode: %w", ctx.Err())
	case <-time.After(30 * time.Second):
		return nil, errors.New("the re-encode was never stopped")
	}
}

func TestEmbedFixReencodeOutlivesUploadTimeout(t *testing.T) {
	// A re-encode takes longer than a message's videos get. It runs on time of its own, and so does
	// posting what it made: the message's time is over by then.
	h, v := newUploadHarness(uploadPerms())
	h.f.uploadFor = 40 * time.Millisecond
	h.f.encodeFor = time.Minute
	v.errs = map[string]error{"https://instagram.com/reel/Big": &fakeOffer{cause: media.ErrTooBig, secs: 120, run: func(ctx context.Context) (*media.Video, error) {
		time.Sleep(150 * time.Millisecond) // well past uploadFor
		if err := ctx.Err(); err != nil {
			t.Errorf("the re-encode's context ended with the message's time: %v", err)
		}
		deadline, ok := ctx.Deadline()
		if left := time.Until(deadline); !ok || left > time.Minute || left < 50*time.Second {
			t.Errorf("the re-encode has %v left (deadline: %v), want what's left of encodeFor's minute", left, ok)
		}
		return reencoded(), nil
	}}}
	h.run("https://instagram.com/reel/Big https://instagram.com/reel/Next", outcome{})

	// The video is posted, which a context that had ended would have stopped. The message's next
	// link has no time left for its video, and isn't fetched.
	want := []string{"<v.mp4: re-encoded>", "https://kkinstagram.com/reel/Next"}
	if got := replyTexts(t, h); !slices.Equal(got, want) {
		t.Errorf("replies = %q, want %q", got, want)
	}
	if want := []fetchCall{{"https://instagram.com/reel/Big", defaultUploadLimit}}; !slices.Equal(v.calls, want) {
		t.Errorf("fetches = %+v, want %+v", v.calls, want)
	}
	if len(h.api.updates) != 1 {
		t.Errorf("updates = %+v, want previews hidden", h.api.updates)
	}
	for _, want := range []string{"re-encoding the video to fit", "uploaded the video", "video_secs=120", " encode=", `how="re-encoded 480p 810 kbps"`, "format=hd"} {
		if !strings.Contains(h.logs.String(), want) {
			t.Errorf("log lacks %q:\n%s", want, h.logs)
		}
	}
}

func TestEmbedFixReencodeGetsItsBudget(t *testing.T) {
	// With nothing overridden: a re-encode gets media.EncodeBudget, which a message's videos don't
	// have, and the post of what it made gets postTimeout, counted from the end of the encode.
	h, v := newUploadHarness(uploadPerms())
	var encode time.Duration
	v.errs = map[string]error{"https://instagram.com/reel/Big": &fakeOffer{cause: media.ErrTooBig, secs: 120, run: func(ctx context.Context) (*media.Video, error) {
		if deadline, ok := ctx.Deadline(); ok {
			encode = time.Until(deadline)
		}
		return reencoded(), nil
	}}}
	h.run("https://instagram.com/reel/Big https://x.com/a/status/1", outcome{})
	if got := replyTexts(t, h); !slices.Equal(got, []string{"<v.mp4: re-encoded>", "https://fxtwitter.com/a/status/1"}) {
		t.Fatalf("replies = %q, want the video and the other link", got)
	}
	const slack = 10 * time.Second
	if encode > media.EncodeBudget || encode < media.EncodeBudget-slack {
		t.Errorf("the re-encode had %v, want media.EncodeBudget (%v)", encode, media.EncodeBudget)
	}
	if media.EncodeBudget <= uploadTimeout {
		t.Errorf("media.EncodeBudget is %v, no more than the %v a message's videos get", media.EncodeBudget, uploadTimeout)
	}
	post, link := h.api.replies[0], h.api.replies[1]
	if left, ok := post.left(); !ok || left > postTimeout || left < postTimeout-slack {
		t.Errorf("the video's post had %v (deadline: %v), want postTimeout (%v)", left, ok, postTimeout)
	}
	// A minute or so: more than any request gets, and no more than a message's videos get in all.
	if postTimeout <= restTimeout || postTimeout > uploadTimeout {
		t.Errorf("postTimeout is %v, want more than restTimeout (%v) and at most uploadTimeout (%v)", postTimeout, restTimeout, uploadTimeout)
	}
	// The post is held to that time and not to restTimeout; the link's reply is, like any request.
	if !hasOwnTime(post.ctx) {
		t.Error("the video's post isn't marked to take its own time: it would be cut at restTimeout")
	}
	if left, ok := link.left(); hasOwnTime(link.ctx) || !ok || left > replyTimeout {
		t.Errorf("the link's reply had %v (deadline: %v), own time: %v; want replyTimeout at most, and restTimeout to hold", left, ok, hasOwnTime(link.ctx))
	}
}

func TestEmbedFixVideoPostTakesItsOwnTime(t *testing.T) {
	// A video that was fetched as it is: its post has what's left of the message's time for its
	// videos, and isn't cut at restTimeout either.
	h, _ := newUploadHarness(uploadPerms())
	h.run("https://instagram.com/reel/AbC https://x.com/a/status/1", outcome{})
	if got := replyTexts(t, h); len(got) != 2 || !strings.HasPrefix(got[0], "<v.mp4:") {
		t.Fatalf("replies = %q, want the video and the other link", got)
	}
	post, link := h.api.replies[0], h.api.replies[1]
	if left, ok := post.left(); !hasOwnTime(post.ctx) || !ok || left > uploadTimeout || left < uploadTimeout-10*time.Second {
		t.Errorf("the video's post had %v (deadline: %v), own time: %v; want what's left of uploadTimeout, as its own", left, ok, hasOwnTime(post.ctx))
	}
	if hasOwnTime(link.ctx) {
		t.Error("the link's reply is marked to take its own time, want restTimeout to hold it")
	}
}

func TestEmbedFixFreesMemoryBeforeReencode(t *testing.T) {
	// A fetch that ends in an offer may have downloaded files and dropped them. That memory goes
	// back to the system before ffmpeg starts, not when the video is out.
	h, v := newUploadHarness(uploadPerms())
	freed, before := 0, -1
	h.f.freeMemory = func() { freed++ }
	v.errs = map[string]error{"https://instagram.com/reel/Big": &fakeOffer{cause: media.ErrNoH264, secs: 60, run: func(context.Context) (*media.Video, error) {
		before = freed
		return reencoded(), nil
	}}}
	h.run("https://instagram.com/reel/Big", outcome{})
	if before != 1 || freed != 2 {
		t.Errorf("memory was freed %d times before the re-encode and %d times in all, want once before it and once when the video is out", before, freed)
	}
	// A video that needs no re-encode: once, when it's out.
	h, _ = newUploadHarness(uploadPerms())
	freed = 0
	h.f.freeMemory = func() { freed++ }
	h.run("https://instagram.com/reel/AbC", outcome{})
	if freed != 1 {
		t.Errorf("memory was freed %d times for a video posted as it is, want once", freed)
	}
}

func TestEmbedFixReencodeTimesOut(t *testing.T) {
	h, v := newUploadHarness(uploadPerms())
	h.f.encodeFor = 40 * time.Millisecond
	v.errs = map[string]error{"https://instagram.com/reel/Big": &fakeOffer{cause: media.ErrTooBig, secs: 200, run: untilDone}}
	start := time.Now()
	h.run("https://instagram.com/reel/Big", outcome{})
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("the hook took %v, want the re-encode stopped when its time ran out", took)
	}
	if got := replyTexts(t, h); !slices.Equal(got, []string{"https://kkinstagram.com/reel/Big"}) {
		t.Errorf("replies = %q, want the link", got)
	}
	for _, want := range []string{"re-encode failed, posting the link", "video_secs=200", " encode=", "deadline exceeded"} {
		if !strings.Contains(h.logs.String(), want) {
			t.Errorf("log lacks %q:\n%s", want, h.logs)
		}
	}
}

func TestEmbedFixShutdownStopsReencode(t *testing.T) {
	h, v := newUploadHarness(uploadPerms())
	stopping, stop := context.WithCancel(context.Background())
	defer stop()
	h.f.stopping = stopping
	started := make(chan struct{})
	v.errs = map[string]error{"https://instagram.com/reel/Big": &fakeOffer{cause: media.ErrTooBig, secs: 200, run: func(ctx context.Context) (*media.Video, error) {
		close(started)
		return untilDone(ctx)
	}}}
	done := make(chan struct{})
	go func() {
		h.run("https://instagram.com/reel/Big", outcome{})
		close(done)
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the re-encode never started")
	}
	stop()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the hook is still re-encoding after shutdown")
	}
	if got := replyTexts(t, h); !slices.Equal(got, []string{"https://kkinstagram.com/reel/Big"}) {
		t.Errorf("replies = %q, want the link", got)
	}
	if !strings.Contains(h.logs.String(), "re-encode failed, posting the link") || !strings.Contains(h.logs.String(), "context canceled") {
		t.Errorf("log doesn't say the re-encode was stopped:\n%s", h.logs)
	}
}

func TestEmbedFixNoPostAfterShutdown(t *testing.T) {
	// A re-encode that ends just as the bot shuts down has a video and no time left to post it: the
	// link goes out, as it does when the encode is stopped.
	h, v := newUploadHarness(uploadPerms())
	stopping, stop := context.WithCancel(context.Background())
	defer stop()
	h.f.stopping = stopping
	v.errs = map[string]error{"https://instagram.com/reel/Big": &fakeOffer{cause: media.ErrTooBig, secs: 60, run: func(context.Context) (*media.Video, error) {
		stop()
		return reencoded(), nil
	}}}
	h.run("https://instagram.com/reel/Big", outcome{})
	if got := replyTexts(t, h); !slices.Equal(got, []string{"https://kkinstagram.com/reel/Big"}) {
		t.Errorf("replies = %q, want the link", got)
	}
	if !strings.Contains(h.logs.String(), "no time left to post the video") {
		t.Errorf("log doesn't say why the video wasn't posted:\n%s", h.logs)
	}
}

func TestEmbedFixHoldsTheSlotThroughReencode(t *testing.T) {
	// One video at a time is fetched, encoded and in memory: the slot is held from the fetch through
	// the re-encode to the post.
	h, v := newUploadHarness(uploadPerms())
	h.f.slot = make(chan struct{}, 1)
	steps := 0
	held := func(when string) {
		steps++
		if len(h.f.slot) != 1 {
			t.Errorf("the slot was free while the video was %s", when)
		}
	}
	v.errs = map[string]error{"https://instagram.com/reel/Big": &fakeOffer{cause: media.ErrTooBig, secs: 60, run: func(context.Context) (*media.Video, error) {
		held("re-encoded")
		return reencoded(), nil
	}}}
	h.api.onFile = func() { held("posted") }
	h.run("https://instagram.com/reel/Big", outcome{})
	if steps != 2 {
		t.Errorf("%d of the re-encode and the post happened, want both", steps)
	}
	if len(h.f.slot) != 0 {
		t.Error("the slot is still held after the hook")
	}
	if got := replyTexts(t, h); !slices.Equal(got, []string{"<v.mp4: re-encoded>"}) {
		t.Errorf("replies = %q, want the video", got)
	}
}

func TestEmbedFixTypingLastsThroughReencode(t *testing.T) {
	h, v := newUploadHarness(uploadPerms())
	h.f.uploadFor = 30 * time.Millisecond
	h.f.typingTick = 5 * time.Millisecond
	var before, after int32
	v.errs = map[string]error{"https://instagram.com/reel/Big": &fakeOffer{cause: media.ErrTooBig, secs: 60, run: func(context.Context) (*media.Video, error) {
		time.Sleep(150 * time.Millisecond) // the message's time is over
		before = h.api.typing.Load()
		time.Sleep(150 * time.Millisecond)
		after = h.api.typing.Load()
		return reencoded(), nil
	}}}
	h.run("https://instagram.com/reel/Big", outcome{})
	if after <= before {
		t.Errorf("typing was sent %d times by the end of the message's time and %d times later in the re-encode, want it kept up", before, after)
	}
	// It stops when the video is out.
	n := h.api.typing.Load()
	time.Sleep(60 * time.Millisecond)
	if now := h.api.typing.Load(); now != n {
		t.Errorf("typing was sent %d more times after the hook", now-n)
	}
}

func TestEmbedFixEncodeLogHasNoAddress(t *testing.T) {
	signed := &url.Error{Op: "Get", URL: "https://cdn.example/v.mp4?sig=secret", Err: errors.New("timeout")}
	h, v := newUploadHarness(uploadPerms())
	v.errs = map[string]error{"https://instagram.com/reel/A": &fakeOffer{cause: signed, secs: 60, run: func(context.Context) (*media.Video, error) {
		return nil, fmt.Errorf("re-encode: %w", signed)
	}}}
	h.run("https://instagram.com/reel/A", outcome{})
	for _, want := range []string{"re-encoding the video to fit", "re-encode failed, posting the link"} {
		if !strings.Contains(h.logs.String(), want) {
			t.Errorf("log lacks %q:\n%s", want, h.logs)
		}
	}
	if strings.Contains(h.logs.String(), "secret") || strings.Contains(h.logs.String(), "cdn.example") {
		t.Errorf("log holds the signed address:\n%s", h.logs)
	}
}

func TestUploadLimit(t *testing.T) {
	for tier, want := range map[discord.PremiumTier]int64{
		discord.PremiumTierNone: 20 << 20,
		discord.PremiumTier1:    20 << 20,
		discord.PremiumTier2:    50 << 20,
		discord.PremiumTier3:    100 << 20,
	} {
		if got := uploadLimit(tier); got != want {
			t.Errorf("uploadLimit(%d) = %d, want %d", tier, got, want)
		}
	}
}

// pipelineWithFixer is the cover-up pipeline (trigger word "bomb", always redacted) with the
// embed fixer as its hook.
func pipelineWithFixer(t *testing.T) (*harness, *fakeEmbedAPI) {
	ch := allPerms()
	ch.Perms |= discord.PermissionSendMessages | discord.PermissionEmbedLinks
	h := newHarness(t, ch)
	api := &fakeEmbedAPI{}
	fixer := &embedFixer{settings: h.settings, channels: fakeChannels{info: ch}, api: api, rng: h.p.rng, log: h.p.log}
	h.settings.s.EmbedsMode = store.EmbedsReply
	h.p.hooks = append(h.p.hooks, fixer.hook)
	return h, api
}

func TestEmbedFixAfterCoverUpRepliesToReplay(t *testing.T) {
	h, api := pipelineWithFixer(t)
	out := h.run(message("a bomb https://instagram.com/p/AbC"))
	if out.Replay == nil {
		t.Fatal("cover-up didn't replace the message")
	}
	if len(api.replies) != 1 || *api.replies[0].create.MessageReference.MessageID != out.Replay.ID {
		t.Fatalf("replies = %+v, want one reply to replay %s", api.replies, out.Replay.ID)
	}
	if len(api.updates) != 1 || api.updates[0].message != out.Replay.ID {
		t.Errorf("updates = %+v, want the replay's previews hidden", api.updates)
	}
}

func TestEmbedFixSkipsBotsAndWebhooks(t *testing.T) {
	for _, edit := range []func(*discord.Message){
		func(m *discord.Message) { m.Author.Bot = true },                       // the bot's own replies, and other bots
		func(m *discord.Message) { id := snowflake.ID(55); m.WebhookID = &id }, // replays
	} {
		h, api := pipelineWithFixer(t)
		m := message("https://instagram.com/p/AbC")
		edit(&m)
		h.run(m)
		if len(api.replies) != 0 {
			t.Errorf("replied to a bot or webhook message: %+v", api.replies)
		}
	}
}

func TestEmbedFixLowMemoryNote(t *testing.T) {
	// The video's tools were stopped, or one failed, for want of memory: the link goes out with a note
	// before it, and a warning with the memory used and the limit is logged.
	stopped := fmt.Errorf("resolve: %w", &media.MemoryError{Tool: "yt-dlp", Used: 900 << 20, Limit: 1 << 30})
	ownLimit := &media.MemoryError{Tool: "ffmpeg", ToolLimit: 256 << 20}
	for _, tt := range []struct {
		name string
		err  error
		logs []string
	}{
		{"the bot stopped the fetch", stopped, []string{"level=WARN", "service is low on memory", "tool=yt-dlp", "used_bytes=943718400", "limit_bytes=1073741824"}},
		{"a tool hit its own limit", ownLimit, []string{"level=WARN", "ran out of memory", "tool=ffmpeg", "tool_limit_bytes=268435456"}},
		{"the bot stopped the re-encode", &fakeOffer{cause: media.ErrTooBig, secs: 60, run: func(context.Context) (*media.Video, error) {
			return nil, fmt.Errorf("re-encode: %w", &media.MemoryError{Tool: "ffmpeg", Used: 880 << 20, Limit: 1 << 30})
		}}, []string{"level=WARN", "service is low on memory", "tool=ffmpeg", "used_bytes=922746880", "video_secs=60"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h, v := newUploadHarness(uploadPerms())
			v.errs = map[string]error{"https://instagram.com/reel/Big": tt.err}
			h.run("https://instagram.com/reel/Big https://instagram.com/reel/Ok", outcome{})
			want := []string{"<v.mp4: video of https://instagram.com/reel/Ok>", lowMemoryNote + "\nhttps://kkinstagram.com/reel/Big"}
			if got := replyTexts(t, h); !slices.Equal(got, want) {
				t.Errorf("replies = %q, want %q", got, want)
			}
			if len(h.api.updates) != 1 {
				t.Errorf("updates = %+v, want previews hidden", h.api.updates)
			}
			for _, w := range tt.logs {
				if !strings.Contains(h.logs.String(), w) {
					t.Errorf("log lacks %q:\n%s", w, h.logs)
				}
			}
		})
	}
	if lowMemoryNote != "Stopped processing the video because the bot was running low on memory. Here's the link instead." {
		t.Errorf("lowMemoryNote = %q", lowMemoryNote)
	}
}

func TestEmbedFixOtherFailuresPostTheLinkAlone(t *testing.T) {
	for name, err := range map[string]error{
		"too big":   media.ErrTooBig,
		"a failure": errors.New("yt-dlp: exit status 1: ERROR: login required"),
		"re-encode fails": &fakeOffer{cause: media.ErrTooBig, secs: 60, run: func(context.Context) (*media.Video, error) {
			return nil, errors.New("re-encode: ffmpeg: exit status 1: Invalid data")
		}},
	} {
		h, v := newUploadHarness(uploadPerms())
		v.errs = map[string]error{"https://instagram.com/reel/Big": err}
		h.run("https://instagram.com/reel/Big", outcome{})
		if got := replyTexts(t, h); !slices.Equal(got, []string{"https://kkinstagram.com/reel/Big"}) {
			t.Errorf("%s: replies = %q, want the link alone", name, got)
		}
	}
}

func TestEmbedFixLowMemoryNoteOnlyWhenItFits(t *testing.T) {
	// The links come first: with no room left for the note, the reply goes without it.
	h, v := newUploadHarness(uploadPerms())
	v.errs = map[string]error{"https://instagram.com/reel/Big": &media.MemoryError{Tool: "yt-dlp", Used: 9, Limit: 10}}
	long := "https://x.com/a/status/1?" + strings.Repeat("a", maxReplyLen-len("https://kkinstagram.com/reel/Big")-len("https://fxtwitter.com/a/status/1?")-1)
	h.run("https://instagram.com/reel/Big "+long, outcome{})
	got := replyTexts(t, h)
	if len(got) != 1 || strings.Contains(got[0], lowMemoryNote) || !strings.HasPrefix(got[0], "https://kkinstagram.com/reel/Big\n") {
		t.Errorf("replies = %q, want both links and no note", got)
	}
	if len(got) == 1 && utf8.RuneCountInString(got[0]) > maxReplyLen {
		t.Errorf("reply is %d characters, over %d", utf8.RuneCountInString(got[0]), maxReplyLen)
	}
}
