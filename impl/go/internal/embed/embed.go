// Package embed finds links to sites whose posts barely preview in Discord and rewrites them to
// an embed-fixer host that previews properly (spec section 8). It is pure: no Discord, no store.
package embed

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/nullposters/ciabot/impl/go/internal/match"
)

// Limits from the spec.
const (
	// MaxLinks is the most fixed links one reply holds.
	MaxLinks = 5
	// MaxRules is the most embed-fix rules a server can have.
	MaxRules = 20
	// MaxDomainLen is the longest site or host, in characters.
	MaxDomainLen = 253
)

// Rule fixes links to Site (or any of its subdomains) by moving them to Host.
type Rule struct {
	Site string
	Host string
	// KeepQuery keeps the link's query string (?...). By default it's swapped for a fake one
	// (FakeQuery), since on the sites fixers cover it's tracking.
	KeepQuery bool
	// Upload makes the bot post the linked post's video itself, with the fixed link as the
	// fallback (spec section 8.8).
	Upload bool
}

// DefaultRules returns the rules a new server starts with (spec section 8.1), in order.
func DefaultRules() []Rule {
	return []Rule{
		{Site: "instagram.com", Host: "kkinstagram.com", Upload: true},
		{Site: "twitter.com", Host: "fxtwitter.com"},
		{Site: "x.com", Host: "fxtwitter.com"},
		{Site: "tiktok.com", Host: "tnktok.com"},
		{Site: "reddit.com", Host: "rxddit.com"},
		{Site: "bsky.app", Host: "bskx.app"},
	}
}

// Fixes is what the bot does with one message.
type Fixes struct {
	// Links are the fixed links, in message order, without repeats, at most MaxLinks.
	Links []string
	// Uploads are the links whose rule uploads the video (spec section 8.8), in the order of
	// Links.
	Uploads []Upload
	// HidePreviews: every link that can show a preview was fixed, so the message's previews can
	// be hidden. Never true without links.
	HidePreviews bool
}

// Upload is a fixed link whose video the bot tries to post itself.
type Upload struct {
	// Index is the link's index in Fixes.Links: the fallback if the upload doesn't work.
	Index int
	// Source is where the video is fetched from: the post on its own site, with the query only
	// if the rule keeps it, so a tracking query is never sent.
	Source string
}

// Find returns the fixed links for a message, the ones to upload and whether its previews can be
// hidden (spec sections 8.2, 8.3 and 8.8). fake makes the query a link with tracking junk ends with
// (spec section 8.7): FakeQuery, or nil for none. Repeats are found before faking.
func Find(text string, rules []Rule, fake func(string) string) Fixes {
	code := match.CodeSpans(text)
	spoilers := spoilerSpans(text, code)
	var fixes Fixes
	var seen []string // the links before faking, in the order of fixes.Links
	allFixed := true
	for _, u := range match.URLs(text) {
		start := u[0]
		if inside(start, code) || (start > 0 && text[start-1] == '<') {
			continue // shows no preview
		}
		var l fixedLink
		ok := false
		if !inside(start, spoilers) {
			l, ok = fixLink(text[u[0]:u[1]], rules)
		}
		switch {
		case !ok:
			allFixed = false
		case slices.Contains(seen, l.fixed):
		case len(fixes.Links) < MaxLinks:
			if l.rule.Upload {
				fixes.Uploads = append(fixes.Uploads, Upload{Index: len(fixes.Links), Source: l.source})
			}
			seen = append(seen, l.fixed)
			fixes.Links = append(fixes.Links, l.posted(fake))
		default:
			allFixed = false
		}
	}
	fixes.HidePreviews = len(fixes.Links) > 0 && allFixed
	return fixes
}

// FixText returns text with every link that spec section 8.2 fixes replaced by its fixed link, for
// replacing the message (spec section 8.5), or false when there is none. Punctuation trimmed off a
// link stays after it. fake is as for Find; every link gets its own draws.
func FixText(text string, rules []Rule, fake func(string) string) (string, bool) {
	var b strings.Builder
	end := 0
	for _, l := range fixedLinks(text, rules) {
		b.WriteString(text[end:l.start])
		b.WriteString(l.posted(fake))
		end = l.end
	}
	if end == 0 {
		return text, false
	}
	b.WriteString(text[end:])
	return b.String(), true
}

// HasTracking reports whether a link in text has tracking junk (spec section 8.6).
func HasTracking(text string, rules []Rule) bool {
	return slices.ContainsFunc(fixedLinks(text, rules), func(l fixedLink) bool { return l.junk != "" })
}

// fixedLinks are the links in text that spec section 8.2 fixes, in order: not in code, after a <
// or in a spoiler, and matched by a rule.
func fixedLinks(text string, rules []Rule) []fixedLink {
	code := match.CodeSpans(text)
	spoilers := spoilerSpans(text, code)
	var out []fixedLink
	for _, u := range match.URLs(text) {
		start := u[0]
		if inside(start, code) || inside(start, spoilers) || (start > 0 && text[start-1] == '<') {
			continue
		}
		if l, ok := fixLink(text[u[0]:u[1]], rules); ok {
			l.start, l.end = start, start+len(trim(text[u[0]:u[1]]))
			out = append(out, l)
		}
	}
	return out
}

func inside(pos int, spans [][2]int) bool {
	for _, s := range spans {
		if s[0] <= pos && pos < s[1] {
			return true
		}
	}
	return false
}

// spoilerSpans finds ||spoilers|| left to right outside code: a || opens one and the next ||
// closes it. An unclosed || is plain text.
func spoilerSpans(text string, code [][2]int) [][2]int {
	var marks []int
	for i := 0; i < len(text); {
		if k := slices.IndexFunc(code, func(s [2]int) bool { return s[0] == i }); k >= 0 {
			i = code[k][1]
		} else if strings.HasPrefix(text[i:], "||") {
			marks = append(marks, i)
			i += 2
		} else {
			i++
		}
	}
	var spans [][2]int
	for k := 0; k+1 < len(marks); k += 2 {
		spans = append(spans, [2]int{marks[k], marks[k+1] + 2})
	}
	return spans
}

// trailing are dropped from the end of a link: they end the sentence, not the link.
const trailing = ".,:;!?'\"*_~>"

// trim drops trailing punctuation the way Discord does, so "(see https://x.test/a)." links to
// https://x.test/a. A closing bracket is dropped only when the link has more of it than of its
// opening one.
func trim(link string) string {
	for link != "" {
		last := link[len(link)-1]
		var opening byte
		switch last {
		case ')':
			opening = '('
		case ']':
			opening = '['
		}
		unbalanced := opening != 0 && strings.Count(link, string(last)) > strings.Count(link, string(opening))
		if !strings.ContainsRune(trailing, rune(last)) && !unbalanced {
			break
		}
		link = link[:len(link)-1]
	}
	return link
}

var schemeRe = regexp.MustCompile(`(?i)^https?://`)

// FixLink returns the fixed link for a link that a rule matches (spec section 8.2), or false.
func FixLink(link string, rules []Rule) (string, bool) {
	l, ok := fixLink(link, rules)
	return l.fixed, ok
}

// fixedLink is a link a rule fixes.
type fixedLink struct {
	fixed  string // on the fixer's host
	source string // the same post on its own site (spec section 8.8, step 2)
	rule   Rule
	// junk is the query the rule doesn't keep, with its ?, when there is anything after that
	// (spec section 8.6).
	junk string
	// start and end are where the trimmed link is in the text; only fixedLinks sets them.
	start, end int
}

// posted is the fixed link as the bot posts it: with a fake query for its tracking junk.
func (l fixedLink) posted(fake func(string) string) string {
	if l.junk == "" || fake == nil {
		return l.fixed
	}
	return l.fixed + fake(l.junk)
}

func fixLink(link string, rules []Rule) (fixedLink, bool) {
	link = trim(link)
	loc := schemeRe.FindStringIndex(link)
	if loc == nil {
		return fixedLink{}, false
	}
	rest := link[loc[1]:]
	end := len(rest)
	if i := strings.IndexAny(rest, "/?#"); i >= 0 {
		end = i
	}
	authority, rest := rest[:end], rest[end:]
	if i := strings.IndexByte(rest, '#'); i >= 0 {
		rest = rest[:i] // the fragment is always dropped
	}
	path, query := rest, ""
	if i := strings.IndexByte(rest, '?'); i >= 0 {
		path, query = rest[:i], rest[i:]
	}

	host := strings.ToLower(authority)
	if !isDomain(host) || path == "" || path == "/" {
		return fixedLink{}, false
	}
	var best *Rule
	for i, r := range rules {
		if (host == r.Site || strings.HasSuffix(host, "."+r.Site)) && (best == nil || len(r.Site) > len(best.Site)) {
			best = &rules[i]
		}
	}
	if best == nil {
		return fixedLink{}, false
	}
	junk := ""
	if !best.KeepQuery {
		if len(query) > 1 {
			junk = query
		}
		query = ""
	}
	return fixedLink{
		fixed:  "https://" + best.Host + path + query,
		source: "https://" + host + path + query,
		rule:   *best,
		junk:   junk,
	}, true
}

// domainRe is a domain name in lower case. Its last part starts with a letter, as every top-level
// domain does: one that starts with a digit is an IP address, in one of its spellings.
var domainRe = regexp.MustCompile(`^(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

func isDomain(s string) bool { return len(s) <= MaxDomainLen && domainRe.MatchString(s) }

// domain reads a domain from what a mod typed: a bare domain or a URL (spec section 8.4).
func domain(value string) (string, error) {
	trimmed := strings.TrimSpace(value)
	d := strings.ToLower(trimmed)
	if loc := schemeRe.FindStringIndex(d); loc != nil {
		d = d[loc[1]:]
	}
	d, _, _ = strings.Cut(d, "/")
	if d == "" {
		return "", errors.New("the site or host can't be empty")
	}
	if !isDomain(d) {
		return "", fmt.Errorf("%q isn't a domain like instagram.com", trimmed)
	}
	return d, nil
}

// ParseSite reads a rule's site as stored: its domain, without a leading www.
func ParseSite(value string) (string, error) {
	d, err := domain(value)
	if err != nil {
		return "", err
	}
	site := strings.TrimPrefix(d, "www.")
	if !isDomain(site) {
		return "", fmt.Errorf("%q isn't a domain like instagram.com", strings.TrimSpace(value))
	}
	return site, nil
}

// ParseHost reads a rule's fixer host as stored. It can't be the site or under it.
func ParseHost(value, site string) (string, error) {
	host, err := domain(value)
	if err != nil {
		return "", err
	}
	if host == site || strings.HasSuffix(host, "."+site) {
		return "", fmt.Errorf("%s is part of %s itself, not a fixer", host, site)
	}
	return host, nil
}

// Problems lists what's wrong with a server's rules (spec sections 2.2 and 8.4).
func Problems(rules []Rule) []error {
	var errs []error
	if len(rules) > MaxRules {
		errs = append(errs, fmt.Errorf("at most %d embed-fix sites, got %d", MaxRules, len(rules)))
	}
	seen := make(map[string]bool, len(rules))
	for _, r := range rules {
		if seen[r.Site] {
			errs = append(errs, fmt.Errorf("embed-fix site %s is listed twice", r.Site))
		}
		seen[r.Site] = true
		site, err := ParseSite(r.Site)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		host, err := ParseHost(r.Host, site)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if site != r.Site || host != r.Host {
			errs = append(errs, fmt.Errorf("the embed fix for %s must be written like instagram.com → kkinstagram.com", r.Site))
		}
	}
	return errs
}
