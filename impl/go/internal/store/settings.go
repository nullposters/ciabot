package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/disgoorg/snowflake/v2"

	"github.com/nullposters/ciabot/impl/go/internal/embed"
)

// MatchMode says how a trigger or tally word matches message text.
type MatchMode string

// Match modes. The empty mode means MatchWord.
const (
	// MatchWord matches whole words only; surrounding punctuation doesn't stop
	// a match. Multi-word phrases are allowed.
	MatchWord MatchMode = "word"
	// MatchSubstring matches anywhere, inside other words too.
	MatchSubstring MatchMode = "substring"
)

// Valid reports whether m is a known mode (the empty mode counts as MatchWord).
func (m MatchMode) Valid() bool { return m == "" || m == MatchWord || m == MatchSubstring }

// Word is a trigger or tally word with its match mode.
type Word struct {
	Text string    `json:"text"`
	Mode MatchMode `json:"mode,omitempty"`
}

// EmbedFix is an embed-fix rule (spec section 8.1): links to Site, or any of its subdomains,
// are fixed by moving them to Host. KeepQuery keeps the link's query string. Upload makes the bot
// post the linked video itself, with the fixed link as the fallback (spec section 8.8).
type EmbedFix struct {
	Site      string `json:"site"`
	Host      string `json:"host"`
	KeepQuery bool   `json:"keep_query"`
	Upload    bool   `json:"upload"`
}

// UnmarshalJSON reads a stored rule. A rule stored before upload existed gets the value its site
// has in the default rules (spec section 8.1): on for instagram.com, off for any other site.
func (f *EmbedFix) UnmarshalJSON(data []byte) error {
	type plain EmbedFix
	var raw struct {
		plain
		Upload *bool `json:"upload"` // shadows plain.Upload, so a missing key reads as nil
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*f = EmbedFix(raw.plain)
	if raw.Upload != nil {
		f.Upload = *raw.Upload
		return nil
	}
	f.Upload = false
	for _, r := range embed.DefaultRules() {
		if r.Site == f.Site {
			f.Upload = r.Upload
		}
	}
	return nil
}

// DefaultEmbedFixes returns the embed-fix rules a new server starts with.
func DefaultEmbedFixes() []EmbedFix {
	rules := embed.DefaultRules()
	out := make([]EmbedFix, len(rules))
	for i, r := range rules {
		out[i] = EmbedFix(r)
	}
	return out
}

// EmbedRules converts stored embed-fix rules to the embed package's.
func EmbedRules(fixes []EmbedFix) []embed.Rule {
	out := make([]embed.Rule, len(fixes))
	for i, f := range fixes {
		out[i] = embed.Rule(f)
	}
	return out
}

// ChannelMode says how Settings.Channels is applied.
type ChannelMode string

// Channel modes.
const (
	// ChannelsAll ignores the channel list: the bot acts everywhere.
	ChannelsAll ChannelMode = ""
	// ChannelsAllow makes the bot act only in the listed channels.
	ChannelsAllow ChannelMode = "allow"
	// ChannelsDeny makes the bot act everywhere except the listed channels.
	ChannelsDeny ChannelMode = "deny"
)

// Defaults for new servers.
const (
	DefaultBaseChance   = 20
	DefaultEscalation   = 15
	DefaultMaxChance    = 90
	DefaultBypassPrefix = ">>"
)

// Limits enforced by Validate, in characters (runes). They keep one server from
// storing unbounded data and keep replays under Discord's message length.
const (
	MaxWords        = 1000
	MaxWordLen      = 100
	MaxStyles       = 50
	MaxStyleLen     = 100
	MaxChannels     = 500
	MaxBypassPrefix = 10
)

// DefaultStyles returns the redaction styles a new server starts with.
func DefaultStyles() []string {
	return []string{
		"[REDACTED]",
		"[REDACTED BY CIA]",
		"[REDACTED BY FBI]",
		"[REDACTED BY NSA]",
		"[REDACTED BY MI6]",
		"[REDACTED BY KGB]",
		"[EXPUNGED]",
		"[CLASSIFIED]",
		"[DATA EXPUNGED]",
		"[MESSAGE SCRUBBED BY THE CCP]",
		"[BLOCKED BY CIA]",
		"[REMOVED FOR NATIONAL SECURITY]",
		"[THIS WORD DOES NOT EXIST]",
		"████████",
		"********",
	}
}

// Settings are one server's redaction settings, stored as JSON in guild_settings.
// Chances are whole percentages (0-100).
type Settings struct {
	RandomChance     int            `json:"random_chance"`
	RandomWordChance int            `json:"random_word_chance"`
	RandomMode       string         `json:"random_mode"`
	ChannelsCover    string         `json:"channels_cover"`
	TalliesEnabled   bool           `json:"tallies_enabled"`
	ReactionsEnabled bool           `json:"reactions_enabled"`
	Reactions        []ReactionRule `json:"reactions,omitempty"`
	Exclusions       []Exclusion    `json:"exclusions,omitempty"`

	// Enabled turns redaction on or off for the server.
	Enabled bool `json:"enabled"`
	// BaseChance is the chance the first trigger word in a message is redacted.
	BaseChance int `json:"base_chance"`
	// Escalation is added to the chance for each further trigger word in the
	// same message.
	Escalation int `json:"escalation"`
	// MaxChance caps the chance of any one word.
	MaxChance int `json:"max_chance"`
	// BypassPrefix: messages starting with it are never redacted. Empty turns
	// the bypass off.
	BypassPrefix string `json:"bypass_prefix"`
	// Words are the trigger words.
	Words []Word `json:"words"`
	// Styles are the replacement texts, one picked at random per redacted word.
	Styles []string `json:"styles"`
	// ChannelMode and Channels form the channel allow or deny list.
	ChannelMode ChannelMode    `json:"channel_mode,omitempty"`
	Channels    []snowflake.ID `json:"channels,omitempty"`
	// PausedUntil pauses redaction until that time; zero means not paused.
	// PausedForever pauses it until resumed.
	PausedUntil   time.Time `json:"paused_until,omitzero"`
	PausedForever bool      `json:"paused_forever,omitempty"`
	// EmbedsEnabled turns embed fixes on or off; off keeps the rules.
	EmbedsEnabled bool `json:"embeds_enabled"`
	// EmbedFixes are the embed-fix rules, in order. A server stored before they existed gets
	// the defaults (decodeSettings decodes over them).
	EmbedFixes []EmbedFix `json:"embed_fixes"`
	// EmbedsMode is how embed fixes go out: EmbedsReply or EmbedsReplace.
	EmbedsMode string `json:"embeds_mode"`
	// TrackingSticker is sent when a fixed link had tracking junk (spec section 8.6); zero turns
	// that off. TrackingStickerChance is in percent, TrackingStickerCooldown in seconds.
	TrackingSticker         snowflake.ID `json:"tracking_sticker,omitempty"`
	TrackingStickerChance   int          `json:"tracking_sticker_chance"`
	TrackingStickerCooldown int          `json:"tracking_sticker_cooldown"`

	// The spec's opt-in dossiers (enlist_settings.go), kept in every CIABOT_DOSSIERS mode.
	DossiersEnabled  bool               `json:"dossiers_enabled"`
	DossierInterests []string           `json:"dossier_interests,omitempty"`
	DossierExamples  []InterestExamples `json:"dossier_examples,omitempty"`
	DossierReactions []InterestReaction `json:"dossier_reactions,omitempty"`
	DossierChannels  []snowflake.ID     `json:"dossier_channels,omitempty"`
}

// Values of Settings.EmbedsMode.
const (
	// EmbedsReply replies with the fixed links (spec section 8.3).
	EmbedsReply = "reply"
	// EmbedsReplace replays the message with its links fixed (spec section 8.5).
	EmbedsReplace = "replace"
)

// DefaultSettings returns the settings of a server that hasn't changed anything.
// There are no default trigger words: mods add their own.
func DefaultSettings() Settings {
	return Settings{
		Enabled:          true,
		RandomChance:     50,
		RandomWordChance: 800,
		RandomMode:       "words",
		ChannelsCover:    "redaction",
		TalliesEnabled:   true,
		ReactionsEnabled: true,
		BaseChance:       DefaultBaseChance,
		Escalation:       DefaultEscalation,
		MaxChance:        DefaultMaxChance,
		BypassPrefix:     DefaultBypassPrefix,
		Words:            []Word{},
		Styles:           DefaultStyles(),
		// Embed fixes are independent of redaction and on by default.
		EmbedsEnabled: true,
		EmbedFixes:    DefaultEmbedFixes(),
		EmbedsMode:    EmbedsReplace,

		TrackingStickerChance: 100,
	}
}

// Paused reports whether redaction is paused at now.
func (s Settings) Paused(now time.Time) bool {
	return s.PausedForever || now.Before(s.PausedUntil)
}

// Validate reports every problem with s, joined.
func (s Settings) Validate() error {
	errs := append(s.validateMessageSettings(), s.validateDossierSettings()...)
	percent := func(name string, v int) {
		if v < 0 || v > 100 {
			errs = append(errs, fmt.Errorf("%s must be between 0 and 100, got %d", name, v))
		}
	}
	percent("base chance", s.BaseChance)
	percent("escalation", s.Escalation)
	percent("max chance", s.MaxChance)
	if s.MaxChance < s.BaseChance {
		errs = append(errs, fmt.Errorf("max chance (%d) is below base chance (%d)", s.MaxChance, s.BaseChance))
	}
	if strings.TrimSpace(s.BypassPrefix) != s.BypassPrefix {
		errs = append(errs, errors.New("bypass prefix can't start or end with spaces"))
	}
	if utf8.RuneCountInString(s.BypassPrefix) > MaxBypassPrefix {
		errs = append(errs, fmt.Errorf("bypass prefix is longer than %d characters", MaxBypassPrefix))
	}
	errs = append(errs, validateWords(s.Words, MaxWords)...)

	if len(s.Styles) == 0 {
		errs = append(errs, errors.New("at least one redaction style is needed"))
	}
	if len(s.Styles) > MaxStyles {
		errs = append(errs, fmt.Errorf("at most %d redaction styles, got %d", MaxStyles, len(s.Styles)))
	}
	seenStyles := make(map[string]bool, len(s.Styles))
	for _, st := range s.Styles {
		switch {
		case strings.TrimSpace(st) == "":
			errs = append(errs, errors.New("redaction style is empty"))
		case utf8.RuneCountInString(st) > MaxStyleLen:
			errs = append(errs, fmt.Errorf("redaction style %q is longer than %d characters", st, MaxStyleLen))
		case strings.Contains(st, "`"):
			// Styles are wrapped in backticks in the replay.
			errs = append(errs, fmt.Errorf("redaction style %q can't contain a backtick", st))
		case seenStyles[st]:
			errs = append(errs, fmt.Errorf("redaction style %q is listed twice", st))
		}
		seenStyles[st] = true
	}

	switch s.ChannelMode {
	case ChannelsAll, ChannelsAllow, ChannelsDeny:
	default:
		errs = append(errs, fmt.Errorf("unknown channel mode %q", s.ChannelMode))
	}
	if len(s.Channels) > MaxChannels {
		errs = append(errs, fmt.Errorf("at most %d channels, got %d", MaxChannels, len(s.Channels)))
	}
	seenCh := make(map[snowflake.ID]bool, len(s.Channels))
	for _, id := range s.Channels {
		if id == 0 {
			errs = append(errs, errors.New("channel ID is zero"))
		} else if seenCh[id] {
			errs = append(errs, fmt.Errorf("channel %s is listed twice", id))
		}
		seenCh[id] = true
	}
	errs = append(errs, embed.Problems(EmbedRules(s.EmbedFixes))...)
	if s.EmbedsMode != EmbedsReply && s.EmbedsMode != EmbedsReplace {
		errs = append(errs, errors.New("embeds_mode must be reply or replace"))
	}
	if s.TrackingStickerChance < 1 || s.TrackingStickerChance > 100 {
		errs = append(errs, fmt.Errorf("sticker chance must be between 1 and 100, got %d", s.TrackingStickerChance))
	}
	if maxSecs := int(MaxTallyCooldown.Seconds()); s.TrackingStickerCooldown < 0 || s.TrackingStickerCooldown > maxSecs {
		errs = append(errs, fmt.Errorf("sticker cooldown must be 0 to %d seconds", maxSecs))
	}
	return errors.Join(errs...)
}

// FoldWord is a word as it's compared with others: in lower case, as matching folds it (spec
// section 3.3).
func FoldWord(text string) string { return strings.ToLower(text) }

// validateWords checks a trigger or tally word list. Duplicates are compared
// case-insensitively, since matching is case-insensitive.
func validateWords(words []Word, max int) []error {
	var errs []error
	if len(words) > max {
		errs = append(errs, fmt.Errorf("at most %d words, got %d", max, len(words)))
	}
	seen := make(map[string]bool, len(words))
	for _, w := range words {
		key := FoldWord(w.Text)
		switch {
		case strings.TrimSpace(w.Text) == "":
			errs = append(errs, errors.New("word is empty"))
		case strings.TrimSpace(w.Text) != w.Text:
			errs = append(errs, fmt.Errorf("word %q can't start or end with spaces", w.Text))
		case utf8.RuneCountInString(w.Text) > MaxWordLen:
			errs = append(errs, fmt.Errorf("word %q is longer than %d characters", w.Text, MaxWordLen))
		case !w.Mode.Valid():
			errs = append(errs, fmt.Errorf("word %q has unknown match mode %q", w.Text, w.Mode))
		case seen[key]:
			errs = append(errs, fmt.Errorf("word %q is listed twice", w.Text))
		}
		seen[key] = true
	}
	return errs
}

// Settings returns the server's settings, or DefaultSettings if it has none
// stored. It doesn't write anything.
func (s *Store) Settings(ctx context.Context, guildID snowflake.ID) (Settings, error) {
	var raw string
	err := s.db.QueryRowContext(ctx, "SELECT settings FROM guild_settings WHERE guild_id = ?", int64(guildID)).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return DefaultSettings(), nil
	}
	if err != nil {
		return Settings{}, fmt.Errorf("load settings for guild %s: %w", guildID, err)
	}
	return decodeSettings(raw, guildID)
}

// decodeSettings unmarshals over the defaults, so fields added after a row was
// written start at their default value.
func decodeSettings(raw string, guildID snowflake.ID) (Settings, error) {
	st := DefaultSettings()
	// Stored Go settings from before random redaction preserve trigger-only behavior.
	// New servers save their explicit default through EnsureGuild.
	st.RandomChance = 0
	// Those from before embeds_mode keep getting replies (spec section 2.2).
	st.EmbedsMode = EmbedsReply
	if err := json.Unmarshal([]byte(raw), &st); err != nil {
		return Settings{}, fmt.Errorf("decode settings for guild %s: %w", guildID, err)
	}
	if st.Words == nil {
		st.Words = []Word{}
	}
	if st.EmbedFixes == nil {
		st.EmbedFixes = []EmbedFix{}
	}
	return st, nil
}

// UpdateSettings loads the server's settings (or the defaults), lets fn change
// them and saves the result, all in one transaction, so two concurrent edits
// can't overwrite each other. If fn returns an error nothing is saved and that
// error is returned. It returns the saved settings.
func (s *Store) UpdateSettings(ctx context.Context, guildID snowflake.ID, fn func(*Settings) error) (Settings, error) {
	defer s.changing(ctx)()
	var st, before Settings
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		var err error
		if st, err = loadSettings(ctx, tx, guildID); err != nil {
			return err
		}
		before = cloneSettings(st)
		if err := fn(&st); err != nil {
			return err
		}
		return saveSettings(ctx, tx, guildID, st, time.Now())
	})
	if err != nil {
		return Settings{}, err
	}
	s.notify(ctx, guildID, settingsChanges(before, st)...)
	return st, nil
}

// loadSettings returns the server's settings in tx, or the defaults if it has none stored.
func loadSettings(ctx context.Context, tx *sql.Tx, guildID snowflake.ID) (Settings, error) {
	var raw string
	err := tx.QueryRowContext(ctx, "SELECT settings FROM guild_settings WHERE guild_id = ?", int64(guildID)).Scan(&raw)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return DefaultSettings(), nil
	case err != nil:
		return Settings{}, fmt.Errorf("load settings for guild %s: %w", guildID, err)
	}
	return decodeSettings(raw, guildID)
}

// SaveSettings validates st and stores it as the server's settings.
func (s *Store) SaveSettings(ctx context.Context, guildID snowflake.ID, st Settings) error {
	defer s.changing(ctx)()
	var before Settings
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		var err error
		if before, err = loadSettings(ctx, tx, guildID); err != nil {
			return err
		}
		return saveSettings(ctx, tx, guildID, st, time.Now())
	})
	if err != nil {
		return err
	}
	s.notify(ctx, guildID, settingsChanges(before, st)...)
	return nil
}

// cloneSettings copies st deeply enough that changing the copy's lists leaves st alone.
func cloneSettings(st Settings) Settings {
	st.Words = slices.Clone(st.Words)
	st.Styles = slices.Clone(st.Styles)
	st.Channels = slices.Clone(st.Channels)
	st.EmbedFixes = slices.Clone(st.EmbedFixes)
	st.Reactions = slices.Clone(st.Reactions)
	st.Exclusions = slices.Clone(st.Exclusions)
	for i := range st.Exclusions {
		st.Exclusions[i].Features = slices.Clone(st.Exclusions[i].Features)
	}
	st.DossierInterests = slices.Clone(st.DossierInterests)
	st.DossierExamples = slices.Clone(st.DossierExamples)
	st.DossierReactions = slices.Clone(st.DossierReactions)
	st.DossierChannels = slices.Clone(st.DossierChannels)
	return st
}

// sameJSON reports whether a and b are stored the same.
func sameJSON(a, b Settings) bool {
	ra, errA := json.Marshal(a)
	rb, errB := json.Marshal(b)
	return errA == nil && errB == nil && string(ra) == string(rb)
}

// execer is satisfied by *sql.DB and *sql.Tx.
type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func saveSettings(ctx context.Context, db execer, guildID snowflake.ID, st Settings, now time.Time) error {
	if err := st.Validate(); err != nil {
		return fmt.Errorf("invalid settings: %w", err)
	}
	if st.Words == nil {
		st.Words = []Word{}
	}
	if st.EmbedFixes == nil {
		st.EmbedFixes = []EmbedFix{} // stored as [], so it never decodes back to the defaults
	}
	raw, err := json.Marshal(st)
	if err != nil {
		return fmt.Errorf("encode settings: %w", err)
	}
	_, err = db.ExecContext(ctx, `
		INSERT INTO guild_settings (guild_id, settings, updated_at) VALUES (?, ?, ?)
		ON CONFLICT (guild_id) DO UPDATE SET settings = excluded.settings, updated_at = excluded.updated_at`,
		int64(guildID), string(raw), now.Unix())
	if err != nil {
		return fmt.Errorf("save settings for guild %s: %w", guildID, err)
	}
	return nil
}

// EnsureGuild sets a server up the first time the bot sees it: it stores the
// default settings and the default tallies (DefaultTallies). It does nothing if
// the server already has settings, so a deleted default tally stays deleted.
// It reports whether it created anything.
func (s *Store) EnsureGuild(ctx context.Context, guildID snowflake.ID) (bool, error) {
	created := false
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		var one int
		err := tx.QueryRowContext(ctx, "SELECT 1 FROM guild_settings WHERE guild_id = ?", int64(guildID)).Scan(&one)
		if err == nil {
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err := saveSettings(ctx, tx, guildID, DefaultSettings(), time.Now()); err != nil {
			return err
		}
		for _, t := range DefaultTallies() {
			if err := insertTally(ctx, tx, guildID, t); err != nil && !errors.Is(err, ErrExists) {
				return err
			}
		}
		created = true
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("set up guild %s: %w", guildID, err)
	}
	return created, nil
}
