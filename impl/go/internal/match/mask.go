package match

import (
	"regexp"
	"strings"
)

var (
	urlRe = regexp.MustCompile(`(?i)\bhttps?://\S+`)

	// Discord markup whose text must never be matched or redacted.
	tokenRe = regexp.MustCompile(strings.Join([]string{
		`<@[!&]?\d+>`,             // user and role mentions
		`<#\d+>`,                  // channel mentions
		`</[^<>\n]+:\d+>`,         // slash command mentions
		`<t:-?\d+(?::[A-Za-z])?>`, // timestamps
		`<a?:\w+:\d+>`,            // custom emoji
		`@(?:everyone|here)\b`,    // mass mentions
	}, "|"))
)

// HasURL reports whether text contains an http or https URL anywhere, code included. The js tally
// skips such messages so links with ".js" in them don't count.
func HasURL(text string) bool {
	return urlRe.MatchString(text)
}

// URLs returns the byte ranges of every URL in text (the URL rule of spec section 3.5), code
// included. Embed fixes use it to find links.
func URLs(text string) [][2]int {
	var out [][2]int
	for _, s := range urlRe.FindAllStringIndex(text, -1) {
		out = append(out, [2]int{s[0], s[1]})
	}
	return out
}

// CodeSpans returns the byte ranges of fenced code blocks and inline code, delimiters included,
// as Mask finds them.
func CodeSpans(text string) [][2]int { return codeSpans(text) }

// maskByte replaces masked bytes. It is neither whitespace nor a word rune, so a masked region
// ends a word but can't be part of a phrase's whitespace.
const maskByte = 0

// Mask returns text with every byte that must not be matched replaced by a NUL byte: fenced code
// blocks, inline code, URLs, mentions, timestamps and custom emoji. The result has the same length
// as text, so byte offsets into it are offsets into text. An unclosed code fence or backtick is
// left alone, as Discord shows it literally. A term containing any of that syntax never matches.
func Mask(text string) string {
	var b []byte
	mask := func(start, end int) {
		if b == nil {
			b = []byte(text)
		}
		for i := start; i < end; i++ {
			b[i] = maskByte
		}
	}
	for _, s := range codeSpans(text) {
		mask(s[0], s[1])
	}
	for _, s := range urlRe.FindAllStringIndex(text, -1) {
		mask(s[0], s[1])
	}
	for _, s := range tokenRe.FindAllStringIndex(text, -1) {
		mask(s[0], s[1])
	}
	if b == nil {
		return text
	}
	return string(b)
}

// codeSpans returns the byte ranges of fenced code blocks and inline code (one or two backticks
// each side), delimiters included.
func codeSpans(text string) [][2]int {
	var spans [][2]int
	for i := 0; i < len(text); {
		if text[i] != '`' {
			i++
			continue
		}
		run := 1
		for i+run < len(text) && text[i+run] == '`' {
			run++
		}
		delim := "```"
		if run < 3 {
			delim = text[i : i+run]
		}
		open := len(delim)
		if run >= 3 {
			open = run
		}
		if k := strings.Index(text[i+open:], delim); k >= 0 {
			end := i + open + k + len(delim)
			spans = append(spans, [2]int{i, end})
			i = end
			continue
		}
		i += run
	}
	return spans
}
