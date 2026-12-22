package bot

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"slices"
	"time"

	"github.com/disgoorg/snowflake/v2"

	"github.com/nullposters/ciabot/impl/go/internal/config"
	"github.com/nullposters/ciabot/impl/go/internal/store"
)

// Opt-in dossiers in data files (spec section 2.5): each person's file, for bots in enlist mode.

// dataKey is a data file key only some deployments have. Without it, a file's key is ignored and
// listed, and an export leaves it out.
type dataKey string

const dataDossiers dataKey = "dossiers"

// dataKeys are the data file keys a deployment with this kind of dossiers has.
func dataKeys(dossiers string) []dataKey {
	if dossiers == config.DossiersEnlist {
		return []dataKey{dataDossiers}
	}
	return nil
}

type dataEnlistDay struct {
	Day    int64              `json:"day"`
	Totals store.EnlistTotals `json:"totals"`
}

type dataEnlistFile struct {
	User     string          `json:"user"`
	Enlisted int64           `json:"enlisted"`
	Days     []dataEnlistDay `json:"days"`
}

// dataFileOf is a person's file as data files and sync events write it, with its days in the window
// at now.
func dataFileOf(f store.EnlistFile, now time.Time) dataEnlistFile {
	f.DropOldDays(now)
	out := dataEnlistFile{User: f.User.String(), Enlisted: f.Enlisted.Unix(), Days: []dataEnlistDay{}}
	for _, day := range slices.Sorted(maps.Keys(f.Days)) {
		if day <= store.EnlistDay(now) {
			out.Days = append(out.Days, dataEnlistDay{day, f.Days[day]})
		}
	}
	return out
}

// dumpEnlistFiles writes the dossiers key: everyone enlisted, one person a line, with their days in
// the window at now.
func dumpEnlistFiles(ctx context.Context, b *bytes.Buffer, st *store.Store, guildID snowflake.ID, now time.Time) error {
	files, err := st.EnlistFiles(ctx, guildID)
	if err != nil {
		return err
	}
	b.WriteString(",\n  \"dossiers\": [")
	for i, f := range files {
		raw, err := json.Marshal(dataFileOf(f, now))
		if err != nil {
			return err
		}
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString("\n    ")
		b.Write(raw)
	}
	if len(files) > 0 {
		b.WriteString("\n  ")
	}
	b.WriteString("]")
	return nil
}

// enlistFiles reads the dossiers key. It returns a list that isn't nil, so an empty one differs from
// a file without the key.
func (r *fileReader) enlistFiles(v any) []store.EnlistFile {
	out := []store.EnlistFile{}
	users := map[snowflake.ID]bool{}
	places, objs := r.objects("dossiers", v, "user", "enlisted", "days")
	for i, obj := range objs {
		here := places[i]
		user, userOK := userID(obj["user"])
		r.want(here+".user", userOK, "a user ID, as text")
		enlisted, enlistedOK := unixTime(obj["enlisted"])
		r.want(here+".enlisted", enlistedOK, "a time, in Unix seconds")
		days := map[int64]store.EnlistTotals{}
		dayPlaces, dayObjs := r.objects(here+".days", obj["days"], "day", "totals")
		for j, d := range dayObjs {
			at := dayPlaces[j]
			day, dayOK := wholeNumber(d["day"])
			r.want(at+".day", dayOK, "a whole number")
			totals, totalsOK := r.enlistTotals(at+".totals", d["totals"])
			if _, twice := days[day]; dayOK && twice {
				r.problem("`%s` has day %d twice", here, day)
			}
			if dayOK && totalsOK {
				days[day] = totals
			}
		}
		switch {
		case userOK && users[user]:
			r.problem("user %s has two dossiers", user)
		case userOK && enlistedOK:
			users[user] = true
			out = append(out, store.EnlistFile{User: user, Enlisted: enlisted, Days: days})
		}
	}
	return out
}

// enlistTotals reads a day's totals. Keys left out are zero or empty.
func (r *fileReader) enlistTotals(where string, v any) (store.EnlistTotals, bool) {
	var out store.EnlistTotals
	obj, ok := v.(map[string]any)
	if !r.want(where, ok, "an object") {
		return out, false
	}
	number := func(v any, least int64) (int, bool) {
		n, ok := wholeNumber(v)
		return int(n), ok && n >= least && n <= math.MaxInt32
	}
	// counts reads an object of counts, giving each key to add, which reports whether it's valid.
	counts := func(key, what string, add func(key string, n int) bool) {
		items, isObject := obj[key].(map[string]any)
		valid := isObject
		for k, raw := range items {
			n, isNumber := number(raw, 1)
			valid = isNumber && add(k, n) && valid
		}
		ok = r.want(where+"."+key, valid, what) && ok
	}
	byID := func(into *map[snowflake.ID]int) func(string, int) bool {
		*into = map[snowflake.ID]int{}
		return func(key string, n int) bool {
			id, valid := userID(key)
			(*into)[id] = n
			return valid
		}
	}
	for _, key := range sortedKeys(obj) {
		switch key {
		case "messages", "scored", "redactions":
			n, valid := number(obj[key], 0)
			ok = r.want(where+"."+key, valid, "a whole number, at least 0") && ok
			*map[string]*int{"messages": &out.Messages, "scored": &out.Scored, "redactions": &out.Redactions}[key] = n
		case "hours":
			hours, _ := obj[key].([]any)
			valid := len(hours) == len(out.Hours)
			for i := 0; valid && i < len(hours); i++ {
				out.Hours[i], valid = number(hours[i], 0)
			}
			ok = r.want(where+"."+key, valid, "24 whole numbers, at least 0") && ok
		case "interests":
			out.Interests = map[string]int{}
			counts(key, "an object of whole numbers, at least 1", func(name string, n int) bool {
				out.Interests[name] = n
				return true
			})
		case "channels":
			counts(key, "an object from channel IDs to whole numbers, at least 1", byID(&out.Channels))
		case "replies":
			counts(key, "an object from user IDs to whole numbers, at least 1", byID(&out.Replies))
		default:
			r.ignored = append(r.ignored, where+"."+key)
		}
	}
	return out, ok
}

// describeEnlistFiles is what importing files would change, or "".
func describeEnlistFiles(ctx context.Context, st *store.Store, guildID snowflake.ID, files []store.EnlistFile) (string, error) {
	current, err := st.EnlistFiles(ctx, guildID)
	if err != nil {
		return "", err
	}
	was := map[snowflake.ID]store.EnlistFile{}
	for _, f := range current {
		was[f.User] = f
	}
	changed, replaced := 0, 0
	for _, f := range files {
		old, had := was[f.User]
		if had && old.Enlisted.Equal(f.Enlisted) && maps.EqualFunc(old.Days, f.Days, sameEnlistTotals) {
			continue
		}
		changed++
		if had {
			replaced++
		}
	}
	if changed == 0 {
		return "", nil
	}
	line := "Dossiers: " + pluralCount(changed, "file")
	if replaced > 0 {
		line += fmt.Sprintf(", replacing %s this bot has", pluralCount(replaced, "file"))
	}
	return line, nil
}

func sameEnlistTotals(a, b store.EnlistTotals) bool {
	return a.Messages == b.Messages && a.Scored == b.Scored && a.Redactions == b.Redactions && a.Hours == b.Hours &&
		maps.Equal(a.Interests, b.Interests) && maps.Equal(a.Channels, b.Channels) && maps.Equal(a.Replies, b.Replies)
}
