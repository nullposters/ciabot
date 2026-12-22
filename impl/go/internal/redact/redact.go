// Package redact is the pure redaction engine: given a message, trigger words, chances, styles and
// a random source, it decides which trigger words "the government" censors and builds the
// censored text. No Discord types, no storage, no I/O.
package redact

import (
	"strings"

	"github.com/nullposters/ciabot/impl/go/internal/match"
)

// Chances are percentages (0–100). Trigger word n (0-based, in message order) is redacted with
// chance min(Base + n*Escalation, Max), clamped to 0–100.
type Chances struct {
	Base       int // chance for the first trigger word
	Escalation int // added for each further trigger word in the same message
	Max        int // ceiling
}

// DefaultChances: 20%, then 35%, 50%, ... up to 90%.
var DefaultChances = Chances{Base: 20, Escalation: 15, Max: 90}

// For returns the chance, in percent, that trigger word n (0-based) is redacted.
func (c Chances) For(n int) int {
	p := c.Base + n*c.Escalation
	if p > c.Max {
		p = c.Max
	}
	return min(max(p, 0), 100)
}

// DefaultStyles are the replacements a server starts with. Each is wrapped in backticks when used.
var DefaultStyles = []string{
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

// fallbackStyle replaces a style that is empty once its backticks are removed.
const fallbackStyle = "[REDACTED]"

// zeroWidthSpace separates a replacement from an adjacent backtick.
const zeroWidthSpace = "​"

// Rand is the random source. *math/rand/v2.Rand satisfies it; tests inject a seeded one.
type Rand interface {
	// IntN returns a uniform int in [0, n). n > 0.
	IntN(n int) int
}

// Result is the outcome of Redact.
type Result struct {
	// Text is the censored text, or the input unchanged when nothing was redacted.
	Text string
	// Changed reports whether at least one trigger word was redacted.
	Changed bool
	// Found is the number of trigger word occurrences in the text.
	Found int
	// Redacted is how many of them were redacted.
	Redacted int
}

// Redact finds the triggers in text (see package match for the matching rules) and rolls for each
// occurrence in order: occurrence n is redacted when rng.IntN(100) < c.For(n). A redacted
// occurrence is replaced by a style picked with rng.IntN(len(styles)), wrapped in backticks;
// backticks inside a style are removed so the wrapping holds, and a zero-width space is put between
// a replacement and any backtick touching it (another replacement included) so code spans don't
// merge. Empty styles means DefaultStyles.
// Zero redactions is a normal outcome. With no trigger in the text, rng is not used.
func Redact(text string, triggers []match.Term, c Chances, styles []string, rng Rand) Result {
	return RedactWith(text, match.New(triggers), c, styles, rng)
}

// RedactWith is Redact with a prebuilt matcher, for callers that cache one per server.
func RedactWith(text string, m *match.Matcher, c Chances, styles []string, rng Rand) Result {
	found := m.Find(text)
	res := Result{Text: text, Found: len(found)}
	if len(found) == 0 {
		return res
	}
	return replace(text, found, len(found), styles, rng, func(n int) bool { return rng.IntN(100) < c.For(n) })
}

func replace(text string, spans []match.Match, found int, styles []string, rng Rand, pick func(int) bool) Result {
	res := Result{Text: text, Found: found}
	if len(styles) == 0 {
		styles = DefaultStyles
	}

	var b []byte
	last := 0
	for n, f := range spans {
		if pick != nil && !pick(n) {
			continue
		}
		b = append(b, text[last:f.Start]...)
		// A backtick right next to ours would merge the code spans; a zero-width space keeps
		// them apart without showing.
		if len(b) > 0 && b[len(b)-1] == '`' {
			b = append(b, zeroWidthSpace...)
		}
		b = append(b, '`')
		b = append(b, clean(styles[rng.IntN(len(styles))])...)
		b = append(b, '`')
		if f.End < len(text) && text[f.End] == '`' {
			b = append(b, zeroWidthSpace...)
		}
		last = f.End
		res.Redacted++
	}
	if res.Redacted == 0 {
		return res
	}
	b = append(b, text[last:]...)
	res.Text = string(b)
	res.Changed = true
	return res
}

func clean(style string) string {
	s := strings.TrimSpace(strings.ReplaceAll(style, "`", ""))
	if s == "" {
		return fallbackStyle
	}
	return s
}
