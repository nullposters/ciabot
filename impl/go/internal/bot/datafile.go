package bot

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/disgoorg/snowflake/v2"

	"github.com/nullposters/ciabot/impl/go/internal/store"
)

// Data files (spec section 2.5): what a settings file leaves out, for moving a server to a bot
// account run by someone else. /cia-admin export data:true sends one next to the settings file:
// JSON with the pause, every tally's counts and every RAADS-R score. Importing it replaces what it holds and nothing
// else:
//
//   - pause, when it's there, replaces the pause;
//   - each tally in tallies that the server has gets exactly those counts. A tally the server
//     doesn't have is skipped (import the settings file first), and tallies left out keep theirs;
//   - each person in raads gets exactly that RAADS-R score, and people left out keep theirs;
//   - each person in dossiers gets exactly that file, in enlist mode (enlistdata.go). In the other
//     modes the key is ignored and listed, like any key this bot doesn't know.
//
// Webhooks aren't in it: each bot account makes its own, and their tokens shouldn't travel. A file
// with any problem changes nothing.

const (
	dataKind   = "ciabot_data"
	dataFormat = 1
	// maxDataFile is the largest data file: below Discord's 10 MB upload limit, so an export
	// always fits.
	maxDataFile = 8 * 1024 * 1024
)

// dataFile is a loaded data file.
type dataFile struct {
	// pause replaces the pause when set; nil when the file has none.
	pause *store.Pause
	// counts are each tally's counts, by tally name, in names, the file's order.
	counts map[string][]store.TallyCount
	names  []string
	// raads are the RAADS-R scores.
	raads []store.RaadsScore
	// files are the people's dossiers; nil when the file has none.
	files []store.EnlistFile
	// ignored are the keys this bot doesn't know, like "tallies[0].colour".
	ignored []string
}

// isDataFile reports whether an attachment is a data file rather than a settings file. A TOML
// file can't start with a brace, so it never takes a settings file for one.
func isDataFile(data []byte) bool {
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	return bytes.HasPrefix(bytes.TrimLeft(data, " \t\r\n"), []byte("{"))
}

type dataCount struct {
	User  string `json:"user"`
	Count int    `json:"count"`
	Last  int64  `json:"last"`
}

type dataTally struct {
	Name   string      `json:"name"`
	Counts []dataCount `json:"counts"`
}

type dataRaads struct {
	User  string `json:"user"`
	Score int    `json:"score"`
}

// dumpData writes the server's data file at now, with the extra keys this deployment has.
func dumpData(ctx context.Context, st *store.Store, guildID snowflake.ID, now time.Time, extra ...dataKey) ([]byte, error) {
	d, err := st.ServerData(ctx, guildID)
	if err != nil {
		return nil, err
	}
	return dumpServerData(d, now, extra...)
}

// dumpServerData writes d as the data file of a server at now.
func dumpServerData(d store.ServerData, now time.Time, extra ...dataKey) ([]byte, error) {
	var pause any // null: not paused
	switch {
	case d.Settings.PausedForever:
		pause = "forever"
	case d.Settings.Paused(now):
		pause = d.Settings.PausedUntil.Unix()
	}
	var b bytes.Buffer
	line := func(v any) string {
		raw, err := json.Marshal(v)
		if err != nil {
			panic(err) // only plain strings and numbers
		}
		return string(raw)
	}
	fmt.Fprintf(&b, "{\n  %q: %d,\n  \"pause\": %s,\n  \"tallies\": [", dataKind, dataFormat, line(pause))
	// One tally or score per line: small enough to send, and still readable.
	for i, t := range d.Tallies {
		counts := d.Counts[t.Name]
		dt := dataTally{Name: t.Name, Counts: make([]dataCount, len(counts))}
		for j, c := range counts {
			dt.Counts[j] = dataCount{User: c.UserID.String(), Count: c.Count, Last: fileTime(c.Last)}
		}
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString("\n    " + line(dt))
	}
	if len(d.Tallies) > 0 {
		b.WriteString("\n  ")
	}
	b.WriteString("],\n  \"raads\": [")
	for i, r := range d.Raads {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString("\n    " + line(dataRaads{User: r.UserID.String(), Score: r.Score}))
	}
	if len(d.Raads) > 0 {
		b.WriteString("\n  ")
	}
	b.WriteString("]")
	if slices.Contains(extra, dataDossiers) {
		if err := dumpEnlistFiles(&b, d.Files, now); err != nil {
			return nil, err
		}
	}
	b.WriteString("\n}\n")
	return b.Bytes(), nil
}

// loadDataFile parses and checks a data file, reading the extra keys this deployment has. It
// returns fileProblems listing every problem.
func loadDataFile(data []byte, extra ...dataKey) (dataFile, error) {
	return (&fileReader{}).dataFile(data, extra...)
}

func (r *fileReader) dataFile(data []byte, extra ...dataKey) (dataFile, error) {
	if len(data) > maxDataFile {
		return dataFile{}, fileProblems{fmt.Sprintf("the file is over %d MB", maxDataFile/(1024*1024))}
	}
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	if !utf8.Valid(data) {
		return dataFile{}, fileProblems{"the file isn't UTF-8 text"}
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var raw any
	if err := dec.Decode(&raw); err != nil {
		return dataFile{}, fileProblems{fmt.Sprintf("it isn't valid JSON: %v", err)}
	}
	if _, err := dec.Token(); err != io.EOF {
		return dataFile{}, fileProblems{"it isn't valid JSON: there's more after the object"}
	}
	obj, _ := raw.(map[string]any)
	format, ok := wholeNumber(obj[dataKind])
	if !ok {
		return dataFile{}, fileProblems{fmt.Sprintf("it isn't a data file: it needs `%q: %d` at the top", dataKind, dataFormat)}
	}
	if format > dataFormat {
		return dataFile{}, fileProblems{fmt.Sprintf("it's format %d, from a newer version of the bot; this one reads format %d", format, dataFormat)}
	}
	out := dataFile{counts: map[string][]store.TallyCount{}}
	for _, key := range sortedKeys(obj) {
		switch key {
		case dataKind:
		case "pause":
			out.pause = r.pause(obj[key])
		case "tallies":
			r.tallyCounts(obj[key], &out)
		case "raads":
			out.raads = r.raads(obj[key])
		case string(dataDossiers):
			if !slices.Contains(extra, dataDossiers) {
				r.ignored = append(r.ignored, key)
				continue
			}
			out.files = r.enlistFiles(obj[key])
		default:
			r.ignored = append(r.ignored, key)
		}
	}
	if len(r.problems) > 0 {
		return dataFile{}, fileProblems(r.problems)
	}
	out.ignored = r.ignored
	return out, nil
}

// wholeNumber is a JSON number with no fraction or exponent.
func wholeNumber(v any) (int64, bool) {
	n, ok := v.(json.Number)
	if !ok || strings.ContainsAny(string(n), ".eE") {
		return 0, false
	}
	i, err := n.Int64()
	return i, err == nil
}

// maxUnixTime is the last second of the year 9999, UTC: later times can't be saved.
const maxUnixTime = 253402300799

// unixTime is a JSON number of Unix seconds, from 0 through maxUnixTime, kept to the second (rounded
// down). It's in UTC, as its year in a zone ahead could be past 9999.
func unixTime(v any) (time.Time, bool) {
	n, ok := v.(json.Number)
	if !ok {
		return time.Time{}, false
	}
	f, err := n.Float64()
	if err != nil || math.IsInf(f, 0) || math.IsNaN(f) || f < 0 || math.Floor(f) > maxUnixTime {
		return time.Time{}, false
	}
	return time.Unix(int64(math.Floor(f)), 0).UTC(), true
}

// fileTime is t as data files and sync events write a saved time, in Unix seconds. Imports used to
// save later times than they take now, which are written as the latest one they take.
func fileTime(t time.Time) int64 { return min(t.Unix(), maxUnixTime) }

// savedTime is unixTime for a person's last counted message or when they enlisted. With lateTimes, a
// time past the latest one is read as that one.
func (r *fileReader) savedTime(v any) (time.Time, bool) {
	if n, ok := v.(json.Number); ok && r.lateTimes {
		if f, err := n.Float64(); err == nil && f > maxUnixTime {
			v = json.Number(strconv.Itoa(maxUnixTime))
		}
	}
	return unixTime(v)
}

func (r *fileReader) pause(v any) *store.Pause {
	switch {
	case v == nil:
		return &store.Pause{}
	case v == "forever":
		return &store.Pause{Forever: true}
	}
	at, ok := unixTime(v)
	if !r.want("pause", ok, `null, "forever", or a time in Unix seconds, up to the year 9999`) {
		return nil
	}
	return &store.Pause{Until: at}
}

// objects reads a JSON array of objects, listing unknown keys as ignored and each missing key
// as a problem. It returns where each object is, numbered from 0, and the objects, missing keys or
// not: wantKey checks the ones that are there.
func (r *fileReader) objects(where string, v any, keys ...string) (places []string, objs []map[string]any) {
	items, ok := v.([]any)
	if !r.want(where, ok, "a list") {
		return nil, nil
	}
	for i, item := range items {
		here := fmt.Sprintf("%s[%d]", where, i)
		obj, ok := item.(map[string]any)
		if !r.want(here, ok, "an object") {
			continue
		}
		for _, k := range sortedKeys(obj) {
			if !slices.Contains(keys, k) {
				r.ignored = append(r.ignored, here+"."+k)
			}
		}
		var missing []string
		for _, k := range keys {
			if _, has := obj[k]; !has {
				missing = append(missing, "`"+k+"`")
			}
		}
		if len(missing) > 0 {
			r.problem("`%s` needs %s", here, strings.Join(missing, ", "))
		}
		places, objs = append(places, here), append(objs, obj)
	}
	return places, objs
}

// wantKey is want for a key of an object, but false without a problem when the key is missing:
// objects has listed that.
func (r *fileReader) wantKey(obj map[string]any, where, key string, ok bool, what string) bool {
	if _, has := obj[key]; !has {
		return false
	}
	return r.want(where+"."+key, ok, what)
}

func (r *fileReader) tallyCounts(v any, out *dataFile) {
	places, tallies := r.objects("tallies", v, "name", "counts")
	for i, t := range tallies {
		here := places[i]
		name, ok := t["name"].(string)
		named := r.wantKey(t, here, "name", ok && store.ValidTallyName(name), "a tally name")
		if _, dup := out.counts[name]; named && dup {
			r.problem("tally `%s` is listed twice", name)
		}
		counts := []store.TallyCount{}
		users := map[snowflake.ID]bool{}
		var cplaces []string
		var cobjs []map[string]any
		if list, has := t["counts"]; has {
			cplaces, cobjs = r.objects(here+".counts", list, "user", "count", "last")
		}
		for j, c := range cobjs {
			at := cplaces[j]
			user, userOK := userID(c["user"])
			r.wantKey(c, at, "user", userOK, "a user ID, as text")
			count, countOK := wholeNumber(c["count"])
			countOK = countOK && count >= 1 && count <= math.MaxInt32
			r.wantKey(c, at, "count", countOK, "a whole number, at least 1")
			last, lastOK := r.savedTime(c["last"])
			r.wantKey(c, at, "last", lastOK, "a time in Unix seconds, up to the year 9999")
			switch {
			case userOK && users[user]:
				r.problem("`%s` counts user %s twice", here, user)
			case userOK:
				users[user] = true
				counts = append(counts, store.TallyCount{UserID: user, Count: int(count), Last: last})
			}
		}
		if named {
			out.counts[name] = counts
			out.names = append(out.names, name)
		}
	}
}

// raads reads RAADS-R scores. Problems can end up in the log (sync), so they say where a score is,
// never whose it is or what it is.
func (r *fileReader) raads(v any) []store.RaadsScore {
	var scores []store.RaadsScore
	users := map[snowflake.ID]bool{}
	places, objs := r.objects("raads", v, "user", "score")
	for i, o := range objs {
		user, userOK := userID(o["user"])
		r.wantKey(o, places[i], "user", userOK, "a user ID, as text")
		score, scoreOK := wholeNumber(o["score"])
		scoreOK = scoreOK && score >= 0 && score <= store.MaxRaadsScore
		r.wantKey(o, places[i], "score", scoreOK, fmt.Sprintf("a whole number from 0 to %d", store.MaxRaadsScore))
		if userOK && users[user] {
			r.problem("`%s` is a second score for the same person", places[i])
		}
		users[user] = true
		scores = append(scores, store.RaadsScore{UserID: user, Score: int(score)})
	}
	return scores
}

// userID is a user ID written as a decimal string, not zero.
func userID(v any) (snowflake.ID, bool) {
	s, ok := v.(string)
	if !ok || s == "" || strings.TrimLeft(s, "0123456789") != "" {
		return 0, false
	}
	n, err := strconv.ParseUint(s, 10, 64)
	if err != nil || n == 0 {
		return 0, false
	}
	return snowflake.ID(n), true
}

// describeData lists what importing d over the server's data cur changes at now, what it deletes
// first, and notes on what it leaves out.
func describeData(cur store.ServerData, d dataFile, now time.Time) (changes, notes []string) {
	var cleared []string
	if d.pause != nil {
		was := showPause(store.Pause{Until: cur.Settings.PausedUntil, Forever: cur.Settings.PausedForever}, now)
		if is := showPause(*d.pause, now); was != is {
			changes = append(changes, fmt.Sprintf("Pause: %s → %s", was, is))
		}
	}
	for _, name := range d.names {
		current, has := cur.Counts[name]
		if !has {
			notes = append(notes, fmt.Sprintf("Skipped tally `%s`: this server has none by that name. Import the settings file first.", name))
			continue
		}
		counts := slices.Clone(d.counts[name])
		slices.SortFunc(counts, func(a, b store.TallyCount) int { return compareIDs(a.UserID, b.UserID) })
		if slices.EqualFunc(counts, current, func(a, b store.TallyCount) bool {
			return a.UserID == b.UserID && a.Count == b.Count && fileTime(a.Last) == fileTime(b.Last)
		}) {
			continue
		}
		if len(counts) > 0 {
			changes = append(changes, fmt.Sprintf("Tally `%s`: counts for %s replace the counts for %s", name, people(len(counts)), people(len(current))))
		} else {
			cleared = append(cleared, fmt.Sprintf("Tally `%s`: its counts for %s are cleared", name, people(len(current))))
		}
	}
	if len(d.raads) > 0 {
		current := make(map[snowflake.ID]int, len(cur.Raads))
		for _, r := range cur.Raads {
			current[r.UserID] = r.Score
		}
		added, replaced := 0, 0
		for _, r := range d.raads {
			switch was, has := current[r.UserID]; {
			case !has:
				added++
			case was != r.Score:
				replaced++
			}
		}
		if added+replaced > 0 {
			changes = append(changes, fmt.Sprintf("RAADS-R scores: %d added, %d replaced", added, replaced))
		}
	}
	if line := describeEnlistFiles(cur.Files, d.files); line != "" {
		changes = append(changes, line)
	}
	if len(d.ignored) > 0 {
		notes = append(notes, ignoredNote(d.ignored))
	}
	return append(cleared, changes...), notes
}

// applyData imports d into the server's latest saved state, and returns what that changed at now.
func applyData(ctx context.Context, st *store.Store, guildID snowflake.ID, d dataFile, now time.Time) (changes, notes []string, err error) {
	in := store.DataImport{Pause: d.pause, Counts: d.counts, Raads: d.raads, Files: d.files}
	err = st.ImportDataOver(ctx, guildID, in, func(cur store.ServerData) { changes, notes = describeData(cur, d, now) })
	if err != nil {
		return nil, nil, err
	}
	return changes, notes, nil
}

func showPause(p store.Pause, now time.Time) string {
	switch {
	case p.Forever:
		return "until resumed"
	case now.Before(p.Until):
		return fmt.Sprintf("until <t:%d:f>", p.Until.Unix())
	}
	return "none"
}

func people(n int) string {
	if n == 1 {
		return "1 person"
	}
	return fmt.Sprintf("%d people", n)
}

func compareIDs(a, b snowflake.ID) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// ignoredNote lists the keys of a file this bot doesn't know.
func ignoredNote(keys []string) string {
	quoted := make([]string, len(keys))
	for i, k := range keys {
		quoted[i] = "`" + strings.ReplaceAll(k, "`", "'") + "`"
	}
	return "Ignored, as this bot doesn't know them: " + strings.Join(quoted, ", ") + "."
}
