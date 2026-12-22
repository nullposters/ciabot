package bot

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/snowflake/v2"

	"github.com/nullposters/ciabot/impl/go/internal/config"
	"github.com/nullposters/ciabot/impl/go/internal/store"
)

func ptrTo[T any](v T) *T { return &v }

// runChange applies change to a copy of s and returns the copy, the reply and the error.
func runChange(t *testing.T, s store.Settings, change settingsChange) (store.Settings, string, error) {
	t.Helper()
	s.Words = slices.Clone(s.Words)
	s.Styles = slices.Clone(s.Styles)
	s.Channels = slices.Clone(s.Channels)
	s.EmbedFixes = slices.Clone(s.EmbedFixes)
	msg, err := change(&s)
	return s, msg, err
}

// wantUserError fails unless err is a userError whose text contains want.
func wantUserError(t *testing.T, err error, want string) {
	t.Helper()
	var ue userError
	if !errors.As(err, &ue) {
		t.Fatalf("error = %v, want a userError", err)
	}
	if !strings.Contains(ue.msg, want) {
		t.Errorf("userError = %q, want it to contain %q", ue.msg, want)
	}
}

func TestAdminCommandCreate(t *testing.T) {
	c := Commands(config.DossiersRoster)[1].(discord.SlashCommandCreate)
	if c.Name != "cia-admin" {
		t.Errorf("Name = %q", c.Name)
	}
	if !slices.Equal(c.Contexts, guildOnly) {
		t.Errorf("Contexts = %v, want guild only", c.Contexts)
	}
	perms := c.DefaultMemberPermissions.Value
	if perms == nil || *perms != discord.PermissionManageMessages {
		t.Errorf("DefaultMemberPermissions = %v, want Manage Messages", perms)
	}

	got := map[string][]string{}
	for _, opt := range c.Options {
		switch o := opt.(type) {
		case discord.ApplicationCommandOptionSubCommand:
			got[o.Name] = nil
		case discord.ApplicationCommandOptionSubCommandGroup:
			for _, s := range o.Options {
				got[o.Name] = append(got[o.Name], s.Name)
			}
		default:
			t.Fatalf("option %T at top level", opt)
		}
	}
	want := map[string][]string{
		"pause": nil, "resume": nil, "set": nil, "export": nil, "import": nil,
		"words":     {"add", "add-bulk", "remove", "list"},
		"styles":    {"add", "remove", "list"},
		"sync":      {"push"},
		"channels":  {"allow", "deny", "clear", "list", "scope"},
		"reactions": {"add", "remove", "list"}, "exclude": {"add", "remove", "list"},
		"tally":   {"create", "topic", "test", "delete", "reset", "list", "words-add", "words-remove", "reaction", "header", "cooldown", "skip-urls"},
		"embeds":  {"add", "remove", "list", "sticker"},
		"dossier": {"activate", "deactivate", "add-user", "remove-user", "set-topic", "topic-emoji", "remove-topic", "topics"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("subcommands = %v, want %v", got, want)
	}
}

func TestRouterHandlesAdminCommands(t *testing.T) {
	r := router(nil, slog.New(slog.DiscardHandler), config.DossiersRoster, nil, nil, "")
	slash := int(discord.ApplicationCommandTypeSlash)
	for _, p := range []string{
		"/cia-admin/pause", "/cia-admin/resume", "/cia-admin/set",
		"/cia-admin/words/add", "/cia-admin/words/remove", "/cia-admin/words/list",
		"/cia-admin/styles/add", "/cia-admin/styles/remove", "/cia-admin/styles/list",
		"/cia-admin/channels/allow", "/cia-admin/channels/deny", "/cia-admin/channels/clear", "/cia-admin/channels/list",
		"/cia-admin/embeds/add", "/cia-admin/embeds/remove", "/cia-admin/embeds/list", "/cia-admin/embeds/sticker",
		"/cia-admin/dossier/activate", "/cia-admin/dossier/deactivate", "/cia-admin/dossier/add-user",
		"/cia-admin/dossier/remove-user", "/cia-admin/dossier/set-topic", "/cia-admin/dossier/topic-emoji", "/cia-admin/dossier/remove-topic", "/cia-admin/dossier/topics",
		"/cia-admin/export", "/cia-admin/import",
	} {
		if !r.Match(p, discord.InteractionTypeApplicationCommand, slash) {
			t.Errorf("router has no handler for %s", p)
		}
	}
	button := int(discord.ComponentTypeButton)
	for _, c := range importButtons("abc")[0].(discord.ActionRowComponent).Components {
		id := c.(discord.ButtonComponent).CustomID
		if !r.Match(id, discord.InteractionTypeComponent, button) {
			t.Errorf("router has no handler for the button %s", id)
		}
	}
	for _, p := range []string{"/cia-admin/embeds/remove", "/cia-admin/embeds/sticker"} {
		if !r.Match(p, discord.InteractionTypeAutocomplete, slash) {
			t.Errorf("router has no autocomplete for %s", p)
		}
	}
	if r.Match("/cia-admin/words/nope", discord.InteractionTypeApplicationCommand, slash) {
		t.Error("router matched an unknown subcommand")
	}
}

func TestPauseChange(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	until := now.Add(90 * time.Minute)

	t.Run("duration", func(t *testing.T) {
		in := store.DefaultSettings()
		in.PausedForever = true
		got, msg, err := runChange(t, in, pauseChange("1h30m", now))
		if err != nil {
			t.Fatal(err)
		}
		if got.PausedForever || !got.PausedUntil.Equal(until) {
			t.Errorf("paused = %v / %v, want until %v", got.PausedForever, got.PausedUntil, until)
		}
		want := fmt.Sprintf("Redaction paused until <t:%d:f> (<t:%d:R>).", until.Unix(), until.Unix())
		if msg != want {
			t.Errorf("msg = %q, want %q", msg, want)
		}
	})
	t.Run("forever", func(t *testing.T) {
		in := store.DefaultSettings()
		in.PausedUntil = until
		got, msg, err := runChange(t, in, pauseChange("forever", now))
		if err != nil {
			t.Fatal(err)
		}
		if !got.PausedForever || !got.PausedUntil.IsZero() {
			t.Errorf("paused = %v / %v, want forever", got.PausedForever, got.PausedUntil)
		}
		if msg != "Redaction paused until someone runs `/cia-admin resume`." {
			t.Errorf("msg = %q", msg)
		}
	})
	t.Run("notes when switched off", func(t *testing.T) {
		in := store.DefaultSettings()
		in.Enabled = false
		_, msg, _ := runChange(t, in, pauseChange("forever", now))
		if !strings.HasSuffix(msg, "Note: redaction is switched off (`/cia-admin set enabled:True` turns it on).") {
			t.Errorf("msg = %q", msg)
		}
	})
	t.Run("bad duration changes nothing", func(t *testing.T) {
		in := store.DefaultSettings()
		got, _, err := runChange(t, in, pauseChange("soon", now))
		wantUserError(t, err, `"soon"`)
		if !reflect.DeepEqual(got, in) {
			t.Errorf("settings changed: %+v", got)
		}
	})
}

func TestResumeChange(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name string
		edit func(*store.Settings)
		want string
	}{
		{"paused forever", func(s *store.Settings) { s.PausedForever = true }, "Redaction resumed."},
		{"paused until", func(s *store.Settings) { s.PausedUntil = now.Add(time.Hour) }, "Redaction resumed."},
		{"pause over", func(s *store.Settings) { s.PausedUntil = now.Add(-time.Hour) }, "Redaction wasn't paused."},
		{"not paused", func(*store.Settings) {}, "Redaction wasn't paused."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := store.DefaultSettings()
			tt.edit(&in)
			got, msg, err := runChange(t, in, resumeChange(now))
			if err != nil || msg != tt.want {
				t.Errorf("got %q, %v; want %q", msg, err, tt.want)
			}
			if got.PausedForever || !got.PausedUntil.IsZero() {
				t.Errorf("still paused: %v / %v", got.PausedForever, got.PausedUntil)
			}
		})
	}
}

func TestAddWord(t *testing.T) {
	base := store.DefaultSettings()
	base.Words = []store.Word{{Text: "Bomb"}}

	t.Run("whole word, normalized", func(t *testing.T) {
		got, msg, err := runChange(t, base, addWord("  dirty \t  bomb ", "word"))
		if err != nil {
			t.Fatal(err)
		}
		want := []store.Word{{Text: "Bomb"}, {Text: "dirty bomb"}}
		if !reflect.DeepEqual(got.Words, want) {
			t.Errorf("Words = %v, want %v", got.Words, want)
		}
		if msg != "Added trigger word **dirty bomb** (whole word). 2 trigger words" {
			t.Errorf("msg = %q", msg)
		}
	})
	t.Run("substring", func(t *testing.T) {
		got, msg, err := runChange(t, base, addWord("js", "substring"))
		if err != nil {
			t.Fatal(err)
		}
		if w := got.Words[1]; w != (store.Word{Text: "js", Mode: store.MatchSubstring}) {
			t.Errorf("word = %+v", w)
		}
		if msg != "Added trigger word **js** (substring). 2 trigger words" {
			t.Errorf("msg = %q", msg)
		}
	})
	t.Run("markdown is escaped in the reply", func(t *testing.T) {
		_, msg, _ := runChange(t, store.DefaultSettings(), addWord("*_x_*", ""))
		if msg != `Added trigger word **\*\_x\_\*** (whole word). 1 trigger word` {
			t.Errorf("msg = %q", msg)
		}
	})
	t.Run("duplicate, any case", func(t *testing.T) {
		got, _, err := runChange(t, base, addWord("BOMB", ""))
		wantUserError(t, err, "**Bomb** is already a trigger word.")
		if len(got.Words) != 1 {
			t.Errorf("Words = %v", got.Words)
		}
	})
	t.Run("empty", func(t *testing.T) {
		_, _, err := runChange(t, base, addWord("   ", ""))
		wantUserError(t, err, "can't be empty")
	})
	t.Run("unknown mode", func(t *testing.T) {
		_, _, err := runChange(t, base, addWord("x", "regex"))
		wantUserError(t, err, "Unknown match mode")
	})
}

func TestRemoveWord(t *testing.T) {
	base := store.DefaultSettings()
	base.Words = []store.Word{{Text: "bomb"}, {Text: "Dirty Bomb"}, {Text: "js", Mode: store.MatchSubstring}}

	got, msg, err := runChange(t, base, removeWord(" dirty   BOMB "))
	if err != nil {
		t.Fatal(err)
	}
	want := []store.Word{{Text: "bomb"}, {Text: "js", Mode: store.MatchSubstring}}
	if !reflect.DeepEqual(got.Words, want) {
		t.Errorf("Words = %v, want %v", got.Words, want)
	}
	if msg != "Removed trigger word **Dirty Bomb**. 2 trigger words" {
		t.Errorf("msg = %q", msg)
	}

	_, _, err = runChange(t, base, removeWord("nope"))
	wantUserError(t, err, "**nope** isn't a trigger word.")
}

func TestAddAndRemoveStyle(t *testing.T) {
	base := store.DefaultSettings()
	base.Styles = []string{"[REDACTED]", "[GONE]"}

	got, msg, err := runChange(t, base, addStyle(" [NOPE] "))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.Styles, []string{"[REDACTED]", "[GONE]", "[NOPE]"}) || msg != "Added style `[NOPE]`. 3 styles" {
		t.Errorf("Styles = %v, msg = %q", got.Styles, msg)
	}

	_, _, err = runChange(t, base, addStyle("[GONE]"))
	wantUserError(t, err, "`[GONE]` is already a style.")

	got, msg, err = runChange(t, base, removeStyle("[GONE]"))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.Styles, []string{"[REDACTED]"}) || msg != "Removed style `[GONE]`. 1 style" {
		t.Errorf("Styles = %v, msg = %q", got.Styles, msg)
	}

	_, _, err = runChange(t, base, removeStyle("[gone]"))
	wantUserError(t, err, "isn't a style")

	last := store.DefaultSettings()
	last.Styles = []string{"[REDACTED]"}
	_, _, err = runChange(t, last, removeStyle("[REDACTED]"))
	wantUserError(t, err, "last style")
}

func TestSetChange(t *testing.T) {
	t.Run("several options", func(t *testing.T) {
		in := store.DefaultSettings()
		got, msg, err := runChange(t, in, setChange(setOptions{
			BaseChance: ptrTo(30), MaxChance: ptrTo(100), BypassPrefix: ptrTo(" !! "), Enabled: ptrTo(false),
		}))
		if err != nil {
			t.Fatal(err)
		}
		want := in
		want.BaseChance, want.MaxChance, want.BypassPrefix, want.Enabled = 30, 100, "!!", false
		if !reflect.DeepEqual(got, want) {
			t.Errorf("settings = %+v, want %+v", got, want)
		}
		wantMsg := "Saved.\nBase chance: 20% → 30%\nMax chance: 90% → 100%\nBypass prefix: `>>` → `!!`\nRedaction: on → off"
		if msg != wantMsg {
			t.Errorf("msg =\n%s\nwant\n%s", msg, wantMsg)
		}
	})
	t.Run("bypass off", func(t *testing.T) {
		got, msg, err := runChange(t, store.DefaultSettings(), setChange(setOptions{BypassPrefix: ptrTo("OFF")}))
		if err != nil || got.BypassPrefix != "" || msg != "Saved.\nBypass prefix: `>>` → off" {
			t.Errorf("got %q, %q, %v", got.BypassPrefix, msg, err)
		}
	})
	t.Run("escalation", func(t *testing.T) {
		got, _, err := runChange(t, store.DefaultSettings(), setChange(setOptions{Escalation: ptrTo(0)}))
		if err != nil || got.Escalation != 0 {
			t.Errorf("Escalation = %d, %v", got.Escalation, err)
		}
	})
	t.Run("nothing given", func(t *testing.T) {
		_, _, err := runChange(t, store.DefaultSettings(), setChange(setOptions{}))
		wantUserError(t, err, "Nothing to change")
	})
}

func TestListChannel(t *testing.T) {
	const a, b = snowflake.ID(111), snowflake.ID(222)

	got, msg, err := runChange(t, store.DefaultSettings(), listChannel(store.ChannelsAllow, a))
	if err != nil {
		t.Fatal(err)
	}
	if got.ChannelMode != store.ChannelsAllow || !slices.Equal(got.Channels, []snowflake.ID{a}) {
		t.Errorf("mode %q channels %v", got.ChannelMode, got.Channels)
	}
	if msg != "Added <#111>. The agency now works only in 1 listed channel." {
		t.Errorf("msg = %q", msg)
	}

	got, msg, err = runChange(t, got, listChannel(store.ChannelsAllow, b))
	if err != nil || !slices.Equal(got.Channels, []snowflake.ID{a, b}) {
		t.Fatalf("channels %v, %v", got.Channels, err)
	}
	if msg != "Added <#222>. The agency now works only in 2 listed channels." {
		t.Errorf("msg = %q", msg)
	}

	_, _, err = runChange(t, got, listChannel(store.ChannelsAllow, a))
	wantUserError(t, err, "<#111> is already on the list.")

	_, _, err = runChange(t, got, listChannel(store.ChannelsDeny, 333))
	wantUserError(t, err, "an allow list right now")

	got, msg, err = runChange(t, store.DefaultSettings(), listChannel(store.ChannelsDeny, a))
	if err != nil || got.ChannelMode != store.ChannelsDeny || msg != "Added <#111>. The agency now ignores 1 listed channel." {
		t.Errorf("deny: %q %v %q %v", got.ChannelMode, got.Channels, msg, err)
	}

	_, _, err = runChange(t, store.DefaultSettings(), listChannel(store.ChannelsDeny, 0))
	wantUserError(t, err, "Pick a channel")
}

func TestClearChannels(t *testing.T) {
	base := store.DefaultSettings()
	base.ChannelMode, base.Channels = store.ChannelsDeny, []snowflake.ID{1, 2}

	got, msg, err := runChange(t, base, clearChannels(0))
	if err != nil || got.ChannelMode != store.ChannelsAll || got.Channels != nil {
		t.Errorf("clear all: %q %v %v", got.ChannelMode, got.Channels, err)
	}
	if msg != "Channel list emptied. The agency works in every channel." {
		t.Errorf("msg = %q", msg)
	}

	got, msg, err = runChange(t, base, clearChannels(1))
	if err != nil || got.ChannelMode != store.ChannelsDeny || !slices.Equal(got.Channels, []snowflake.ID{2}) {
		t.Errorf("clear one: %q %v %v", got.ChannelMode, got.Channels, err)
	}
	if msg != "Removed <#1>. 1 channel left on the deny list." {
		t.Errorf("msg = %q", msg)
	}

	got, msg, _ = runChange(t, got, clearChannels(2))
	if got.ChannelMode != store.ChannelsAll || len(got.Channels) != 0 {
		t.Errorf("clear last: %q %v", got.ChannelMode, got.Channels)
	}
	if msg != "Removed <#2>. The list is empty, so the agency works in every channel." {
		t.Errorf("msg = %q", msg)
	}

	_, _, err = runChange(t, base, clearChannels(9))
	wantUserError(t, err, "<#9> isn't on the list.")
}

func TestLists(t *testing.T) {
	s := store.DefaultSettings()
	s.Words = []store.Word{{Text: "bomb"}, {Text: "js", Mode: store.MatchSubstring}, {Text: "a_b"}}
	s.Styles = []string{"[X]", "████"}

	tests := []struct {
		name string
		got  discord.MessageCreate
		want string
	}{
		{"words", wordsList(s), "**3 trigger words:**\n- bomb\n- js (substring)\n- a\\_b"},
		{"no words", wordsList(store.DefaultSettings()), "No trigger words yet. Add one with `/cia-admin words add`."},
		{"styles", stylesList(s), "**2 styles:**\n- `[X]`\n- `████`"},
		{"channels all", channelsList(store.DefaultSettings()), "The agency works in every channel."},
		{"channels allow", channelsList(store.Settings{ChannelMode: store.ChannelsAllow, Channels: []snowflake.ID{5, 6}}),
			"**The agency works only in these channels:**\n- <#5>\n- <#6>"},
		{"channels deny", channelsList(store.Settings{ChannelMode: store.ChannelsDeny, Channels: []snowflake.ID{5}}),
			"**The agency works everywhere except these channels:**\n- <#5>"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.got.Content != tt.want {
				t.Errorf("Content =\n%s\nwant\n%s", tt.got.Content, tt.want)
			}
			if tt.got.Flags != discord.MessageFlagEphemeral || tt.got.AllowedMentions == nil || len(tt.got.Files) != 0 {
				t.Errorf("message = %+v, want ephemeral, no mentions, no files", tt.got)
			}
		})
	}
}

func TestLongListIsAttached(t *testing.T) {
	s := store.DefaultSettings()
	for i := range store.MaxWords {
		s.Words = append(s.Words, store.Word{Text: fmt.Sprintf("word-number-%03d", i)})
	}
	got := wordsList(s)
	if got.Content != "**1000 trigger words** (attached, too long for one message)" {
		t.Errorf("Content = %q", got.Content)
	}
	if len(got.Files) != 1 || got.Files[0].Name != "trigger-words.txt" {
		t.Fatalf("Files = %+v", got.Files)
	}
	body, err := io.ReadAll(got.Files[0].Reader)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(body), "\n"), "\n")
	if len(lines) != store.MaxWords || lines[0] != "word-number-000" || lines[199] != "word-number-199" {
		t.Errorf("file has %d lines, first %q", len(lines), lines[0])
	}
}

func TestEscapeMarkdown(t *testing.T) {
	got := escapeMarkdown("a*b_c~d`e|f>g#h-i[j]k(l)m<@1>:n\\o é")
	want := `a\*b\_c\~d\` + "`" + `e\|f\>g\#h\-i\[j\]k\(l\)m\<@1\>\:n\\o é`
	if got != want {
		t.Errorf("escapeMarkdown = %q, want %q", got, want)
	}
}

func TestFailureReply(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	if got := failureReply(log, "x", "1", fmt.Errorf("wrapped: %w", userErrorf("bad input"))); got.Content != "bad input" {
		t.Errorf("user error reply = %q", got.Content)
	}
	got := failureReply(log, "x", "1", errors.New("disk on fire at /secret/path"))
	if !reflect.DeepEqual(got, errorMessage()) {
		t.Errorf("internal error reply = %+v, want errorMessage()", got)
	}
}

func TestApplyChange(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	const guild = snowflake.ID(42)

	t.Run("saves a valid change", func(t *testing.T) {
		msg, err := applyChange(ctx, st, guild, addWord("bomb", ""))
		if err != nil || msg != "Added trigger word **bomb** (whole word). 1 trigger word" {
			t.Fatalf("got %q, %v", msg, err)
		}
		s, _ := st.Settings(ctx, guild)
		if !reflect.DeepEqual(s.Words, []store.Word{{Text: "bomb"}}) {
			t.Errorf("stored words = %v", s.Words)
		}
	})
	t.Run("rejects what validation rejects, saves nothing", func(t *testing.T) {
		_, err := applyChange(ctx, st, guild, setChange(setOptions{BaseChance: ptrTo(95), BypassPrefix: ptrTo("way too long!")}))
		var ue userError
		if !errors.As(err, &ue) {
			t.Fatalf("err = %v, want userError", err)
		}
		want := "Not saved:\n- max chance \\(90\\) is below base chance \\(95\\)\n- bypass prefix is longer than 10 characters"
		if ue.msg != want {
			t.Errorf("msg =\n%s\nwant\n%s", ue.msg, want)
		}
		s, _ := st.Settings(ctx, guild)
		if s.BaseChance != store.DefaultBaseChance || s.BypassPrefix != store.DefaultBypassPrefix {
			t.Errorf("settings changed: %+v", s)
		}
	})
	t.Run("single problem reads as a sentence", func(t *testing.T) {
		_, err := applyChange(ctx, st, guild, addStyle("has `tick`"))
		wantUserError(t, err, "Not saved: redaction style \"has \\`tick\\`\" can't contain a backtick.")
	})
	t.Run("word limit", func(t *testing.T) {
		_, err := st.UpdateSettings(ctx, guild, func(s *store.Settings) error {
			s.Words = s.Words[:0]
			for i := range store.MaxWords {
				s.Words = append(s.Words, store.Word{Text: fmt.Sprintf("w%d", i)})
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = applyChange(ctx, st, guild, addWord("one more", ""))
		wantUserError(t, err, "at most 1000 words, got 1001")
	})
	t.Run("change error saves nothing", func(t *testing.T) {
		before, _ := st.Settings(ctx, guild)
		_, err := applyChange(ctx, st, guild, removeWord("nope"))
		wantUserError(t, err, "isn't a trigger word")
		after, _ := st.Settings(ctx, guild)
		if !reflect.DeepEqual(before, after) {
			t.Error("settings changed")
		}
	})
}
