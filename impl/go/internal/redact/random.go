package redact

import (
	"slices"
	"unicode"
	"unicode/utf8"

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

// Random picks unmasked words, or every span of a ranked keyword when ranking is available.
func Random(text string, chance, wordChance int, styles []string, rng Rand, rank func() [][]match.Match) Result {
	if chance == 0 || rng.IntN(10000) >= chance {
		return Result{Text: text}
	}
	var picked []match.Match
	if rank != nil {
		for i, spans := range rank() {
			if i == 0 || rng.IntN(10000) < wordChance {
				picked = append(picked, spans...)
			}
		}
	}
	if len(picked) == 0 {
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
	} else {
		slices.SortFunc(picked, func(a, b match.Match) int { return a.Start - b.Start })
	}
	return replace(text, picked, 0, styles, rng, nil)
}

// TrimWord removes punctuation outside a candidate keyword while retaining byte offsets.
func TrimWord(text string, span match.Match, wordRune func(rune) bool) match.Match {
	for span.Start < span.End {
		r, n := utf8.DecodeRuneInString(text[span.Start:span.End])
		if wordRune(r) {
			break
		}
		span.Start += n
	}
	for span.Start < span.End {
		r, n := utf8.DecodeLastRuneInString(text[span.Start:span.End])
		if wordRune(r) {
			break
		}
		span.End -= n
	}
	return span
}

// WithRandom only tries random redaction when no trigger occurred.
func WithRandom(text string, matcher *match.Matcher, chances Chances, chance, wordChance int, styles []string, rng Rand, rank func() [][]match.Match) Result {
	res := RedactWith(text, matcher, chances, styles, rng)
	if res.Found != 0 {
		return res
	}
	return Random(text, chance, wordChance, styles, rng, rank)
}
