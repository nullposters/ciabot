package store

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/disgoorg/snowflake/v2"
)

const guild = snowflake.ID(111111111111111111)

func TestDefaultSettings(t *testing.T) {
	want := Settings{
		Enabled:      true,
		RandomChance: 50, RandomWordChance: 800, RandomMode: "words", ChannelsCover: "redaction", TalliesEnabled: true, ReactionsEnabled: true,
		BaseChance:   20,
		Escalation:   15,
		MaxChance:    90,
		BypassPrefix: ">>",
		Words:        []Word{},
		Styles: []string{
			"[REDACTED]", "[REDACTED BY CIA]", "[REDACTED BY FBI]", "[REDACTED BY NSA]",
			"[REDACTED BY MI6]", "[REDACTED BY KGB]", "[EXPUNGED]", "[CLASSIFIED]",
			"[DATA EXPUNGED]", "[MESSAGE SCRUBBED BY THE CCP]", "[BLOCKED BY CIA]",
			"[REMOVED FOR NATIONAL SECURITY]", "[THIS WORD DOES NOT EXIST]", "████████", "********",
		},
		EmbedsEnabled: true,
		EmbedFixes: []EmbedFix{
			{Site: "instagram.com", Host: "kkinstagram.com", Upload: true},
			{Site: "twitter.com", Host: "fxtwitter.com"},
			{Site: "x.com", Host: "fxtwitter.com"},
			{Site: "tiktok.com", Host: "tnktok.com"},
			{Site: "reddit.com", Host: "rxddit.com"},
			{Site: "bsky.app", Host: "bskx.app"},
		},
		EmbedsMode:            "replace",
		TrackingStickerChance: 100,
	}
	got := DefaultSettings()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("DefaultSettings() =\n%+v\nwant\n%+v", got, want)
	}
	if err := got.Validate(); err != nil {
		t.Errorf("defaults don't validate: %v", err)
	}
}

func TestDefaultSettingsAreIndependentCopies(t *testing.T) {
	a := DefaultSettings()
	a.Styles[0] = "changed"
	a.EmbedFixes[0].Host = "changed.test"
	b := DefaultSettings()
	if b.Styles[0] != "[REDACTED]" || b.EmbedFixes[0].Host != "kkinstagram.com" {
		t.Error("changing one DefaultSettings() result changed the next")
	}
}

func TestSettingsValidate(t *testing.T) {
	tests := []struct {
		name    string
		edit    func(*Settings)
		wantErr string // substring; empty means valid
	}{
		{"defaults", func(*Settings) {}, ""},
		{"words in both modes", func(s *Settings) {
			s.Words = []Word{{Text: "bomb"}, {Text: "dirty bomb", Mode: MatchWord}, {Text: "js", Mode: MatchSubstring}}
		}, ""},
		{"channel allow list", func(s *Settings) { s.ChannelMode, s.Channels = ChannelsAllow, []snowflake.ID{1, 2} }, ""},
		{"empty bypass prefix turns bypass off", func(s *Settings) { s.BypassPrefix = "" }, ""},
		{"all chances zero", func(s *Settings) { s.BaseChance, s.Escalation, s.MaxChance = 0, 0, 0 }, ""},
		{"base chance over 100", func(s *Settings) { s.BaseChance, s.MaxChance = 101, 101 }, "base chance must be between 0 and 100"},
		{"negative escalation", func(s *Settings) { s.Escalation = -1 }, "escalation must be between 0 and 100"},
		{"max below base", func(s *Settings) { s.BaseChance, s.MaxChance = 50, 40 }, "max chance (40) is below base chance (50)"},
		{"prefix with spaces", func(s *Settings) { s.BypassPrefix = ">> " }, "bypass prefix can't start or end with spaces"},
		{"prefix too long", func(s *Settings) { s.BypassPrefix = strings.Repeat(">", MaxBypassPrefix+1) }, "bypass prefix is longer"},
		{"empty word", func(s *Settings) { s.Words = []Word{{Text: "  "}} }, "word is empty"},
		{"padded word", func(s *Settings) { s.Words = []Word{{Text: " bomb"}} }, `word " bomb" can't start or end with spaces`},
		{"word too long", func(s *Settings) { s.Words = []Word{{Text: strings.Repeat("a", MaxWordLen+1)}} }, "is longer than"},
		{"unknown mode", func(s *Settings) { s.Words = []Word{{Text: "bomb", Mode: "regex"}} }, `unknown match mode "regex"`},
		{"duplicate word ignoring case", func(s *Settings) { s.Words = []Word{{Text: "Bomb"}, {Text: "bomb"}} }, `word "bomb" is listed twice`},
		{"too many words", func(s *Settings) {
			s.Words = make([]Word, MaxWords+1)
			for i := range s.Words {
				s.Words[i] = Word{Text: fmt.Sprintf("w%d", i)}
			}
		}, "at most 1000 words"},
		{"no styles", func(s *Settings) { s.Styles = nil }, "at least one redaction style"},
		{"blank style", func(s *Settings) { s.Styles = []string{" "} }, "redaction style is empty"},
		{"style with backtick", func(s *Settings) { s.Styles = []string{"[RE`DACTED]"} }, "can't contain a backtick"},
		{"duplicate style", func(s *Settings) { s.Styles = []string{"[X]", "[X]"} }, `"[X]" is listed twice`},
		{"style too long", func(s *Settings) { s.Styles = []string{strings.Repeat("x", MaxStyleLen+1)} }, "is longer than"},
		{"unknown channel mode", func(s *Settings) { s.ChannelMode = "maybe" }, `unknown channel mode "maybe"`},
		{"zero channel", func(s *Settings) { s.Channels = []snowflake.ID{0} }, "channel ID is zero"},
		{"duplicate channel", func(s *Settings) { s.Channels = []snowflake.ID{5, 5} }, "channel 5 is listed twice"},
		{"no embed fixes", func(s *Settings) { s.EmbedFixes = nil }, ""},
		{"duplicate embed site", func(s *Settings) {
			s.EmbedFixes = append(s.EmbedFixes, EmbedFix{Site: "instagram.com", Host: "other.example"})
		}, "embed-fix site instagram.com is listed twice"},
		{"embed host under its site", func(s *Settings) {
			s.EmbedFixes = []EmbedFix{{Site: "instagram.com", Host: "dd.instagram.com"}}
		}, "part of instagram.com itself"},
		{"embed site not normalized", func(s *Settings) {
			s.EmbedFixes = []EmbedFix{{Site: "www.instagram.com", Host: "kkinstagram.com"}}
		}, "must be written like"},
		{"too many embed fixes", func(s *Settings) {
			s.EmbedFixes = make([]EmbedFix, 21)
			for i := range s.EmbedFixes {
				s.EmbedFixes[i] = EmbedFix{Site: fmt.Sprintf("s%d.test", i), Host: "fix.example"}
			}
		}, "at most 20 embed-fix sites"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := DefaultSettings()
			tt.edit(&s)
			err := s.Validate()
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("Validate() = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Validate() = %v, want error containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestSettingsValidateReportsEveryProblem(t *testing.T) {
	s := DefaultSettings()
	s.BaseChance = -1
	s.Styles = nil
	s.ChannelMode = "nope"
	err := s.Validate()
	for _, want := range []string{"base chance", "redaction style", "channel mode"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Validate() = %v, want it to mention %q", err, want)
		}
	}
}

func TestPaused(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	tests := []struct {
		name string
		s    Settings
		want bool
	}{
		{"not paused", Settings{}, false},
		{"paused until later", Settings{PausedUntil: now.Add(time.Minute)}, true},
		{"pause ended", Settings{PausedUntil: now.Add(-time.Minute)}, false},
		{"pause ends exactly now", Settings{PausedUntil: now}, false},
		{"paused forever", Settings{PausedForever: true}, true},
	}
	for _, tt := range tests {
		if got := tt.s.Paused(now); got != tt.want {
			t.Errorf("%s: Paused() = %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestSettingsDefaultWhenMissing(t *testing.T) {
	s := openTemp(t)
	got, err := s.Settings(context.Background(), guild)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, DefaultSettings()) {
		t.Errorf("Settings() for a new guild = %+v, want defaults", got)
	}

	var n int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM guild_settings").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("Settings() wrote %d rows; loading must not write", n)
	}
}

func TestSettingsRoundTrip(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()
	want := Settings{
		Enabled:       false,
		BaseChance:    5,
		Escalation:    50,
		MaxChance:     100,
		BypassPrefix:  "!!",
		Words:         []Word{{Text: "bomb"}, {Text: "dirty bomb", Mode: MatchWord}, {Text: "js", Mode: MatchSubstring}},
		Styles:        []string{"[GONE]"},
		ChannelMode:   ChannelsDeny,
		Channels:      []snowflake.ID{222222222222222222, 333333333333333333},
		PausedUntil:   time.Date(2030, 5, 6, 7, 8, 9, 0, time.UTC),
		PausedForever: false,
		EmbedsEnabled: false,
		EmbedFixes:    []EmbedFix{{Site: "youtube.com", Host: "yt.example", KeepQuery: true}},
		EmbedsMode:    EmbedsReply, TrackingSticker: 444444444444444444, TrackingStickerChance: 40, TrackingStickerCooldown: 3600,
	}
	if err := s.SaveSettings(ctx, guild, want); err != nil {
		t.Fatal(err)
	}
	got, err := s.Settings(ctx, guild)
	if err != nil {
		t.Fatal(err)
	}
	if !got.PausedUntil.Equal(want.PausedUntil) {
		t.Errorf("PausedUntil = %v, want %v", got.PausedUntil, want.PausedUntil)
	}
	got.PausedUntil = want.PausedUntil
	if !reflect.DeepEqual(got, want) {
		t.Errorf("round trip =\n%+v\nwant\n%+v", got, want)
	}

	// Other guilds are untouched.
	other, err := s.Settings(ctx, guild+1)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(other, DefaultSettings()) {
		t.Errorf("other guild = %+v, want defaults", other)
	}
}

func TestSaveSettingsOverwrites(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()
	first := DefaultSettings()
	first.BaseChance = 10
	second := DefaultSettings()
	second.BaseChance = 30
	if err := s.SaveSettings(ctx, guild, first); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveSettings(ctx, guild, second); err != nil {
		t.Fatal(err)
	}
	got, err := s.Settings(ctx, guild)
	if err != nil {
		t.Fatal(err)
	}
	if got.BaseChance != 30 {
		t.Errorf("BaseChance = %d, want 30", got.BaseChance)
	}
}

func TestSaveSettingsRejectsInvalid(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()
	bad := DefaultSettings()
	bad.MaxChance = 200
	if err := s.SaveSettings(ctx, guild, bad); err == nil {
		t.Fatal("SaveSettings accepted invalid settings")
	}
	got, err := s.Settings(ctx, guild)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, DefaultSettings()) {
		t.Error("invalid settings were stored")
	}
}

func TestSettingsMissingFieldsGetDefaults(t *testing.T) {
	// A row written before a field existed loads with that field's default.
	s := openTemp(t)
	ctx := context.Background()
	if _, err := s.db.ExecContext(ctx, "INSERT INTO guild_settings (guild_id, settings, updated_at) VALUES (?, ?, 0)",
		int64(guild), `{"enabled":false,"base_chance":33}`); err != nil {
		t.Fatal(err)
	}
	got, err := s.Settings(ctx, guild)
	if err != nil {
		t.Fatal(err)
	}
	want := DefaultSettings()
	want.RandomChance = 0
	want.EmbedsMode = EmbedsReply
	want.Enabled = false
	want.BaseChance = 33
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Settings() =\n%+v\nwant\n%+v", got, want)
	}
}

func TestEmbedFixUploadStoredBeforeItExisted(t *testing.T) {
	// Rules saved before upload existed: Instagram's gets it on (spec section 8.1), whatever its
	// host; others get it off. A stored value, false included, is kept.
	s := openTemp(t)
	ctx := context.Background()
	raw := `{"embed_fixes":[` +
		`{"site":"instagram.com","host":"ddinstagram.com","keep_query":false},` +
		`{"site":"x.com","host":"fxtwitter.com","keep_query":false},` +
		`{"site":"tiktok.com","host":"tnktok.com","keep_query":false,"upload":true}]}`
	if _, err := s.db.ExecContext(ctx, "INSERT INTO guild_settings (guild_id, settings, updated_at) VALUES (?, ?, 0)",
		int64(guild), raw); err != nil {
		t.Fatal(err)
	}
	got, err := s.Settings(ctx, guild)
	if err != nil {
		t.Fatal(err)
	}
	want := []EmbedFix{
		{Site: "instagram.com", Host: "ddinstagram.com", Upload: true},
		{Site: "x.com", Host: "fxtwitter.com"},
		{Site: "tiktok.com", Host: "tnktok.com", Upload: true},
	}
	if !reflect.DeepEqual(got.EmbedFixes, want) {
		t.Fatalf("EmbedFixes = %+v, want %+v", got.EmbedFixes, want)
	}

	// Switched off and saved: it stays off.
	if _, err := s.UpdateSettings(ctx, guild, func(st *Settings) error {
		st.EmbedFixes[0].Upload = false
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	got, err = s.Settings(ctx, guild)
	if err != nil {
		t.Fatal(err)
	}
	if got.EmbedFixes[0].Upload {
		t.Error("instagram.com upload came back on after being saved off")
	}
}

func TestSettingsNoEmbedFixesStaysEmpty(t *testing.T) {
	// Removing every rule must not bring the defaults back on the next load.
	s := openTemp(t)
	ctx := context.Background()
	for _, fixes := range [][]EmbedFix{nil, {}} {
		st := DefaultSettings()
		st.EmbedFixes = fixes
		if err := s.SaveSettings(ctx, guild, st); err != nil {
			t.Fatal(err)
		}
		got, err := s.Settings(ctx, guild)
		if err != nil {
			t.Fatal(err)
		}
		if got.EmbedFixes == nil || len(got.EmbedFixes) != 0 {
			t.Errorf("saved %#v, loaded %#v; want an empty, non-nil list", fixes, got.EmbedFixes)
		}
	}
}

func TestSettingsCorruptRow(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()
	if _, err := s.db.ExecContext(ctx, "INSERT INTO guild_settings (guild_id, settings, updated_at) VALUES (?, 'not json', 0)",
		int64(guild)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Settings(ctx, guild); err == nil {
		t.Fatal("Settings() returned no error for a corrupt row")
	}
}

func TestEnsureGuild(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()

	created, err := s.EnsureGuild(ctx, guild)
	if err != nil {
		t.Fatal(err)
	}
	if !created {
		t.Error("EnsureGuild on a new guild reported nothing created")
	}
	st, err := s.Settings(ctx, guild)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(st, DefaultSettings()) {
		t.Errorf("settings after EnsureGuild = %+v, want defaults", st)
	}
	tallies, err := s.Tallies(ctx, guild)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(tallies, DefaultTallies()) {
		t.Errorf("tallies after EnsureGuild = %+v, want %+v", tallies, DefaultTallies())
	}
}

func TestEnsureGuildDoesNotResurrectDeletedDefaults(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()
	if _, err := s.EnsureGuild(ctx, guild); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteTally(ctx, guild, "js"); err != nil {
		t.Fatal(err)
	}
	custom := DefaultSettings()
	custom.BaseChance = 1
	if err := s.SaveSettings(ctx, guild, custom); err != nil {
		t.Fatal(err)
	}

	created, err := s.EnsureGuild(ctx, guild)
	if err != nil {
		t.Fatal(err)
	}
	if created {
		t.Error("second EnsureGuild reported something created")
	}
	if _, err := s.Tally(ctx, guild, "js"); !errors.Is(err, ErrNotFound) {
		t.Errorf("deleted js tally came back: err = %v", err)
	}
	st, err := s.Settings(ctx, guild)
	if err != nil {
		t.Fatal(err)
	}
	if st.BaseChance != 1 {
		t.Errorf("EnsureGuild overwrote settings: BaseChance = %d", st.BaseChance)
	}
}

func TestLimitsCountCharactersNotBytes(t *testing.T) {
	s := DefaultSettings()
	s.Styles = []string{strings.Repeat("█", MaxStyleLen)} // 3 bytes per rune
	s.Words = []Word{{Text: strings.Repeat("é", MaxWordLen)}}
	if err := s.Validate(); err != nil {
		t.Fatalf("Validate() = %v, want nil for %d-character multibyte text", err, MaxStyleLen)
	}
	s.Styles = []string{strings.Repeat("█", MaxStyleLen+1)}
	if err := s.Validate(); err == nil || !strings.Contains(err.Error(), "characters") {
		t.Fatalf("Validate() = %v, want a too-long style error", err)
	}
}

func TestUpdateSettings(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()

	// Starts from the defaults when the guild has nothing stored.
	got, err := s.UpdateSettings(ctx, guild, func(st *Settings) error {
		st.Words = append(st.Words, Word{Text: "bomb"})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	want := DefaultSettings()
	want.Words = []Word{{Text: "bomb"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("UpdateSettings returned %+v, want %+v", got, want)
	}
	stored, err := s.Settings(ctx, guild)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(stored, want) {
		t.Errorf("stored %+v, want %+v", stored, want)
	}
}

func TestUpdateSettingsSavesNothingOnError(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()
	boom := errors.New("boom")

	if _, err := s.UpdateSettings(ctx, guild, func(st *Settings) error {
		st.BaseChance = 1
		return boom
	}); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the callback's error", err)
	}
	if _, err := s.UpdateSettings(ctx, guild, func(st *Settings) error {
		st.BaseChance = 500 // invalid
		return nil
	}); err == nil {
		t.Fatal("UpdateSettings saved invalid settings")
	}
	got, err := s.Settings(ctx, guild)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, DefaultSettings()) {
		t.Errorf("settings changed after failed updates: %+v", got)
	}
}

func TestUpdateSettingsConcurrentEditsAreNotLost(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()
	const n = 20
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := s.UpdateSettings(ctx, guild, func(st *Settings) error {
				st.Words = append(st.Words, Word{Text: fmt.Sprintf("w%d", i)})
				return nil
			})
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.Settings(ctx, guild)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Words) != n {
		t.Errorf("%d words stored, want %d (an update was lost)", len(got.Words), n)
	}
}

func TestLegacySettingsKeepRandomRedactionOff(t *testing.T) {
	st, err := decodeSettings(`{"base_chance":25}`, 1)
	if err != nil {
		t.Fatal(err)
	}
	if st.RandomChance != 0 || st.RandomWordChance != 800 || !st.TalliesEnabled || !st.ReactionsEnabled || st.BaseChance != 25 {
		t.Fatalf("legacy settings decoded as %+v", st)
	}
	st, err = decodeSettings(`{"random_chance":50}`, 1)
	if err != nil || st.RandomChance != 50 {
		t.Fatalf("explicit settings decoded as %+v (%v)", st, err)
	}
}

// A server stored before embeds_mode existed keeps getting replies, also once it is saved again; a
// new server gets replace.
func TestEmbedsModeStoredBeforeItExisted(t *testing.T) {
	s, ctx := openTemp(t), context.Background()
	if _, err := s.db.ExecContext(ctx, "INSERT INTO guild_settings (guild_id, settings, updated_at) VALUES (?, ?, 0)",
		int64(guild), `{"enabled":true,"embeds_enabled":true}`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.EnsureGuild(ctx, guild); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateSettings(ctx, guild, func(st *Settings) error { st.BaseChance = 1; return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := s.EnsureGuild(ctx, guild+1); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[snowflake.ID]string{guild: EmbedsReply, guild + 1: EmbedsReplace} {
		got, err := s.Settings(ctx, id)
		if err != nil || got.EmbedsMode != want || got.TrackingSticker != 0 || got.TrackingStickerChance != 100 || got.TrackingStickerCooldown != 0 {
			t.Errorf("server %s = %+v, %v; want mode %s and no sticker", id, got, err, want)
		}
	}
}

func TestValidateStickerAndMode(t *testing.T) {
	for name, edit := range map[string]func(*Settings){
		"mode":              func(s *Settings) { s.EmbedsMode = "upload" },
		"chance 0":          func(s *Settings) { s.TrackingStickerChance = 0 },
		"chance 101":        func(s *Settings) { s.TrackingStickerChance = 101 },
		"negative cooldown": func(s *Settings) { s.TrackingStickerCooldown = -1 },
		"cooldown too long": func(s *Settings) { s.TrackingStickerCooldown = 7*24*3600 + 1 },
	} {
		st := DefaultSettings()
		edit(&st)
		if st.Validate() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	st := DefaultSettings()
	st.TrackingStickerCooldown = 7 * 24 * 3600
	if err := st.Validate(); err != nil {
		t.Errorf("a 7 day cooldown: %v", err)
	}
}
