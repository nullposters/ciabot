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
	// Topic and TopicThreshold (spec section 5.1) are written only for a tally that has a topic.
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
		entry := fileExclusion{Features: e.Features}
		if e.User != 0 {
			entry.User = ptr(int64(e.User))
		}
		if e.Role != 0 {
			entry.Role = ptr(int64(e.Role))
		}
		d.Exclusions = append(d.Exclusions, entry)
	}
	for _, id := range s.Channels {
		d.Channels = append(d.Channels, int64(id))
	}
	slices.Sort(d.Channels)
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
		if len(t.Topic) > 0 {
			ft.Topic = t.Topic
			ft.TopicThreshold = cmp.Or(t.TopicThreshold, store.DefaultTopicThreshold)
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
// rules of spec sections 2.2 and 5.1.
func loadSettingsFile(raw map[string]any, cur store.Settings, tallies []store.Tally) (loadedSettings, error) {
	r := &fileReader{}
	s := cur
	s.Words = slices.Clone(cur.Words)
	s.Styles = slices.Clone(cur.Styles)
	s.Channels = slices.Clone(cur.Channels)
	s.EmbedFixes = slices.Clone(cur.EmbedFixes)
	out := loadedSettings{tallies: tallies}

	for _, key := range sortedKeys(raw) {
		v := raw[key]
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
			if styles, ok := r.textList(key, v); ok {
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
			if ids, ok := r.ids(key, v, "a list of channel IDs"); ok {
				slices.Sort(ids)
				s.Channels = ids
			}
		case "embed_fixes":
			if fixes, ok := r.embedFixes(key, v); ok {
				s.EmbedFixes = fixes
			}
		case "words":
			if words, ok := r.words(key, v); ok {
				s.Words = words
			}
		default:
			r.ignored = append(r.ignored, key)
		}
	}
	_, hasChannels := raw["channels"]
	_, hasMode := raw["channel_mode"]
	if hasChannels || hasMode {
		if s.ChannelMode == store.ChannelsAll && len(s.Channels) > 0 {
			r.problem("`channels` must be empty when `channel_mode` is all")
		} else if len(s.Channels) == 0 {
			// As with /cia-admin channels clear: an empty list means everywhere.
			s.ChannelMode, s.Channels = store.ChannelsAll, nil
		}
	}
	if v, ok := raw["tallies"]; ok {
		out.tallies, out.hasTallies = r.tallies(v)
	}
	out.leftOut = r.matchInterests(&s)
	if len(r.problems) == 0 {
		r.validation("", s.Validate())
	}
	if len(r.problems) > 0 {
		return loadedSettings{}, fileProblems(r.problems)
	}
	out.settings, out.ignored = s, r.ignored
	return out, nil
}

// fileReader collects the problems and ignored keys of a file as it reads it.
type fileReader struct {
	problems []string
	ignored  []string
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

func (r *fileReader) textList(where string, v any) ([]string, bool) {
	items, ok := list(v)
	out := make([]string, 0, len(items))
	for _, item := range items {
		s, isText := item.(string)
		ok = ok && isText
		out = append(out, s)
	}
	return out, r.want(where, ok, "a list of text")
}

func (r *fileReader) ids(where string, v any, what string) ([]snowflake.ID, bool) {
	items, ok := list(v)
	out := make([]snowflake.ID, 0, len(items))
	for _, item := range items {
		n, isInt := item.(int64)
		ok = ok && isInt && n >= 0
		out = append(out, snowflake.ID(n))
	}
	return out, r.want(where, ok, what)
}

// words reads a words table. A mode left out has no words.
func (r *fileReader) words(where string, v any) ([]store.Word, bool) {
	table, ok := v.(map[string]any)
	if !r.want(where, ok, "a table with `word` and `substring` lists") {
		return nil, false
	}
	words := []store.Word{}
	for _, mode := range sortedKeys(table) {
		if mode != string(store.MatchWord) && mode != string(store.MatchSubstring) {
			r.ignored = append(r.ignored, where+"."+mode)
			continue
		}
		texts, ok := r.textList(where+"."+mode, table[mode])
		if !ok {
			return nil, false
		}
		for _, text := range texts {
			text = normalizeWord(text)
			if text == "" {
				r.problem("`%s.%s` has a blank word", where, mode)
				return nil, false
			}
			w := store.Word{Text: text}
			if mode == string(store.MatchSubstring) {
				w.Mode = store.MatchSubstring
			}
			words = append(words, w)
		}
	}
	return byMode(words), true
}

// byMode is a copy of words with word mode first, then substring, each in its own order: as a
// file lists them.
func byMode(words []store.Word) []store.Word {
	words = slices.Clone(words)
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
// ones are there, and listing unknown keys as ignored. Tables are numbered from 1.
func (r *fileReader) tables(where string, v any, fields map[string]tableField, required ...string) ([]map[string]any, bool) {
	items, ok := list(v)
	out := make([]map[string]any, 0, len(items))
	for _, item := range items {
		t, isT := item.(map[string]any)
		ok = ok && isT
		out = append(out, t)
	}
	if !r.want(where, ok, "a list of tables") {
		return nil, false
	}
	for i, t := range out {
		here := fmt.Sprintf("%s[%d]", where, i+1)
		for _, key := range sortedKeys(t) {
			f, known := fields[key]
			if !known {
				r.ignored = append(r.ignored, here+"."+key)
			} else if !f.check(t[key]) {
				r.problem("`%s.%s` must be %s", here, key, f.what)
				ok = false
			}
		}
		for _, key := range required {
			if _, has := t[key]; !has {
				r.problem("`%s` needs `%s`", here, key)
				ok = false
			}
		}
	}
	return out, ok
}

func (r *fileReader) embedFixes(where string, v any) ([]store.EmbedFix, bool) {
	tables, ok := r.tables(where, v, map[string]tableField{
		"site":       {isText, "a domain"},
		"host":       {isText, "a domain"},
		"keep_query": {isBool, "true or false"},
		"upload":     {isBool, "true or false"},
	}, "site", "host")
	if !ok {
		return nil, false
	}
	fixes := []store.EmbedFix{}
	for i, t := range tables {
		site, err := embed.ParseSite(t["site"].(string))
		if err == nil {
			var host string
			if host, err = embed.ParseHost(t["host"].(string), site); err == nil {
				keep, _ := t["keep_query"].(bool)
				upload, _ := t["upload"].(bool)
				fixes = append(fixes, store.EmbedFix{Site: site, Host: host, KeepQuery: keep, Upload: upload})
				continue
			}
		}
		r.problem("`%s[%d]`: %v", where, i+1, err)
		ok = false
	}
	return fixes, ok
}

func (r *fileReader) tallies(v any) ([]store.Tally, bool) {
	tables, ok := r.tables("tallies", v, map[string]tableField{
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
	if !ok {
		return nil, false
	}
	tallies := []store.Tally{}
	seen := map[string]bool{}
	for i, t := range tables {
		here := fmt.Sprintf("tallies[%d]", i+1)
		name := tallyName(t["name"].(string))
		if seen[name] {
			r.problem("two tallies are called %q", name)
			ok = false
		}
		seen[name] = true
		reaction := strings.TrimSpace(t["reaction"].(string))
		if _, err := parseReaction(reaction); err != nil {
			r.problem("`%s.reaction`: %v", here, err)
			ok = false
		}
		words := []store.Word{}
		if w, has := t["words"]; has {
			if words, has = r.words(here+".words", w); !has {
				ok = false
				continue
			}
		}
		header, _ := t["header"].(string)
		cooldown, _ := t["cooldown"].(int64)
		skip, _ := t["skip_urls"].(bool)
		tally := store.Tally{
			Name:     name,
			Words:    words,
			Reaction: reaction,
			Header:   strings.TrimSpace(header),
			SkipURLs: skip,
		}
		if raw, has := t["topic"]; has {
			topic, isTexts := r.textList(here+".topic", raw)
			if !isTexts {
				ok = false
				continue
			}
			// Read like typed examples (spec section 6.2), but a blank one stays and refuses the file.
			for _, example := range topic {
				if example = normalizeWord(example); !slices.Contains(tally.Topic, example) {
					tally.Topic = append(tally.Topic, example)
				}
			}
		}
		if threshold, has := t["topic_threshold"].(int64); has {
			if threshold < 1 || threshold > 100 {
				r.problem("tally %s: topic threshold must be 1 to 100", name)
				ok = false
			} else if threshold != store.DefaultTopicThreshold {
				tally.TopicThreshold = int(threshold)
			}
		}
		if cooldown > int64(store.MaxTallyCooldown.Seconds()) || cooldown < 0 {
			r.problem("tally %s: cooldown must be 0 to %d seconds", name, int64(store.MaxTallyCooldown.Seconds()))
			ok = false
		} else {
			tally.Cooldown = time.Duration(cooldown) * time.Second
		}
		before := len(r.problems)
		r.validation("tally "+name+": ", tally.Validate())
		ok = ok && len(r.problems) == before
		tallies = append(tallies, tally)
	}
	if len(tables) > store.MaxTallies {
		r.problem("a server can have at most %d tallies", store.MaxTallies)
		ok = false
	}
	return tallies, ok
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

// describeSettingsImport lists each change an import makes, in plain words.
func describeSettingsImport(old store.Settings, oldTallies []store.Tally, l loadedSettings) []string {
	newTallies := oldTallies
	if l.hasTallies {
		newTallies = l.tallies
	}
	a, b := asSettingsData(old, oldTallies), asSettingsData(l.settings, newTallies)
	var lines []string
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
	if !slices.Equal(a.Reactions, b.Reactions) {
		lines = append(lines, "Reaction rules change.")
	}
	if !slices.EqualFunc(a.Exclusions, b.Exclusions, func(a, b fileExclusion) bool {
		return sameOptionalID(a.User, b.User) && sameOptionalID(a.Role, b.Role) && slices.Equal(a.Features, b.Features)
	}) {
		lines = append(lines, "Exclusions change.")
	}
	scalar("bypass_prefix", a.BypassPrefix, b.BypassPrefix)
	if !slices.Equal(a.Styles, b.Styles) {
		lines = append(lines, listChange("Styles", a.Styles, b.Styles))
	}
	if a.ChannelMode != b.ChannelMode || !slices.Equal(a.Channels, b.Channels) {
		lines = append(lines, fmt.Sprintf("Channel list: %s → %s", channelSummary(old), channelSummary(l.settings)))
	}
	scalar("dossiers_enabled", a.DossiersEnabled, b.DossiersEnabled)
	lines = append(lines, dossierSettingChanges(a, b)...)
	scalar("embeds_enabled", a.EmbedsEnabled, b.EmbedsEnabled)
	scalar("embeds_mode", a.EmbedsMode, b.EmbedsMode)
	scalar("tracking_sticker", a.TrackingSticker, b.TrackingSticker)
	scalar("tracking_sticker_chance", a.TrackingStickerChance, b.TrackingStickerChance)
	scalar("tracking_sticker_cooldown", a.TrackingStickerCooldown, b.TrackingStickerCooldown)
	lines = append(lines, embedFixChanges(old.EmbedFixes, l.settings.EmbedFixes)...)
	if !sameWords(old.Words, l.settings.Words) {
		key := func(words []store.Word) []string {
			words = byMode(words)
			out := make([]string, len(words))
			for i, w := range words {
				out[i] = string(w.Mode) + ":" + strings.ToLower(w.Text)
			}
			return out
		}
		lines = append(lines, listChange("Trigger words", key(old.Words), key(l.settings.Words)))
	}
	if l.hasTallies {
		was := map[string]store.Tally{}
		for _, t := range oldTallies {
			was[t.Name] = t
		}
		kept := map[string]bool{}
		for _, t := range l.tallies {
			kept[t.Name] = true
			if old, ok := was[t.Name]; !ok {
				lines = append(lines, fmt.Sprintf("New tally **%s**", escapeMarkdown(t.Name)))
			} else if !sameTally(old, t) {
				lines = append(lines, fmt.Sprintf("Changed tally **%s** (its counts stay)", escapeMarkdown(t.Name)))
			}
		}
		for _, t := range oldTallies {
			if !kept[t.Name] {
				lines = append(lines, fmt.Sprintf("Deleted tally **%s**, with its counts", escapeMarkdown(t.Name)))
			}
		}
	}
	return lines
}

func sameTally(a, b store.Tally) bool {
	return a.Name == b.Name && sameWords(a.Words, b.Words) && a.Reaction == b.Reaction &&
		a.Header == b.Header && a.Cooldown == b.Cooldown && a.SkipURLs == b.SkipURLs &&
		slices.Equal(a.Topic, b.Topic) && a.TopicThreshold == b.TopicThreshold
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

func channelSummary(s store.Settings) string {
	switch {
	case s.ChannelMode == store.ChannelsAll || len(s.Channels) == 0:
		return "every channel"
	case s.ChannelMode == store.ChannelsAllow:
		return "only " + pluralCount(len(s.Channels), "channel")
	}
	return "all but " + pluralCount(len(s.Channels), "channel")
}

func embedFixChanges(before, after []store.EmbedFix) []string {
	var lines []string
	was := map[string]store.EmbedFix{}
	for _, f := range before {
		was[f.Site] = f
	}
	now := map[string]bool{}
	for _, f := range after {
		now[f.Site] = true
		if old, ok := was[f.Site]; !ok {
			lines = append(lines, "New embed fix "+embedFixText(f))
		} else if old != f {
			lines = append(lines, fmt.Sprintf("Embed fix for `%s`: %s", f.Site, embedFixChange(old, f)))
		}
	}
	for _, f := range before {
		if !now[f.Site] {
			lines = append(lines, fmt.Sprintf("No more embed fix for `%s`", f.Site))
		}
	}
	if len(lines) == 0 && !slices.Equal(before, after) {
		lines = append(lines, "Embed fixes: new order")
	}
	return lines
}
