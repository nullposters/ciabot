package bot

import (
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"

	"github.com/nullposters/ciabot/impl/go/internal/store"
)

// Embed fixes that replace the message (spec section 8.5), the tracking sticker (8.6) and fake
// tracking tokens (8.7), through the whole pipeline.

const testSticker snowflake.ID = 70

// newReplaceHarness is pipelineWithFixer with embeds_mode replace.
func newReplaceHarness(t *testing.T) (*harness, *fakeEmbedAPI) {
	h, api := pipelineWithFixer(t)
	h.settings.s.EmbedsMode = store.EmbedsReplace
	h.settings.s.RandomChance = 0
	return h, api
}

func TestReplaceFixesTheMessage(t *testing.T) {
	h, api := newReplaceHarness(t)
	// Independent of redaction's switches.
	h.settings.s.Enabled, h.settings.s.PausedForever = false, true
	h.settings.s.ChannelMode, h.settings.s.Channels = store.ChannelsDeny, []snowflake.ID{testChannel}

	out := h.run(message("a bomb (https://x.com/a/status/1?s=20)."))

	if len(h.api.executes) != 1 || len(h.api.deleted) != 1 || len(h.api.takeBack) != 0 {
		t.Fatalf("calls = %v, want one replay and one delete", h.api.calls)
	}
	msg := h.api.executes[0].Msg
	if !regexp.MustCompile(`^a bomb \(https://fxtwitter\.com/a/status/1\?s=[0-9]{2}\)\.$`).MatchString(msg.Content) {
		t.Errorf("replay = %q", msg.Content)
	}
	if msg.Username != "Agent Nick" || msg.AllowedMentions == nil || len(msg.AllowedMentions.Parse) != 0 {
		t.Errorf("replay as %q with mentions %+v", msg.Username, msg.AllowedMentions)
	}
	if out.Replay == nil || !out.Fixed || out.Redacted {
		t.Errorf("outcome = %+v, want fixed and not redacted", out)
	}
	if len(api.replies) != 0 || len(api.updates) != 0 {
		t.Errorf("replies %+v, updates %+v; want none", api.replies, api.updates)
	}
}

func TestReplaceSharesOneReplayWithTheCoverUp(t *testing.T) {
	h, api := newReplaceHarness(t)
	out := h.run(message("a bomb https://instagram.com/p/AbC"))
	if len(h.api.executes) != 1 || len(h.api.deleted) != 1 {
		t.Fatalf("calls = %v, want one replay and one delete", h.api.calls)
	}
	if got, want := h.api.executes[0].Msg.Content, "a `[X]` https://kkinstagram.com/p/AbC"; got != want {
		t.Errorf("replay = %q, want %q", got, want)
	}
	if !out.Fixed || !out.Redacted || len(api.replies) != 0 {
		t.Errorf("outcome %+v, replies %+v; want both changes and no reply", out, api.replies)
	}
}

func TestReplaceFallsBackToReplying(t *testing.T) {
	const link = "https://instagram.com/p/AbC"
	noWebhooks := allPerms()
	noWebhooks.Perms = discord.PermissionManageMessages | discord.PermissionSendMessages | discord.PermissionEmbedLinks
	post := noWebhooks
	post.Perms |= discord.PermissionManageWebhooks
	post.ID, post.ThreadID, post.ForumPost = testMessage, testMessage, true
	post.Perms |= discord.PermissionSendMessagesInThreads
	tests := []struct {
		name  string
		ch    *channelInfo
		edit  func(*harness, *discord.Message)
		calls string
	}{
		{"attachment", nil, func(_ *harness, m *discord.Message) { m.Attachments = []discord.Attachment{{ID: 1}} }, ""},
		{"forum post opener", &post, func(*harness, *discord.Message) {}, ""},
		{"no Manage Webhooks", &noWebhooks, func(*harness, *discord.Message) {}, ""},
		{"too long", nil, func(_ *harness, m *discord.Message) { m.Content += " " + strings.Repeat("é", 1971) }, ""},
		{"posting fails", nil, func(h *harness, _ *discord.Message) {
			h.api.executeErrs = []error{discordErr(rest.JSONErrorCodeMissingAccess)}
		}, "GetWebhooks CreateWebhook Execute"},
		{"deleting fails", nil, func(h *harness, _ *discord.Message) {
			h.api.deleteErr = discordErr(rest.JSONErrorCodeMissingAccess)
		}, "GetWebhooks CreateWebhook Execute DeleteMessage DeleteReplay"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, api := newReplaceHarness(t)
			videos := &fakeVideos{}
			fixer := &embedFixer{settings: h.settings, channels: h.p.channels, api: api, rng: h.p.rng, log: h.p.log, videos: videos}
			if tt.ch != nil {
				h.p.channels = fakeChannels{info: *tt.ch}
				fixer.channels = h.p.channels
			}
			h.p.hooks = []messageHook{h.p.hooks[0], fixer.hook}
			m := message(link)
			tt.edit(h, &m)

			out := h.run(m)

			if got := strings.Join(h.api.calls, " "); got != tt.calls {
				t.Errorf("calls = %q, want %q", got, tt.calls)
			}
			if out.Replay != nil || out.Fixed {
				t.Errorf("outcome = %+v, want the original kept", out)
			}
			if len(api.replies) != 1 || api.replies[0].create.Content != "https://kkinstagram.com/p/AbC" || *api.replies[0].create.MessageReference.MessageID != testMessage {
				t.Fatalf("replies = %+v, want the fixed link to the original", api.replies)
			}
			if len(api.updates) != 1 {
				t.Errorf("updates = %+v, want the previews hidden", api.updates)
			}
			if len(videos.calls) != 0 {
				t.Errorf("fetched %+v; replace never uploads", videos.calls)
			}
		})
	}
}

// When the fixed text can't go out, a redacted message is replayed with the censored text alone and
// the links go in a reply to that replay.
func TestReplaceFallsBackToTheCensoredText(t *testing.T) {
	for name, edit := range map[string]func(*harness, *discord.Message){
		"posting fails": func(h *harness, _ *discord.Message) {
			h.api.executeErrs = []error{discordErr(rest.JSONErrorCodeMissingAccess)}
		},
		// The fixed link is 2 characters longer than the original, which is just what's too much.
		"too long": func(_ *harness, m *discord.Message) {
			m.Content += strings.Repeat("é", 2000-1-len([]rune(m.Content)))
		},
	} {
		t.Run(name, func(t *testing.T) {
			h, api := newReplaceHarness(t)
			m := message("bomb https://instagram.com/p/AbC ")
			edit(h, &m)
			out := h.run(m)
			if out.Replay == nil || !out.Redacted || out.Fixed || len(h.api.deleted) != 1 {
				t.Fatalf("outcome %+v, calls %v; want it redacted", out, h.api.calls)
			}
			last := h.api.executes[len(h.api.executes)-1].Msg.Content
			if !strings.HasPrefix(last, "`[X]` https://instagram.com/p/AbC") {
				t.Errorf("replay = %q, want the censored text with its link as written", last)
			}
			if len(api.replies) != 1 || *api.replies[0].create.MessageReference.MessageID != out.Replay.ID {
				t.Errorf("replies = %+v, want one to the replay", api.replies)
			}
		})
	}
}

func TestReplaceLeavesOthersAlone(t *testing.T) {
	for name, tt := range map[string]struct {
		text string
		edit func(*store.Settings)
	}{
		"no fixable link": {"see https://example.com/a?x=1", func(*store.Settings) {}},
		"embeds off":      {"https://instagram.com/p/A", func(s *store.Settings) { s.EmbedsEnabled = false }},
		"excluded": {"https://instagram.com/p/A", func(s *store.Settings) {
			s.Exclusions = []store.Exclusion{{User: testAuthor, Features: []store.Feature{store.FeatureEmbeds}}}
		}},
		"bypass": {">>https://instagram.com/p/A", func(*store.Settings) {}},
	} {
		t.Run(name, func(t *testing.T) {
			h, api := newReplaceHarness(t)
			h.settings.s.TrackingSticker = testSticker
			tt.edit(&h.settings.s)
			h.p.handle(t.Context(), incoming{GuildID: testGuild, Message: message(tt.text)})
			if len(h.api.calls) != 0 || len(api.replies) != 0 {
				t.Errorf("calls %v, replies %+v; want none", h.api.calls, api.replies)
			}
		})
	}
	// Excluded from redaction only: the links are still fixed.
	h, _ := newReplaceHarness(t)
	h.settings.s.Exclusions = []store.Exclusion{{User: testAuthor, Features: []store.Feature{store.FeatureRedaction}}}
	h.run(message("bomb https://instagram.com/p/A"))
	if len(h.api.executes) != 1 || h.api.executes[0].Msg.Content != "bomb https://kkinstagram.com/p/A" {
		t.Errorf("replays = %+v, want the link fixed and the word kept", h.api.executes)
	}
}

// stickers are the messages each sent sticker replied to.
func stickers(t *testing.T, api *fakeEmbedAPI) []snowflake.ID {
	t.Helper()
	var out []snowflake.ID
	for _, r := range api.replies {
		if len(r.create.StickerIDs) == 0 {
			continue
		}
		if len(r.create.StickerIDs) != 1 || r.create.StickerIDs[0] != testSticker || r.create.Content != "" {
			t.Errorf("sticker reply = %+v", r.create)
		}
		if am := r.create.AllowedMentions; am == nil || len(am.Parse) != 0 || am.RepliedUser {
			t.Errorf("sticker reply mentions = %+v, want none", am)
		}
		out = append(out, *r.create.MessageReference.MessageID)
	}
	return out
}

func TestStickerFollowsTheFix(t *testing.T) {
	const tracked = "https://instagram.com/p/A?igsh=abc https://x.com/a/status/1?s=20"

	h, api := newReplaceHarness(t)
	h.settings.s.TrackingSticker = testSticker
	out := h.run(message(tracked))
	if got := stickers(t, api); len(got) != 1 || got[0] != out.Replay.ID || len(api.replies) != 1 {
		t.Errorf("replace: replies %+v, want one sticker to the replay", api.replies)
	}

	h.settings.s.EmbedsMode = store.EmbedsReply
	api.replies = nil
	h.run(message(tracked))
	if got := stickers(t, api); len(got) != 1 || got[0] != testMessage || len(api.replies) != 2 {
		t.Errorf("reply: replies %+v, want the links and one sticker to the original", api.replies)
	}

	// No junk, or no fix: no sticker.
	api.replies = nil
	h.run(message("https://instagram.com/p/A"))
	if got := stickers(t, api); len(got) != 0 {
		t.Errorf("a clean link got a sticker")
	}
	api.createErr = errors.New("down")
	h.run(message(tracked))
	if len(h.logs.String()) == 0 || strings.Contains(h.logs.String(), "tracking sticker failed") {
		t.Error("tried to send a sticker though the fix didn't go out")
	}
}

func TestStickerChanceAndCooldown(t *testing.T) {
	h := newEmbedHarness(embedPerms())
	s := &h.settings.s
	s.TrackingSticker, s.TrackingStickerChance, s.TrackingStickerCooldown = testSticker, 50, 60
	start := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	draws := &fixtureDraws{t: t}
	h.f.rng = draws
	// send posts a tracked link at a time and reports whether it got the sticker. draw is the roll
	// it must use, or -1 when nothing may be drawn.
	send := func(user snowflake.ID, after time.Duration, draw int) bool {
		t.Helper()
		draws.draws = nil
		if draw >= 0 {
			draws.draws = []int{draw}
		}
		h.api.replies = nil
		m := message("https://x.com/a/status/1?s=20")
		m.ID, m.Author.ID = snowflake.New(start.Add(after)), user
		h.f.hook(t.Context(), incoming{GuildID: testGuild, Message: m}, outcome{})
		if len(draws.draws) != 0 {
			t.Errorf("after %s: the chance wasn't drawn", after)
		}
		return len(stickers(t, h.api)) == 1
	}
	if send(1, 0, 50) {
		t.Error("a roll at the chance got the sticker")
	}
	if !send(1, time.Second, 49) {
		t.Error("a roll below the chance got nothing; a lost roll starts no cooldown")
	}
	if send(1, 60*time.Second, -1) {
		t.Error("got a sticker within the cooldown")
	}
	if !send(2, 60*time.Second, 0) {
		t.Error("someone else's cooldown counted")
	}
	if !send(1, 61*time.Second, 0) {
		t.Error("the cooldown didn't end after 60 seconds")
	}
	// Without a cooldown, a chance of 100 still draws.
	s.TrackingStickerChance, s.TrackingStickerCooldown = 100, 0
	if !send(1, 62*time.Second, 99) {
		t.Error("a chance of 100 sent nothing")
	}
}

func TestStickerFailureStartsNoCooldown(t *testing.T) {
	h := newEmbedHarness(embedPerms())
	s := &h.settings.s
	s.TrackingSticker, s.TrackingStickerCooldown = testSticker, 3600
	in := incoming{GuildID: testGuild, Message: message("https://x.com/a/status/1?s=20")}
	h.api.createErr = errors.New("gone")
	h.f.sticker(t.Context(), h.f.log, in, outcome{}, *s)
	if !strings.Contains(h.logs.String(), "tracking sticker failed") {
		t.Errorf("failure not logged:\n%s", h.logs)
	}
	h.api.createErr = nil
	h.f.sticker(t.Context(), h.f.log, in, outcome{}, *s)
	h.f.sticker(t.Context(), h.f.log, in, outcome{}, *s)
	if got := stickers(t, h.api); len(got) != 1 {
		t.Errorf("%d stickers, want 1: a failed send starts no cooldown, a sent one does", len(got))
	}
}
