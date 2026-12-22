package bot

import (
	"fmt"
	"strings"
	"time"

	"github.com/nullposters/ciabot/impl/go/internal/store"
)

// maxPause is the longest pause /cia-admin pause takes as a duration. Longer
// than that, "forever" says it better (and time arithmetic stays in range).
const maxPause = 100 * 365 * 24 * time.Hour

// durationUnits are the units a duration can use.
var durationUnits = map[byte]time.Duration{
	's': time.Second,
	'm': time.Minute,
	'h': time.Hour,
	'd': 24 * time.Hour,
	'w': 7 * 24 * time.Hour,
}

// parseDuration reads whole numbers with units s, m, h, d or w, optionally
// combined and spaced ("90m", "1h30m", "2d 12h"). s must already be trimmed
// and lower-cased. ok is false when s isn't in that form; over is true when
// the total is more than max (it stops counting there, so it can't overflow).
func parseDuration(s string, max time.Duration) (total time.Duration, ok, over bool) {
	if s == "" {
		return 0, false, false
	}
	for i := 0; i < len(s); {
		if s[i] == ' ' {
			i++
			continue
		}
		start := i
		var n time.Duration
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			digit := time.Duration(s[i] - '0')
			// Check before multiplying so n can't overflow.
			if n > (max-digit)/10 {
				return 0, true, true
			}
			n = n*10 + digit
			i++
		}
		if i == start || i == len(s) {
			return 0, false, false
		}
		unit, known := durationUnits[s[i]]
		if !known {
			return 0, false, false
		}
		i++
		if n > max/unit {
			return 0, true, true
		}
		total += n * unit
		if total > max {
			return 0, true, true
		}
	}
	return total, true, false
}

// parsePause reads a pause length: "forever", or a duration (see
// parseDuration). Case and surrounding spaces are ignored. It reports forever,
// or the duration, which is positive and at most maxPause. Errors are
// userErrors.
func parsePause(s string) (d time.Duration, forever bool, err error) {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "forever" {
		return 0, true, nil
	}
	total, ok, over := parseDuration(s, maxPause)
	switch {
	case over:
		return 0, false, userErrorf("That's longer than 100 years. Use `forever` instead.")
	case !ok:
		return 0, false, userErrorf("I couldn't read \"%s\" as a duration. Use something like `30m`, `2h`, `1d12h`, `2w`, or `forever`.", escapeMarkdown(s))
	case total <= 0:
		return 0, false, userErrorf("%s", "A pause has to be longer than zero. To end a pause, use `"+adminCmd+" resume`.")
	}
	return total, false, nil
}

// parseCooldown reads a tally cooldown: "off" or "0" (no cooldown), or a
// duration (see parseDuration) of at most store.MaxTallyCooldown. Case and
// surrounding spaces are ignored. Errors are userErrors.
func parseCooldown(s string) (time.Duration, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "off" || s == "0" {
		return 0, nil
	}
	total, ok, over := parseDuration(s, store.MaxTallyCooldown)
	switch {
	case over:
		return 0, userErrorf("A cooldown can be at most %s.", formatDuration(store.MaxTallyCooldown))
	case !ok:
		return 0, userErrorf("I couldn't read \"%s\" as a cooldown. Use something like `30s`, `5m`, `1h`, or `off`.", escapeMarkdown(s))
	}
	return total, nil
}

// formatDuration shows a whole-second duration in the units parseDuration
// reads, largest first: "1w", "1d 12h", "90s" becomes "1m 30s".
func formatDuration(d time.Duration) string {
	if d <= 0 {
		return "0s"
	}
	var parts []string
	for _, u := range []struct {
		name string
		d    time.Duration
	}{{"w", 7 * 24 * time.Hour}, {"d", 24 * time.Hour}, {"h", time.Hour}, {"m", time.Minute}, {"s", time.Second}} {
		if n := d / u.d; n > 0 {
			parts = append(parts, fmt.Sprintf("%d%s", n, u.name))
			d -= n * u.d
		}
	}
	return strings.Join(parts, " ")
}
