package bot

import (
	"bytes"
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/BurntSushi/toml"
	"github.com/disgoorg/snowflake/v2"

	"github.com/nullposters/ciabot/impl/go/internal/embed"
	"github.com/nullposters/ciabot/impl/go/internal/store"
)

// Settings files (spec section 2.3): a server's settings and tallies as TOML, for /cia-admin
// export and import. Loading is lenient about what's left out and strict about what's there:
//
//   - A key left out keeps the server's value. A key that's there replaces that setting whole:
//     [words] replaces every trigger word, tallies every tally.
//   - A tally or embed fix in the file is complete: its left-out keys get their defaults.
//   - Keys this bot doesn't know are ignored and listed, so a file from another implementation,
//     or with settings this one hasn't built yet, still loads.
//   - Every problem is collected and listed at once; a file with any problem changes nothing.
//
// Tally counts and the pause are never in it: data files (datafile.go) move those.

const (
	settingsFormat = 1
	// maxSettingsFile is the largest settings file an import reads.
	maxSettingsFile = 256 * 1024
	// maxSettingsDepth and maxSettingsPath limit nesting: how many tables and lists deep a value is,
	// and the characters in the names on the way to it. A valid file needs about 4 and 30.
	maxSettingsDepth = 50
	maxSettingsPath  = 1000
)

// fileWords is a words table: the words in each match mode.
type fileWords struct {
	Word      []string `toml:"word"`
	Substring []string `toml:"substring"`
}

type fileEmbedFix struct {
	Site      string `toml:"site"`
	Host      string `toml:"host"`
	KeepQuery bool   `toml:"keep_query"`
	Upload    bool   `toml:"upload"`
}

type fileTally struct {
	Name     string `toml:"name"`
	Reaction string `toml:"reaction"`
	Header   string `toml:"header"`
	Cooldown int64  `toml:"cooldown"`
	SkipURLs bool   `toml:"skip_urls"`
	// Topic and TopicThreshold (spec section 5.1) are left out for a tally without a topic and with
	// the default threshold.
	Topic          []string  `toml:"topic,omitempty"`
	TopicThreshold int       `toml:"topic_threshold,omitzero"`
	Words          fileWords `toml:"words"`
}

// settingsData is what a settings file holds, in the order it's written. Slices are never nil,
// so an empty list is written as [] and replaces the server's on import.
type settingsData struct {
	RandomChance     int             `toml:"random_chance"`
	RandomWordChance int             `toml:"random_word_chance"`
	RandomMode       string          `toml:"random_mode"`
	ChannelsCover    string          `toml:"channels_cover"`
	TalliesEnabled   bool            `toml:"tallies_enabled"`
	ReactionsEnabled bool            `toml:"reactions_enabled"`
	Reactions        []fileReaction  `toml:"reactions"`
	Exclusions       []fileExclusion `toml:"exclusions"`

	EmbedsMode string `toml:"embeds_mode"`
	// The tracking sticker's ID, 0 for none, its percent and its seconds.
	TrackingSticker         int64 `toml:"tracking_sticker"`
	TrackingStickerChance   int   `toml:"tracking_sticker_chance"`
	TrackingStickerCooldown int   `toml:"tracking_sticker_cooldown"`

	DossiersEnabled  bool                   `toml:"dossiers_enabled"`
	DossierInterests []string               `toml:"dossier_interests"`
	DossierExamples  []fileInterestExamples `toml:"dossier_examples"`
	DossierReactions []fileInterestReaction `toml:"dossier_reactions"`
	DossierChannels  []int64                `toml:"dossier_channels"`

	Format        int            `toml:"format"`
	Enabled       bool           `toml:"enabled"`
	BaseChance    int            `toml:"base_chance"`
	Escalation    int            `toml:"escalation"`
	MaxChance     int            `toml:"max_chance"`
	BypassPrefix  string         `toml:"bypass_prefix"`
	Styles        []string       `toml:"styles"`
	ChannelMode   string         `toml:"channel_mode"`
	Channels      []int64        `toml:"channels"`
	EmbedsEnabled bool           `toml:"embeds_enabled"`
	EmbedFixes    []fileEmbedFix `toml:"embed_fixes"`
	Words         fileWords      `toml:"words"`
	Tallies       []fileTally    `toml:"tallies"`
}

// Channel modes as the file spells them.
var fileChannelModes = map[string]store.ChannelMode{
	"all":   store.ChannelsAll,
	"allow": store.ChannelsAllow,
	"deny":  store.ChannelsDeny,
}

func channelModeName(m store.ChannelMode) string {
	if m == store.ChannelsAll {
		return "all"
	}
	return string(m)
}

func asFileWords(words []store.Word) fileWords {
	out := fileWords{Word: []string{}, Substring: []string{}}
	for _, w := range words {
		if w.Mode == store.MatchSubstring {
			out.Substring = append(out.Substring, w.Text)
		} else {
			out.Word = append(out.Word, w.Text)
		}
	}
	return out
}

// asSettingsData is a server's settings and tallies as a settings file's keys.
func asSettingsData(s store.Settings, tallies []store.Tally) settingsData {
	d := settingsData{
		Format:       settingsFormat,
		RandomChance: s.RandomChance, RandomWordChance: s.RandomWordChance,
		RandomMode:     cmp.Or(s.RandomMode, "words"),
		ChannelsCover:  cmp.Or(s.ChannelsCover, "redaction"),
		TalliesEnabled: s.TalliesEnabled, ReactionsEnabled: s.ReactionsEnabled,
		Reactions: []fileReaction{}, Exclusions: []fileExclusion{},
		EmbedsMode: s.EmbedsMode, TrackingSticker: int64(s.TrackingSticker),
		TrackingStickerChance: s.TrackingStickerChance, TrackingStickerCooldown: s.TrackingStickerCooldown,
		Enabled:       s.Enabled,
		BaseChance:    s.BaseChance,
		Escalation:    s.Escalation,
		MaxChance:     s.MaxChance,
		BypassPrefix:  s.BypassPrefix,
		Styles:        append([]string{}, s.Styles...),
		ChannelMode:   channelModeName(s.ChannelMode),
		Channels:      []int64{},
		EmbedsEnabled: s.EmbedsEnabled,
		EmbedFixes:    []fileEmbedFix{},
		Words:         asFileWords(s.Words),
		Tallies:       []fileTally{},
	}
	for _, r := range s.Reactions {
		d.Reactions = append(d.Reactions, fileReaction{User: int64(r.User), Reaction: r.Reaction, Chance: r.Chance})
	}
	for _, e := range s.Exclusions {
		entry := fileExclusion{Features: sortedFeatures(e.Features)}
		if e.User != 0 {
			entry.User = ptr(int64(e.User))
		}
		if e.Role != 0 {
			entry.Role = ptr(int64(e.Role))
		}
		d.Exclusions = append(d.Exclusions, entry)
	}
	if s.ChannelMode != store.ChannelsAll { // which ignores the list, and an import refuses the two together
		for _, id := range s.Channels {
			d.Channels = append(d.Channels, int64(id))
		}
		slices.Sort(d.Channels)
	}
	for _, f := range s.EmbedFixes {
		d.EmbedFixes = append(d.EmbedFixes, fileEmbedFix(f))
	}
	for _, t := range tallies {
		ft := fileTally{
			Name:     t.Name,
			Reaction: t.Reaction,
			Header:   t.Header,
			Cooldown: int64(t.Cooldown.Seconds()),
			SkipURLs: t.SkipURLs,
			Words:    asFileWords(t.Words),
		}
		// A tally that lost its topic keeps its threshold, so it's written unless it's the default.
		if threshold := topicThreshold(t); len(t.Topic) > 0 || threshold != store.DefaultTopicThreshold {
			ft.Topic, ft.TopicThreshold = t.Topic, threshold
		}
		d.Tallies = append(d.Tallies, ft)
	}
	d.addDossierSettings(s)
	return d
}

// dumpSettings writes a server's settings and tallies as a settings file. Each line of header
// becomes a comment line on top.
func dumpSettings(s store.Settings, tallies []store.Tally, header string) ([]byte, error) {
	var b bytes.Buffer
	if header != "" {
		for line := range strings.SplitSeq(header, "\n") {
			b.WriteString(strings.TrimRight("# "+line, " ") + "\n")
		}
		b.WriteString("\n")
	}
	enc := toml.NewEncoder(&b)
	enc.Indent = ""
	if err := enc.Encode(asSettingsData(s, tallies)); err != nil {
		return nil, fmt.Errorf("encode settings file: %w", err)
	}
	return b.Bytes(), nil
}

// fileProblems is a file that can't be imported: every problem with it, for the mod.
type fileProblems []string

func (p fileProblems) Error() string { return strings.Join(p, "; ") }

// readSettingsFile parses a settings file and checks its format.
func readSettingsFile(data []byte) (map[string]any, error) {
	if len(data) > maxSettingsFile {
		return nil, fileProblems{fmt.Sprintf("the file is over %d KB", maxSettingsFile/1024)}
	}
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	if !utf8.Valid(data) {
		return nil, fileProblems{"the file isn't UTF-8 text"}
	}
	if nestedTooDeep(string(data)) {
		return nil, fileProblems{fmt.Sprintf("its tables and lists are nested more than %d deep, or have names over %d characters long",
			maxSettingsDepth, maxSettingsPath)}
	}
	var raw map[string]any
	if _, err := toml.Decode(string(data), &raw); err != nil {
		return nil, fileProblems{fmt.Sprintf("it isn't valid TOML: %v", err)}
	}
	format, ok := raw["format"].(int64)
	if !ok {
		return nil, fileProblems{fmt.Sprintf("it isn't a settings file: it needs `format = %d` at the top", settingsFormat)}
	}
	if format > settingsFormat {
		return nil, fileProblems{fmt.Sprintf("it's format %d, from a newer version of the bot; this one reads format %d", format, settingsFormat)}
	}
	return raw, nil
}

// nestedTooDeep reports whether a TOML file is over maxSettingsDepth or maxSettingsPath. It reads the
// file once, before the parser, whose work grows with both. It needn't find other mistakes: up to the
// first one it reads the file as the parser does, and the parser stops there.
func nestedTooDeep(s string) bool {
	// place is how deep something is, and the length of the names on the way there.
	type place struct{ depth, path int }
	var (
		table place   // the last [table] header
		open  []place // the lists and inline tables around here
		at    place   // the value here
		key   place   // the name here, so far: its dots and its length
		value bool    // after a top-level key's =
	)
	around := func() place {
		if len(open) > 0 {
			return open[len(open)-1]
		}
		return table
	}
	for i := 0; i < len(s); i++ {
		switch c := s[i]; c {
		case ' ', '\t', '\r':
		case '#':
			if end := strings.IndexByte(s[i:], '\n'); end >= 0 {
				i += end - 1
			} else {
				i = len(s)
			}
		case '"', '\'':
			n := tomlStringLen(s[i:])
			key.path += n
			i += n - 1
		case '\n':
			if len(open) == 0 {
				at, value = table, false
			}
			key = place{}
		case '=':
			at = place{around().depth + key.depth + 1, around().path + key.path}
			key = place{}
			value = value || len(open) == 0
		case ',':
			at, key = around(), place{}
		case '[', '{':
			if len(open) == 0 && !value {
				continue // a header starts
			}
			if c == '[' {
				at.depth++
			}
			open, key = append(open, at), place{}
		case ']', '}':
			switch {
			case len(open) > 0:
				open = open[:len(open)-1]
				at = around()
			case key.path > 0: // a header ends
				table = place{key.depth + 1, key.path}
				at = table
			}
			key = place{}
		default:
			key.path++
			if c == '.' {
				key.depth++
			}
		}
		if at.depth > maxSettingsDepth || at.path > maxSettingsPath {
			return true
		}
	}
	return false
}

// tomlStringLen is the length of the TOML string s starts with, quotes included.
func tomlStringLen(s string) int {
	quote := s[:1]
	if long := strings.Repeat(quote, 3); strings.HasPrefix(s, long) {
		quote = long
	}
	for i := len(quote); i < len(s); i++ {
		switch {
		case s[i] == '\\' && s[0] == '"':
			i++
		case strings.HasPrefix(s[i:], quote):
			i += len(quote)
			// A long string can end with quotes of its own.
			for len(quote) == 3 && i < len(s) && s[i] == s[0] {
				i++
			}
			return i
		case s[i] == '\n' && len(quote) == 1:
			return i
		}
	}
	return len(s)
}

// loadedSettings is a settings file applied over a server's settings.
type loadedSettings struct {
	settings store.Settings
	// tallies is what the server's tallies become, when hasTallies; otherwise they stay.
	tallies    []store.Tally
	hasTallies bool
	// ignored are the keys this bot doesn't know, like "tallies[2].colour".
	ignored []string
	// leftOut are the dossier keys with entries for interests the server won't have.
	leftOut []string
}

// loadSettingsFile applies a parsed settings file over a copy of the server's settings. It
// returns fileProblems listing every problem: types and values the file gets wrong, then the
// rules of spec sections 2.2 and 5.1, checked on what could be read.
func loadSettingsFile(raw map[string]any, cur store.Settings, tallies []store.Tally) (loadedSettings, error) {
	return loadServerSettingsFile(raw, cur, tallies, 0)
}

// loadServerSettingsFile is loadSettingsFile for a file whose exclusions can't name the @everyone
// role of guild, which is the server's own ID.
func loadServerSettingsFile(raw map[string]any, cur store.Settings, tallies []store.Tally, guild snowflake.ID) (loadedSettings, error) {
	r := &fileReader{guild: guild}
	failed := map[string]bool{} // the keys with a problem of their own
	s := cur
	s.Words = slices.Clone(cur.Words)
	s.Styles = slices.Clone(cur.Styles)
	s.Channels = slices.Clone(cur.Channels)
	s.EmbedFixes = slices.Clone(cur.EmbedFixes)
	out := loadedSettings{tallies: tallies}

	for _, key := range sortedKeys(raw) {
		v, before := raw[key], len(r.problems)
		switch key {
		case "format", "tallies":
		case "enabled":
			r.boolean(key, v, &s.Enabled)
		case "random_chance":
			r.integer(key, v, &s.RandomChance, "an integer in hundredths of a percent")
		case "random_word_chance":
			r.integer(key, v, &s.RandomWordChance, "an integer in hundredths of a percent")
		case "random_mode":
			if value, ok := r.text(key, v); ok && r.want(key, value == "words" || value == "keywords", "words or keywords") {
				s.RandomMode = value
			}
		case "channels_cover":
			if value, ok := r.text(key, v); ok && r.want(key, value == "redaction" || value == "everything", "redaction or everything") {
				s.ChannelsCover = value
			}
		case "tallies_enabled":
			r.boolean(key, v, &s.TalliesEnabled)
		case "reactions_enabled":
			r.boolean(key, v, &s.ReactionsEnabled)
		case "reactions":
			s.Reactions = r.reactions(v)
		case "exclusions":
			s.Exclusions = r.exclusions(v)
		case "dossiers_enabled", "dossier_interests", "dossier_examples", "dossier_reactions", "dossier_channels":
			r.dossierSetting(key, v, &s)
		case "embeds_enabled":
			r.boolean(key, v, &s.EmbedsEnabled)
		case "embeds_mode":
			if value, ok := r.text(key, v); ok && r.want(key, value == store.EmbedsReply || value == store.EmbedsReplace, "reply or replace") {
				s.EmbedsMode = value
			}
		case "tracking_sticker":
			id, ok := v.(int64)
			if r.want(key, ok && id >= 0, "a sticker ID, or 0 for none") {
				s.TrackingSticker = snowflake.ID(id)
			}
		case "tracking_sticker_chance":
			r.integer(key, v, &s.TrackingStickerChance, "a whole percent")
		case "tracking_sticker_cooldown":
			r.integer(key, v, &s.TrackingStickerCooldown, "whole seconds")
		case "base_chance":
			r.integer(key, v, &s.BaseChance, "a whole percent")
		case "escalation":
			r.integer(key, v, &s.Escalation, "a whole percent")
		case "max_chance":
			r.integer(key, v, &s.MaxChance, "a whole percent")
		case "bypass_prefix":
			if p, ok := r.text(key, v); ok {
				s.BypassPrefix = p
			}
		case "styles":
			if styles, ok := r.textList(key, v); ok || len(styles) > 0 {
				s.Styles = make([]string, len(styles))
				for i, st := range styles {
					s.Styles[i] = strings.TrimSpace(st)
				}
			}
		case "channel_mode":
			name, ok := r.text(key, v)
			mode, known := fileChannelModes[name]
			if ok && r.want(key, known, "one of all, allow, deny") {
				s.ChannelMode = mode
			}
		case "channels":
			s.Channels = r.ids(key, v, "a list of channel IDs")
			slices.Sort(s.Channels)
		case "embed_fixes":
			s.EmbedFixes = r.embedFixes(key, v)
		case "words":
			s.Words = r.words(key, v, store.MaxWords)
		default:
			r.ignored = append(r.ignored, key)
		}
		failed[key] = len(r.problems) > before
	}
	_, hasChannels := raw["channels"]
	_, hasMode := raw["channel_mode"]
	if (hasChannels || hasMode) && !failed["channel_mode"] {
		if s.ChannelMode == store.ChannelsAll && len(s.Channels) > 0 {
			r.problem("`channels` must be empty when `channel_mode` is all")
		} else if len(s.Channels) == 0 {
			// As with /cia-admin channels clear: an empty list means everywhere.
			s.ChannelMode, s.Channels = store.ChannelsAll, nil
		}
	}
	if v, ok := raw["tallies"]; ok {
		out.tallies, out.hasTallies = r.tallies(v), true
	}
	out.leftOut = r.matchInterests(&s)
	// The two chances are checked against each other: one that couldn't be read mustn't make the
	// other look wrong.
	if failed["base_chance"] {
		s.BaseChance = 0
	}
	if failed["max_chance"] {
		s.MaxChance = 100
	}
	r.validation("", s.Validate())
	if len(r.problems) > 0 {
		return loadedSettings{}, fileProblems(withoutRepeats(r.problems))
	}
	out.settings, out.ignored = s, r.ignored
	return out, nil
}

// fileReader collects the problems and ignored keys of a file as it reads it. A value with a problem
// refuses the file, so what's read next to it only serves to find the other problems.
type fileReader struct {
	problems []string
	ignored  []string
	// guild is the server the file is for, or 0 when that doesn't matter.
	guild snowflake.ID
	// lateTimes is for sync events, see savedTime.
	lateTimes bool
}

func (r *fileReader) problem(format string, args ...any) {
	r.problems = append(r.problems, fmt.Sprintf(format, args...))
}

// want records a problem unless ok, and returns ok.
func (r *fileReader) want(where string, ok bool, what string) bool {
	if !ok {
		r.problem("`%s` must be %s", where, what)
	}
	return ok
}

// atMost records a problem when a list has more entries than max, but the ones that could be read
// don't: validation only sees those.
func (r *fileReader) atMost(what string, listed, read, max int) {
	if listed > max && read <= max {
		r.problem("at most %d %s, got %d", max, what, listed)
	}
}

// validation adds each problem of a store validation error, after prefix.
func (r *fileReader) validation(prefix string, err error) {
	if err == nil {
		return
	}
	for p := range strings.SplitSeq(err.Error(), "\n") {
		r.problem("%s%s", prefix, p)
	}
}

func (r *fileReader) boolean(where string, v any, dst *bool) {
	b, ok := v.(bool)
	if r.want(where, ok, "true or false") {
		*dst = b
	}
}

func (r *fileReader) integer(where string, v any, dst *int, what string) {
	n, ok := v.(int64)
	if r.want(where, ok, what) {
		*dst = int(n)
	}
}

func (r *fileReader) text(where string, v any) (string, bool) {
	s, ok := v.(string)
	return s, r.want(where, ok, "text")
}

// list reads a TOML array: inline arrays decode to []any, arrays of tables to []map[string]any.
func list(v any) ([]any, bool) {
	switch l := v.(type) {
	case []any:
		return l, true
	case []map[string]any:
		out := make([]any, len(l))
		for i, t := range l {
			out[i] = t
		}
		return out, true
	}
	return nil, false
}

// textList reads a list of text. When something else is in it, that's a problem, and the texts are
// returned without it.
func (r *fileReader) textList(where string, v any) ([]string, bool) {
	items, ok := list(v)
	out := make([]string, 0, len(items))
	for _, item := range items {
		if s, isText := item.(string); isText {
			out = append(out, s)
		} else {
			ok = false
		}
	}
	return out, r.want(where, ok, "a list of text")
}

func (r *fileReader) ids(where string, v any, what string) []snowflake.ID {
	items, ok := list(v)
	out := make([]snowflake.ID, 0, len(items))
	for _, item := range items {
		if n, isInt := item.(int64); isInt && n >= 0 {
			out = append(out, snowflake.ID(n))
		} else {
			ok = false
		}
	}
	r.want(where, ok, what)
	return out
}

// words reads a words table of at most max words. A mode left out has no words.
func (r *fileReader) words(where string, v any, max int) []store.Word {
	table, ok := v.(map[string]any)
	r.want(where, ok, "a table with `word` and `substring` lists")
	words := []store.Word{}
	listed := 0
	for _, mode := range sortedKeys(table) {
		if mode != string(store.MatchWord) && mode != string(store.MatchSubstring) {
			r.ignored = append(r.ignored, where+"."+mode)
			continue
		}
		texts, _ := r.textList(where+"."+mode, table[mode])
		listed += len(texts)
		for _, text := range texts {
			text = normalizeWord(text)
			if text == "" {
				r.problem("`%s.%s` has a blank word", where, mode)
				continue
			}
			w := store.Word{Text: text}
			if mode == string(store.MatchSubstring) {
				w.Mode = store.MatchSubstring
			}
			words = append(words, w)
		}
	}
	r.atMost("words", listed, len(words), max)
	return byMode(words)
}

// byMode is a copy of words with word mode first, then substring, each in its own order: as a
// file lists them, and with one way to write word mode.
func byMode(words []store.Word) []store.Word {
	words = slices.Clone(words)
	for i := range words {
		if words[i].Mode == store.MatchWord {
			words[i].Mode = ""
		}
	}
	slices.SortStableFunc(words, func(a, b store.Word) int { return cmp.Compare(a.Mode, b.Mode) })
	return words
}

// sameWords says whether two word lists are the same once grouped by mode, as a file keeps them:
// words added as nuke, js (substring), bomb export as the same file as nuke, bomb, js.
func sameWords(a, b []store.Word) bool {
	return slices.Equal(byMode(a), byMode(b))
}

// tableField is a key a table may have: the TOML type it must be, as a check, and what to call
// that type in a problem.
type tableField struct {
	check func(any) bool
	what  string
}

func isText(v any) bool  { _, ok := v.(string); return ok }
func isBool(v any) bool  { _, ok := v.(bool); return ok }
func isInt(v any) bool   { _, ok := v.(int64); return ok }
func isTable(v any) bool { _, ok := v.(map[string]any); return ok }
func isList(v any) bool  { _, ok := list(v); return ok }

// tables reads an array of tables, checking the type of each known key and that the required
// ones are there, and listing unknown keys as ignored. Tables are numbered from 1. An entry that
// isn't a table is nil; a key in the others can still be missing or of the wrong type, and the
// problem is already recorded then.
func (r *fileReader) tables(where string, v any, fields map[string]tableField, required ...string) []map[string]any {
	items, ok := list(v)
	out := make([]map[string]any, len(items))
	for i, item := range items {
		t, isT := item.(map[string]any)
		ok = ok && isT
		out[i] = t
	}
	r.want(where, ok, "a list of tables")
	for i, t := range out {
		if t == nil {
			continue
		}
		here := fmt.Sprintf("%s[%d]", where, i+1)
		for _, key := range sortedKeys(t) {
			f, known := fields[key]
			if !known {
				r.ignored = append(r.ignored, here+"."+key)
			} else if !f.check(t[key]) {
				r.problem("`%s.%s` must be %s", here, key, f.what)
			}
		}
		for _, key := range required {
			if _, has := t[key]; !has {
				r.problem("`%s` needs `%s`", here, key)
			}
		}
	}
	return out
}

func (r *fileReader) embedFixes(where string, v any) []store.EmbedFix {
	tables := r.tables(where, v, map[string]tableField{
		"site":       {isText, "a domain"},
		"host":       {isText, "a domain"},
		"keep_query": {isBool, "true or false"},
		"upload":     {isBool, "true or false"},
	}, "site", "host")
	fixes := []store.EmbedFix{}
	for i, t := range tables {
		site, valid := t["site"].(string)
		host, hasHost := t["host"].(string)
		var err error
		if valid {
			if site, err = embed.ParseSite(site); err != nil {
				r.problem("`%s[%d]`: %v", where, i+1, err)
				valid = false
			}
		}
		if !valid {
			site = ""
		}
		if hasHost {
			if host, err = embed.ParseHost(host, site); err != nil {
				r.problem("`%s[%d]`: %v", where, i+1, err)
				hasHost = false
			}
		}
		if !hasHost {
			host = "x.example" // for the checks of the whole list: the problem is recorded
		}
		if valid {
			keep, _ := t["keep_query"].(bool)
			upload, _ := t["upload"].(bool)
			fixes = append(fixes, store.EmbedFix{Site: site, Host: host, KeepQuery: keep, Upload: upload})
		}
	}
	r.atMost("embed-fix sites", len(tables), len(fixes), embed.MaxRules)
	return fixes
}

func (r *fileReader) tallies(v any) []store.Tally {
	tables := r.tables("tallies", v, map[string]tableField{
		"name":      {isText, "text"},
		"reaction":  {isText, "text"},
		"header":    {isText, "text"},
		"cooldown":  {isInt, "whole seconds"},
		"skip_urls": {isBool, "true or false"},
		"words":     {isTable, "a table with `word` and `substring` lists"},
		// Spec section 11.
		"topic":           {isList, "a list of texts"},
		"topic_threshold": {isInt, "a whole percent"},
	}, "name", "reaction")
	tallies := []store.Tally{}
	seen := map[string]bool{}
	for i, t := range tables {
		if t == nil {
			continue
		}
		here := fmt.Sprintf("tallies[%d]", i+1)
		header, _ := t["header"].(string)
		cooldown, _ := t["cooldown"].(int64)
		skip, _ := t["skip_urls"].(bool)
		tally := store.Tally{Words: []store.Word{}, Header: strings.TrimSpace(header), SkipURLs: skip}
		who := "`" + here + "`"
		if name, ok := t["name"].(string); ok {
			tally.Name = tallyName(name)
			who = "tally " + tally.Name
			if seen[tally.Name] {
				r.problem("two tallies are called %q", tally.Name)
			}
			seen[tally.Name] = true
		} else {
			tally.Name = "x" // for the checks below: the problem is recorded
		}
		if reaction, ok := t["reaction"].(string); ok {
			tally.Reaction = strings.TrimSpace(reaction)
			if _, err := parseReaction(tally.Reaction); err != nil {
				r.problem("`%s.reaction`: %v", here, err)
				ok = false
			}
			if !ok {
				tally.Reaction = "x"
			}
		} else {
			tally.Reaction = "x"
		}
		before := len(r.problems)
		if w, has := t["words"]; has && isTable(w) {
			tally.Words = r.words(here+".words", w, store.MaxTallyWords)
		}
		if raw, has := t["topic"]; has && isList(raw) {
			topic, _ := r.textList(here+".topic", raw)
			// Read like typed examples (spec section 6.2), but a blank one stays and refuses the file.
			for _, example := range topic {
				if example = normalizeWord(example); !slices.Contains(tally.Topic, example) {
					tally.Topic = append(tally.Topic, example)
				}
			}
		}
		unread := len(r.problems) > before || t["words"] != nil && !isTable(t["words"]) || t["topic"] != nil && !isList(t["topic"])
		if unread && len(tally.Words) == 0 && len(tally.Topic) == 0 {
			tally.Words = []store.Word{{Text: "x"}} // it has some, only not readable ones
		}
		if threshold, has := t["topic_threshold"].(int64); has {
			if threshold < 1 || threshold > 100 {
				r.problem("%s: topic threshold must be 1 to 100", who)
			} else if threshold != store.DefaultTopicThreshold {
				tally.TopicThreshold = int(threshold)
			}
		}
		if cooldown > int64(store.MaxTallyCooldown.Seconds()) || cooldown < 0 {
			r.problem("%s: cooldown must be 0 to %d seconds", who, int64(store.MaxTallyCooldown.Seconds()))
		} else {
			tally.Cooldown = time.Duration(cooldown) * time.Second
		}
		r.validation(who+": ", tally.Validate())
		tallies = append(tallies, tally)
	}
	if len(tables) > store.MaxTallies {
		r.problem("a server can have at most %d tallies", store.MaxTallies)
	}
	return tallies
}

func topicThreshold(t store.Tally) int { return cmp.Or(t.TopicThreshold, store.DefaultTopicThreshold) }

// withoutRepeats is lines with only the first of each that are the same.
func withoutRepeats(lines []string) []string {
	seen := make(map[string]bool, len(lines))
	var out []string
	for _, line := range lines {
		if !seen[line] {
			out = append(out, line)
		}
		seen[line] = true
	}
	return out
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// dropMissingChannels leaves channels the server doesn't have out of an imported channel list
// (spec section 2.3, step 6), and returns a note saying so, or "".
func dropMissingChannels(s *store.Settings, has func(snowflake.ID) bool) string {
	var kept []snowflake.ID
	missing := 0
	for _, id := range s.Channels {
		if has(id) {
			kept = append(kept, id)
		} else {
			missing++
		}
	}
	if missing == 0 {
		return ""
	}
	s.Channels = kept
	note := fmt.Sprintf("Left out %s this server doesn't have", pluralCount(missing, "channel"))
	if len(kept) == 0 {
		s.ChannelMode, s.Channels = store.ChannelsAll, nil
		note += ", which empties the channel list: the agency works everywhere"
	}
	return note + "."
}

// dropMissingSticker clears an imported tracking sticker the server doesn't have (spec section 2.3,
// step 6), and returns a note saying so, or "".
func dropMissingSticker(s *store.Settings, has func(snowflake.ID) bool) string {
	if s.TrackingSticker == 0 || has(s.TrackingSticker) {
		return ""
	}
	s.TrackingSticker = 0
	return "Left out the tracking sticker: it isn't one of this server's stickers."
}

// describeSettingsImport lists each change an import makes, in plain words. What it deletes comes
// first, tallies before the rest as their counts go too.
func describeSettingsImport(old store.Settings, oldTallies []store.Tally, l loadedSettings) []string {
	newTallies := oldTallies
	if l.hasTallies {
		newTallies = l.tallies
	}
	a, b := asSettingsData(old, oldTallies), asSettingsData(l.settings, newTallies)
	var deleted, lines []string
	entries := func(gone, changed []string) {
		deleted, lines = append(deleted, gone...), append(lines, changed...)
	}
	if l.hasTallies {
		for _, t := range oldTallies {
			if !slices.ContainsFunc(l.tallies, func(n store.Tally) bool { return n.Name == t.Name }) {
				deleted = append(deleted, fmt.Sprintf("Deleted tally **%s**, with its counts", escapeMarkdown(t.Name)))
			}
		}
	}
	scalar := func(key string, was, now any) {
		if was != now {
			lines = append(lines, fmt.Sprintf("`%s`: %s → %s", key, showValue(was), showValue(now)))
		}
	}
	scalar("enabled", a.Enabled, b.Enabled)
	scalar("base_chance", a.BaseChance, b.BaseChance)
	scalar("escalation", a.Escalation, b.Escalation)
	scalar("max_chance", a.MaxChance, b.MaxChance)
	scalar("random_chance", a.RandomChance, b.RandomChance)
	scalar("random_word_chance", a.RandomWordChance, b.RandomWordChance)
	scalar("random_mode", a.RandomMode, b.RandomMode)
	scalar("channels_cover", a.ChannelsCover, b.ChannelsCover)
	scalar("tallies_enabled", a.TalliesEnabled, b.TalliesEnabled)
	scalar("reactions_enabled", a.ReactionsEnabled, b.ReactionsEnabled)
	entries(reactionChanges(old.Reactions, l.settings.Reactions))
	entries(exclusionChanges(old.Exclusions, l.settings.Exclusions))
	scalar("bypass_prefix", a.BypassPrefix, b.BypassPrefix)
	if !slices.Equal(a.Styles, b.Styles) {
		entries(splitListChange("Styles", a.Styles, b.Styles))
	}
	if a.ChannelMode != b.ChannelMode || !slices.Equal(a.Channels, b.Channels) {
		line := []string{fmt.Sprintf("Channel list: %s → %s", channelSummary(old), channelSummary(l.settings))}
		if losesAny(a.Channels, b.Channels) {
			entries(line, nil)
		} else {
			entries(nil, line)
		}
	}
	scalar("dossiers_enabled", a.DossiersEnabled, b.DossiersEnabled)
	entries(dossierSettingChanges(a, b))
	scalar("embeds_enabled", a.EmbedsEnabled, b.EmbedsEnabled)
	scalar("embeds_mode", a.EmbedsMode, b.EmbedsMode)
	scalar("tracking_sticker", a.TrackingSticker, b.TrackingSticker)
	scalar("tracking_sticker_chance", a.TrackingStickerChance, b.TrackingStickerChance)
	scalar("tracking_sticker_cooldown", a.TrackingStickerCooldown, b.TrackingStickerCooldown)
	entries(embedFixChanges(old.EmbedFixes, l.settings.EmbedFixes))
	if !sameWords(old.Words, l.settings.Words) {
		key := func(words []store.Word) []string {
			words = byMode(words)
			out := make([]string, len(words))
			for i, w := range words {
				out[i] = string(w.Mode) + ":" + store.FoldWord(w.Text)
			}
			return out
		}
		entries(splitListChange("Trigger words", key(old.Words), key(l.settings.Words)))
	}
	if l.hasTallies {
		was := map[string]store.Tally{}
		for _, t := range oldTallies {
			was[t.Name] = t
		}
		for _, t := range l.tallies {
			if old, ok := was[t.Name]; !ok {
				lines = append(lines, fmt.Sprintf("New tally **%s**", escapeMarkdown(t.Name)))
			} else if !sameTally(old, t) {
				lines = append(lines, fmt.Sprintf("Changed tally **%s** (its counts stay)", escapeMarkdown(t.Name)))
			}
		}
	}
	return append(deleted, lines...)
}

func sameTally(a, b store.Tally) bool {
	return a.Name == b.Name && sameWords(a.Words, b.Words) && a.Reaction == b.Reaction &&
		a.Header == b.Header && a.Cooldown == b.Cooldown && a.SkipURLs == b.SkipURLs &&
		slices.Equal(a.Topic, b.Topic) && topicThreshold(a) == topicThreshold(b)
}

func showValue(v any) string {
	switch v := v.(type) {
	case string:
		if v == "" {
			return "empty"
		}
		return styleSpan(v)
	case bool:
		return onOffText(v)
	}
	return fmt.Sprint(v)
}

// listChange describes a list that changed: its size, and how many entries were added and
// removed, or that only the order or spelling changed.
func listChange(what string, before, after []string) string {
	added, removed := 0, 0
	for _, x := range after {
		if !slices.Contains(before, x) {
			added++
		}
	}
	for _, x := range before {
		if !slices.Contains(after, x) {
			removed++
		}
	}
	if added == 0 && removed == 0 {
		return what + ": same ones, new order or spelling"
	}
	var parts []string
	if added > 0 {
		parts = append(parts, fmt.Sprintf("%d added", added))
	}
	if removed > 0 {
		parts = append(parts, fmt.Sprintf("%d removed", removed))
	}
	return fmt.Sprintf("%s: %d → %d (%s)", what, len(before), len(after), strings.Join(parts, ", "))
}

// splitListChange is listChange as a deletion when the list loses entries, and as another change
// when it doesn't.
func splitListChange(what string, before, after []string) (gone, changed []string) {
	line := []string{listChange(what, before, after)}
	if losesAny(before, after) {
		return line, nil
	}
	return nil, line
}

// losesAny reports whether something in before isn't in after.
func losesAny[E comparable](before, after []E) bool {
	return slices.ContainsFunc(before, func(x E) bool { return !slices.Contains(after, x) })
}

func channelSummary(s store.Settings) string {
	switch {
	case s.ChannelMode == store.ChannelsAll || len(s.Channels) == 0:
		return "every channel"
	case s.ChannelMode == store.ChannelsAllow:
		return "only " + pluralCount(len(s.Channels), "channel")
	}
	return "all but " + pluralCount(len(s.Channels), "channel")
}

// entryTexts say how a list's entry changed.
type entryTexts[E any] struct {
	added, removed func(E) string
	changed        func(old, now E) string
	// loses reports whether a changed entry lost something it had. Nil: none does.
	loses func(old, now E) bool
	// order is said when the entries that stay are in a new order.
	order string
}

// entryChanges lists what differs between two lists of entries that key tells apart: the entries
// that are gone or lost something, and the new and other changed ones.
func entryChanges[E any, K comparable](before, after []E, key func(E) K, same func(a, b E) bool, say entryTexts[E]) (gone, changed []string) {
	was := make(map[K]E, len(before))
	for _, e := range before {
		was[key(e)] = e
	}
	now := make(map[K]bool, len(after))
	for _, e := range after {
		now[key(e)] = true
		switch old, ok := was[key(e)]; {
		case !ok:
			changed = append(changed, say.added(e))
		case same(old, e):
		case say.loses != nil && say.loses(old, e):
			gone = append(gone, say.changed(old, e))
		default:
			changed = append(changed, say.changed(old, e))
		}
	}
	var stay, stayed []K
	for _, e := range before {
		if now[key(e)] {
			stayed = append(stayed, key(e))
		} else {
			gone = append(gone, say.removed(e))
		}
	}
	for _, e := range after {
		if _, ok := was[key(e)]; ok {
			stay = append(stay, key(e))
		}
	}
	if !slices.Equal(stay, stayed) {
		changed = append(changed, say.order)
	}
	return gone, changed
}

func embedFixChanges(before, after []store.EmbedFix) (gone, changed []string) {
	return entryChanges(before, after,
		func(f store.EmbedFix) string { return f.Site },
		func(a, b store.EmbedFix) bool { return a == b },
		entryTexts[store.EmbedFix]{
			added:   func(f store.EmbedFix) string { return "New embed fix " + embedFixText(f) },
			removed: func(f store.EmbedFix) string { return fmt.Sprintf("No more embed fix for `%s`", f.Site) },
			changed: func(old, f store.EmbedFix) string {
				return fmt.Sprintf("Embed fix for `%s`: %s", f.Site, embedFixChange(old, f))
			},
			order: "Embed fixes: new order",
		})
}
