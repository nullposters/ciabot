package bot

import (
	"strings"
	"time"
)

// maxPause is the longest pause /cia-admin pause takes as a duration. Longer
// than that, "forever" says it better (and time arithmetic stays in range).
const maxPause = 100 * 365 * 24 * time.Hour

// pauseUnits are the units a pause duration can use.
var pauseUnits = map[byte]time.Duration{
	's': time.Second,
	'm': time.Minute,
	'h': time.Hour,
	'd': 24 * time.Hour,
	'w': 7 * 24 * time.Hour,
}

// parsePause reads a pause length: "forever", or whole numbers with units s,
// m, h, d or w, optionally combined and spaced ("90m", "1h30m", "2d 12h").
// Case and surrounding spaces are ignored. It reports forever, or the
// duration, which is positive and at most maxPause. Errors are userErrors.
func parsePause(s string) (d time.Duration, forever bool, err error) {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "forever" {
		return 0, true, nil
	}
	bad := userErrorf("I couldn't read \"%s\" as a duration. Use something like `30m`, `2h`, `1d12h`, `2w`, or `forever`.", escapeMarkdown(s))
	if s == "" {
		return 0, false, bad
	}
	var total time.Duration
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
			if n > (maxPause-digit)/10 {
				return 0, false, tooLong()
			}
			n = n*10 + digit
			i++
		}
		if i == start || i == len(s) {
			return 0, false, bad
		}
		unit, ok := pauseUnits[s[i]]
		if !ok {
			return 0, false, bad
		}
		i++
		if n > maxPause/unit {
			return 0, false, tooLong()
		}
		total += n * unit
		if total > maxPause {
			return 0, false, tooLong()
		}
	}
	if total <= 0 {
		return 0, false, userErrorf("A pause has to be longer than zero. To end a pause, use `/cia-admin resume`.")
	}
	return total, false, nil
}

func tooLong() error {
	return userErrorf("That's longer than 100 years. Use `forever` instead.")
}
