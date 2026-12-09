package bot

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"

	"github.com/nullposters/ciabot/impl/go/internal/store"
)

type sentReply struct {
	channel snowflake.ID
	create  discord.MessageCreate
}

type suppressed struct {
	channel, message snowflake.ID
	flags            discord.MessageFlags
}

type fakeEmbedAPI struct {
	replies   []sentReply
	updates   []suppressed
	createErr error
	updateErr error
}

func (f *fakeEmbedAPI) CreateMessage(ch snowflake.ID, m discord.MessageCreate, _ ...rest.RequestOpt) (*discord.Message, error) {
	if f.createErr != nil {
		return nil, f.createErr
	}
	f.replies = append(f.replies, sentReply{ch, m})
	return &discord.Message{ID: 9999, ChannelID: ch}, nil
}

func (f *fakeEmbedAPI) UpdateMessage(ch, msg snowflake.ID, u discord.MessageUpdate, _ ...rest.RequestOpt) (*discord.Message, error) {
	if f.updateErr != nil {
		return nil, f.updateErr
	}
	var flags discord.MessageFlags
	if u.Flags != nil {
		flags = *u.Flags
	}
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
	}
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
	if want := "https://kkinstagram.com/reel/AbC/\nhttps://fxtwitter.com/a/status/1"; r.create.Content != want {
		t.Errorf("reply = %q, want %q", r.create.Content, want)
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

// pipelineWithFixer is the cover-up pipeline (trigger word "bomb", always redacted) with the
// embed fixer as its hook.
func pipelineWithFixer(t *testing.T) (*harness, *fakeEmbedAPI) {
	ch := allPerms()
	ch.Perms |= discord.PermissionSendMessages | discord.PermissionEmbedLinks
	h := newHarness(t, ch)
	api := &fakeEmbedAPI{}
	fixer := &embedFixer{settings: h.settings, channels: fakeChannels{info: ch}, api: api, log: h.p.log}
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
