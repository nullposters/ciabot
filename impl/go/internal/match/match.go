// Package match finds trigger and tally words in Discord message text.
//
// Matching is case-insensitive. Each term has a Mode: ModeWord (the default) matches whole words
// and multi-word phrases, with punctuation around them allowed; ModeSubstring matches anywhere,
// inside other words too. Text inside code blocks, inline code, URLs, mentions and custom emoji is
// never matched (see Mask).
//
// The package is pure: no Discord types, no storage, no I/O.
package match

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Mode says how a term is matched.
type Mode string

const (
	// ModeWord matches whole words only: "bomb" matches "bomb!" but not "bombastic".
	ModeWord Mode = "word"
	// ModeSubstring matches anywhere: "js" matches "adjust".
	ModeSubstring Mode = "substring"
)

// ParseMode parses a mode name, case-insensitively. An empty name is ModeWord.
func ParseMode(s string) (Mode, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", string(ModeWord):
		return ModeWord, nil
	case string(ModeSubstring):
		return ModeSubstring, nil
	}
	return "", fmt.Errorf("unknown match mode %q (want %q or %q)", s, ModeWord, ModeSubstring)
}

// Term is one word or phrase to look for. An empty Mode means ModeWord.
type Term struct {
	Text string
	Mode Mode
}

// Match is one occurrence of a term in a text.
type Match struct {
	// Term is the index of the matched term in the slice given to New.
	Term int
	// Start and End are byte offsets into the original text: text[Start:End] is what matched.
	Start, End int
}

type compiled struct {
	index     int
	runes     []rune // lower-cased; each whitespace run collapsed to a single ' '
	substring bool
	wordStart bool // first rune is a word rune: word mode needs a boundary before it
	wordEnd   bool // last rune is a word rune: word mode needs a boundary after it
}

// Matcher finds a fixed set of terms. Build it once with New and reuse it; it is safe for
// concurrent use.
type Matcher struct {
	terms []compiled
}

// New compiles terms. Terms that are empty or only whitespace never match. In word mode a term's
// edges need a word boundary only where the edge is a letter, digit or underscore, so ".net"
// matches "asp.net" while "net" doesn't. Whitespace inside a term matches any run of whitespace.
func New(terms []Term) *Matcher {
	m := &Matcher{}
	for i, t := range terms {
		rs := normalize(t.Text)
		if len(rs) == 0 {
			continue
		}
		m.terms = append(m.terms, compiled{
			index:     i,
			runes:     rs,
			substring: t.Mode == ModeSubstring,
			wordStart: isWordRune(rs[0]),
			wordEnd:   isWordRune(rs[len(rs)-1]),
		})
	}
	return m
}

// Find returns every occurrence of the terms in text, in order and without overlaps. Where several
// terms match at the same position the longest wins, so a "dirty bomb" trigger beats "dirty".
// Masked text (see Mask) is skipped, and a phrase never spans it. A nil Matcher finds nothing.
func (m *Matcher) Find(text string) []Match {
	if m == nil || len(m.terms) == 0 || text == "" {
		return nil
	}
	rs, offs := lowerRunes(Mask(text))
	var out []Match
	for i := 0; i < len(rs); {
		best, bestEnd := -1, 0
		for ti := range m.terms {
			if end, ok := m.terms[ti].matchAt(rs, i); ok && end > bestEnd {
				best, bestEnd = ti, end
			}
		}
		if best < 0 {
			i++
			continue
		}
		out = append(out, Match{Term: m.terms[best].index, Start: offs[i], End: offs[bestEnd]})
		i = bestEnd
	}
	return out
}

// Any reports whether text contains at least one of the terms.
func (m *Matcher) Any(text string) bool {
	return len(m.Find(text)) > 0
}

// Terms returns the indexes (into the slice given to New) of the distinct terms found in text, in
// order of first appearance.
func (m *Matcher) Terms(text string) []int {
	var out []int
	seen := map[int]bool{}
	for _, f := range m.Find(text) {
		if !seen[f.Term] {
			seen[f.Term] = true
			out = append(out, f.Term)
		}
	}
	return out
}

// matchAt reports whether the term matches rs starting at i, and the rune index just past it.
func (c *compiled) matchAt(rs []rune, i int) (int, bool) {
	if !c.substring && c.wordStart && i > 0 && isWordRune(rs[i-1]) {
		return 0, false
	}
	j := i
	for _, r := range c.runes {
		if j >= len(rs) {
			return 0, false
		}
		if r == ' ' {
			if !unicode.IsSpace(rs[j]) {
				return 0, false
			}
			for j < len(rs) && unicode.IsSpace(rs[j]) {
				j++
			}
			continue
		}
		if rs[j] != r {
			return 0, false
		}
		j++
	}
	if !c.substring && c.wordEnd && j < len(rs) && isWordRune(rs[j]) {
		return 0, false
	}
	return j, true
}

// normalize lower-cases s, trims it and collapses each whitespace run to one space.
func normalize(s string) []rune {
	var out []rune
	space := false
	for _, r := range strings.TrimSpace(s) {
		if unicode.IsSpace(r) {
			space = true
			continue
		}
		if space {
			out = append(out, ' ')
			space = false
		}
		out = append(out, unicode.ToLower(r))
	}
	return out
}

// lowerRunes returns s as lower-cased runes, plus the byte offset of each rune in s and a final
// entry for len(s). unicode.ToLower maps one rune to one rune, so offsets stay valid.
func lowerRunes(s string) ([]rune, []int) {
	n := utf8.RuneCountInString(s)
	rs := make([]rune, 0, n)
	offs := make([]int, 0, n+1)
	for i, r := range s {
		rs = append(rs, unicode.ToLower(r))
		offs = append(offs, i)
	}
	offs = append(offs, len(s))
	return rs, offs
}

func isWordRune(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.Is(unicode.Mn, r)
}
