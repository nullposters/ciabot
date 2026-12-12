package media

import (
	"context"
	"regexp"
	"strings"
)

// site is how one site's links are fetched.
type site struct {
	// extractors is yt-dlp's --use-extractors value: nothing else may read the link.
	extractors string
	// rewrite gives the host and path yt-dlp knows the link by; nil: they stay as they are.
	rewrite func(host, path string) (string, string)
	// noPairing: the site's separate video and audio tracks are never joined into one file.
	noPairing bool
}

// defaultSite reads a link with whatever yt-dlp has for its site, but never the generic extractor,
// which fetches any address.
var defaultSite = site{extractors: "default,-generic"}

// sites are the sites fetched their own way, by domain.
var sites = []struct {
	domain string
	site
}{
	// Only a video's page and the short links to one: a profile link would upload the account's
	// newest video and a live one never ends, so neither gets an extractor and both fail at once,
	// without a request. And the "audio" format is the post's music track, not the video's sound.
	{"tiktok.com", site{extractors: "TikTok,vm.tiktok", rewrite: tiktokLink, noPairing: true}},
}

// siteFor returns how links on host are fetched: the row of its domain, or the default.
func siteFor(host string) site {
	for _, s := range sites {
		if host == s.domain || strings.HasSuffix(host, "."+s.domain) {
			return s.site
		}
	}
	return defaultSite
}

var tiktokOldPath = regexp.MustCompile(`^/v/([0-9]+)\.html$`)

// tiktokLink puts a video's page where yt-dlp looks for it: on www.tiktok.com (it doesn't know
// tiktok.com or m.tiktok.com), and not at the mobile site's /v/<id>.html. A page opens under any
// account name, so the old path needs none.
func tiktokLink(host, path string) (string, string) {
	if host == "tiktok.com" || host == "m.tiktok.com" {
		host = "www.tiktok.com"
	}
	if m := tiktokOldPath.FindStringSubmatch(path); m != nil && host == "www.tiktok.com" {
		path = "/@/video/" + m[1]
	}
	return host, path
}

var linkScheme = regexp.MustCompile(`(?i)^https?://`)

// splitLink cuts a link as text, the way the embed fixer built it: the authority up to the first
// "/", "?" or "#", the path up to the first "?" or "#", and the rest as tail. host is the authority
// in lower case without userinfo, port or trailing dots. The link is never parsed as a URL: one
// that Go refuses and yt-dlp reads must still get its site's row. ok is false without http(s)://.
func splitLink(link string) (authority, host, path, tail string, ok bool) {
	loc := linkScheme.FindStringIndex(link)
	if loc == nil {
		return "", "", "", "", false
	}
	rest := link[loc[1]:]
	end := len(rest)
	if i := strings.IndexAny(rest, "/?#"); i >= 0 {
		end = i
	}
	authority, rest = rest[:end], rest[end:]
	path = rest
	if i := strings.IndexAny(rest, "?#"); i >= 0 {
		path, tail = rest[:i], rest[i:]
	}
	host = strings.ToLower(authority)
	if i := strings.LastIndexByte(host, '@'); i >= 0 {
		host = host[i+1:]
	}
	if i := strings.IndexByte(host, ':'); i >= 0 {
		host = host[:i]
	}
	return authority, strings.TrimRight(host, "."), path, tail, true
}

// prepare returns the address to give yt-dlp for link, and how its site is fetched. The site's
// extractors always apply, whatever the link looks like. Its rewrite only runs when the authority
// is the bare host, which is all the bot sends: no userinfo, no port.
func (f *Fetcher) prepare(ctx context.Context, link string) (target string, s site, err error) {
	authority, host, path, tail, ok := splitLink(link)
	if !ok {
		return link, defaultSite, nil
	}
	s = siteFor(host)
	if s.rewrite != nil && strings.ToLower(authority) == host {
		if h, p := s.rewrite(host, path); h != host || p != path {
			return "https://" + h + p + tail, s, nil
		}
	}
	return link, s, nil
}
