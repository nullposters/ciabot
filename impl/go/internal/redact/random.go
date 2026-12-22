package redact

import (
	"unicode"

	"github.com/nullposters/ciabot/impl/go/internal/match"
)

// Words returns the byte spans of unmasked, whitespace-delimited words.
func Words(text string) []match.Match {
	masked := match.Mask(text)
	var words []match.Match
	start := -1
	for i, r := range masked {
		if r == 0 || unicode.IsSpace(r) {
			if start >= 0 {
				words = append(words, match.Match{Start: start, End: i})
				start = -1
			}
		} else if start < 0 {
			start = i
		}
	}
	if start >= 0 {
		words = append(words, match.Match{Start: start, End: len(text)})
	}
	return words
}

// Random redacts randomly picked unmasked words (spec section 4.6). Chances are in hundredths of
// a percent.
func Random(text string, chance, wordChance int, styles []string, rng Rand) Result {
	if chance == 0 || rng.IntN(10000) >= chance {
		return Result{Text: text}
	}
	var picked []match.Match
	words := Words(text)
	if len(words) == 0 {
		return Result{Text: text}
	}
	for _, word := range words {
		if rng.IntN(10000) < wordChance {
			picked = append(picked, word)
		}
	}
	if len(picked) == 0 {
		picked = append(picked, words[rng.IntN(len(words))])
	}
	return replace(text, picked, 0, styles, rng, nil)
}

// WithRandom only tries random redaction when no trigger occurred.
func WithRandom(text string, matcher *match.Matcher, chances Chances, chance, wordChance int, styles []string, rng Rand) Result {
	res := RedactWith(text, matcher, chances, styles, rng)
	if res.Found != 0 {
		return res
	}
	return Random(text, chance, wordChance, styles, rng)
}
