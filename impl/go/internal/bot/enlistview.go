package bot

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/disgoorg/snowflake/v2"

	"github.com/nullposters/ciabot/impl/go/internal/store"
)

const (
	// enlistShown is how many interests, channels and associates a file shows.
	enlistShown = 4
	// enlistPatternMessages is how many messages an activity pattern takes.
	enlistPatternMessages = 20
)

// enlistFileView is everything a rendered file shows.
type enlistFileView struct {
	User snowflake.ID
	// Name is their display name in the server.
	Name string
	// Days are whole days since they enlisted.
	Days   int
	Totals store.EnlistTotals
	// Interests are the names of the server's interests now.
	Interests []string
	// ModelState is why the topic model isn't ready, or empty when it is.
	ModelState string
	// TopTally is the tally they have the highest count in, or empty.
	TopTally      string
	TopTallyCount int
}

// render is the file as text, exactly as spec section 10.4 words it.
func (f enlistFileView) render() string {
	t := f.Totals
	lines := []string{fmt.Sprintf("**FILE #%04d — %s** · Clearance: %s",
		f.User%10000, escapeMarkdown(strings.Map(unicode.ToUpper, f.Name)), enlistClearance(f.Days))}
	if t.Messages == 0 {
		lines = append(lines, "No activity on file yet. The agency is patient.", "Threat level: **GREEN**")
		return strings.Join(lines, "\n")
	}

	shown := map[string]int{}
	for name, n := range t.Interests {
		if slices.Contains(f.Interests, name) {
			shown[name] = n
		}
	}
	switch {
	case t.Scored == 0 && f.ModelState != "":
		lines = append(lines, "• Interests: not assessed (the topic model is "+f.ModelState+")")
	case len(shown) == 0:
		lines = append(lines, "• Interests: none established yet")
	default:
		lines = append(lines, "• Interests: "+joinTop(shown, func(name string, n int) string {
			return name + " " + enlistShare(n, t.Scored)
		}))
	}

	pattern, phrase := enlistPattern(t)
	activity := "• Activity: " + commas(t.Messages) + " messages in 90 days"
	if t.Messages == 1 {
		activity = "• Activity: 1 message in 90 days"
	}
	if pattern != "" {
		activity += " · " + pattern
	}
	lines = append(lines, activity)

	lines = append(lines, "• Channels: "+joinTop(t.Channels, func(id snowflake.ID, n int) string {
		return fmt.Sprintf("<#%s> %s", id, enlistShare(n, t.Messages))
	}))
	if len(t.Replies) > 0 {
		lines = append(lines, "• Known associates: "+joinTop(t.Replies, func(id snowflake.ID, n int) string {
			return fmt.Sprintf("<@%s> (%s)", id, commas(n))
		}))
	}
	redactions := "• Redactions: " + commas(t.Redactions)
	if f.TopTally != "" {
		redactions += fmt.Sprintf(" · top tally: %s (%s)", f.TopTally, commas(f.TopTallyCount))
	}
	lines = append(lines, redactions,
		fmt.Sprintf("Assessment: %s Threat level: **%s**", f.assessment(shown, phrase), enlistThreat(t)))
	return strings.Join(lines, "\n")
}

// assessment is the file's stock verdict, from the interests shown and the pattern's phrase.
func (f enlistFileView) assessment(shown map[string]int, phrase string) string {
	t := f.Totals
	days := min(max(f.Days, 1), store.EnlistWindowDays)
	var traits []string
	switch {
	case t.Messages >= 25*days:
		traits = append(traits, "high-volume output")
	case t.Messages < 2*days:
		traits = append(traits, "low-volume output")
	}
	if phrase != "" {
		traits = append(traits, phrase)
	}
	if len(shown) > 0 {
		if top := topKeys(shown)[0]; 10*shown[top] >= 3*t.Scored {
			traits = append(traits, "a persistent interest in "+top)
		} else {
			traits = append(traits, "broad interests")
		}
	}
	text := "Subject's profile is unremarkable, which is itself remarkable."
	if last := len(traits) - 1; last == 0 {
		text = "Subject exhibits " + traits[0] + "."
	} else if last > 0 {
		text = "Subject exhibits " + strings.Join(traits[:last], ", ") + " and " + traits[last] + "."
	}
	if len(t.Replies) > 0 {
		text += fmt.Sprintf(" Frequent contact with <@%s> noted.", topKeys(t.Replies)[0])
	}
	return text
}

func enlistClearance(days int) string {
	switch {
	case days < 14:
		return "PROVISIONAL"
	case days < 60:
		return "RESTRICTED"
	}
	return "COMPARTMENTED"
}

func enlistThreat(t store.EnlistTotals) string {
	switch {
	case t.Redactions == 0:
		return "GREEN"
	case 100*t.Redactions < 5*t.Messages:
		return "YELLOW"
	case 100*t.Redactions < 15*t.Messages:
		return "ORANGE"
	}
	return "RED"
}

// enlistPattern is when a person is active, and the assessment's phrase for it; both are empty
// with too few messages.
func enlistPattern(t store.EnlistTotals) (pattern, phrase string) {
	if t.Messages < enlistPatternMessages {
		return "", ""
	}
	var sums [24]int
	peak, quiet := 0, 0
	for s := range sums {
		for i := range 4 {
			sums[s] += t.Hours[(s+i)%24]
		}
		if sums[s] > sums[peak] {
			peak = s
		}
		if sums[s] < sums[quiet] {
			quiet = s
		}
	}
	if 2*sums[peak] <= 3*sums[quiet] {
		return "spread across the day, no quiet period", "no observable rest period"
	}
	window := func(s int) string { return fmt.Sprintf("%02d:00–%02d:00 UTC", s, (s+4)%24) }
	pattern = "most active " + window(peak) + " · quietest " + window(quiet)
	switch middle := (peak + 2) % 24; {
	case middle >= 22 || middle < 4:
		return pattern, "nocturnal activity"
	case middle < 9:
		return pattern, "early-morning activity"
	}
	return pattern, "regular daytime activity"
}

// enlistShare is a whole percent, halves rounded up. An imported file can have counts without a
// total to share.
func enlistShare(count, total int) string {
	if total == 0 {
		return "0%"
	}
	return strconv.Itoa((200*count+total)/(2*total)) + "%"
}

// topKeys are the keys with the highest counts, ties by the key's text in byte order.
func topKeys[K comparable](counts map[K]int) []K {
	keys := make([]K, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b K) int {
		return cmp.Or(cmp.Compare(counts[b], counts[a]), cmp.Compare(fmt.Sprint(a), fmt.Sprint(b)))
	})
	return keys[:min(len(keys), enlistShown)]
}

func joinTop[K comparable](counts map[K]int, show func(K, int) string) string {
	var parts []string
	for _, k := range topKeys(counts) {
		parts = append(parts, show(k, counts[k]))
	}
	return strings.Join(parts, " · ")
}

// commas writes a number of at least 0 with commas between groups of three digits.
func commas(n int) string {
	s := strconv.Itoa(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}
