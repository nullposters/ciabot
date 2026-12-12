package media

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// site is how one site's links are fetched.
type site struct {
	// extractors is yt-dlp's --use-extractors value: nothing else may read the link.
	extractors string
	// rewrite gives the host and path yt-dlp knows the link by; nil: they stay as they are.
	rewrite func(host, path string) (string, string)
	// redirect gives the address to ask where a link leads when the link is only a redirect to the
	// video's page, "" when it's not; nil: the site has no such links.
	redirect func(host, path string) string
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
	// Only the extractors for a video and a reel. Another of yt-dlp's takes
	// facebook.com/flx/warn/?u=<address> and hands <address> to whichever extractor knows it: with
	// the others on, a link to Facebook could make the bot fetch from any site, or a local address.
	{"facebook.com", site{extractors: facebookExtractors, redirect: facebookShare}},
	// Facebook's short links: each is a redirect to a video's page there.
	{"fb.watch", site{extractors: facebookExtractors, redirect: fbWatch}},
}

const facebookExtractors = "facebook,facebook:reel"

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

var (
	facebookSharePath = regexp.MustCompile(`^/share/(?:([rv])/)?([A-Za-z0-9_-]{1,64})/?$`)
	fbWatchPath       = regexp.MustCompile(`^/([A-Za-z0-9_-]{1,64})/?$`)
)

// facebookShare is where to ask what a share link leads to: /share/r/<code>/, /share/v/<code>/
// and /share/<code>/ are what the app's share button makes, and yt-dlp doesn't read them. The
// address is made of the link's kind and code alone, on www whichever host the link named.
func facebookShare(_, path string) string {
	m := facebookSharePath.FindStringSubmatch(path)
	if m == nil {
		return ""
	}
	kind := ""
	if m[1] != "" {
		kind = m[1] + "/"
	}
	return "https://www.facebook.com/share/" + kind + m[2] + "/"
}

// fbWatch is where to ask what an fb.watch/<code>/ link leads to, made of its code alone.
func fbWatch(_, path string) string {
	m := fbWatchPath.FindStringSubmatch(path)
	if m == nil {
		return ""
	}
	return "https://fb.watch/" + m[1] + "/"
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
// extractors always apply, whatever the link looks like. Its redirect and its rewrite only run when
// the authority is the bare host, which is all the bot sends: no userinfo, no port. A link that is
// only a redirect costs one request, and the page it leads to is the address; errors about it are
// fixed text, without that page's address or any other.
func (f *Fetcher) prepare(ctx context.Context, link string) (target string, s site, err error) {
	authority, host, path, tail, ok := splitLink(link)
	if !ok {
		return link, defaultSite, nil
	}
	s = siteFor(host)
	if strings.ToLower(authority) != host {
		return link, s, nil
	}
	if s.redirect != nil {
		if addr := s.redirect(host, path); addr != "" {
			loc, err := f.location(ctx, addr)
			if err != nil {
				return "", s, err
			}
			if target, ok = redirectTarget(addr, loc); !ok {
				return "", s, errors.New("share link: it leads somewhere that isn't a page on Facebook")
			}
			return target, s, nil
		}
	}
	if s.rewrite != nil {
		if h, p := s.rewrite(host, path); h != host || p != path {
			return "https://" + h + p + tail, s, nil
		}
	}
	return link, s, nil
}

// redirectTimeout is how long the one request for a share link's redirect may take.
const redirectTimeout = 10 * time.Second

// maxRedirectHeader caps the header of the answer to that request. Its body is never read.
const maxRedirectHeader = 16 << 10

// redirectTransport is the default transport with the cap on an answer's header, on connections of
// its own.
func redirectTransport() http.RoundTripper {
	t := &http.Transport{Proxy: http.ProxyFromEnvironment}
	if d, ok := http.DefaultTransport.(*http.Transport); ok {
		t = d.Clone()
	}
	t.MaxResponseHeaderBytes = maxRedirectHeader
	return t
}

// location asks addr, once, where it redirects to, and returns the answer's Location as it came.
// The request goes straight to the transport, so nothing follows the redirect, and nothing parses
// the Location either: a client's error quotes one it can't parse, signed parts included. It carries
// no cookies and Go's own User-Agent (Facebook answered a browser's with a 400). addr is one this
// package built, never a member's text. The errors are fixed text, around the context's own when the
// time ran out or the fetch was cancelled.
func (f *Fetcher) location(ctx context.Context, addr string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, redirectTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, addr, nil)
	if err != nil {
		return "", errors.New("share link: bad address")
	}
	resp, err := f.redirects.RoundTrip(req)
	if err != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("share link: %w", ctx.Err())
		}
		return "", errors.New("share link: the request for where it leads failed")
	}
	resp.Body.Close() // unread
	switch resp.StatusCode {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		if loc := resp.Header.Get("Location"); loc != "" {
			return loc, nil
		}
	}
	// What a code that's dead or was never there gets: a page, not a redirect.
	return "", errors.New("share link: it leads nowhere")
}

var (
	facebookHost = regexp.MustCompile(`^(?:[a-z0-9-]+\.)*facebook\.com$`)
	watchID      = regexp.MustCompile(`^[0-9]{1,32}$`)
)

// redirectTarget turns the Location that asked was answered with into the address to give yt-dlp:
// ok only for an https page on facebook.com or a host under it, with no userinfo and no port. The
// host is matched whole, not by its ending: Go parses hosts like "evil.example;.facebook.com". The
// address is built again from the host and the path alone, so the tracking parameters Facebook adds
// to the Location go nowhere; only /watch keeps its v, the video's id. The target is never asked for
// its own redirect.
func redirectTarget(asked, location string) (string, bool) {
	base, err := url.Parse(asked)
	if err != nil {
		return "", false
	}
	ref, err := url.Parse(location)
	if err != nil {
		return "", false
	}
	u := base.ResolveReference(ref)
	host := strings.ToLower(u.Hostname())
	if u.Scheme != "https" || u.User != nil || u.Port() != "" || !facebookHost.MatchString(host) {
		return "", false
	}
	target := url.URL{Scheme: "https", Host: host, Path: u.Path}
	if u.Path == "/watch" || u.Path == "/watch/" {
		if v := u.Query().Get("v"); watchID.MatchString(v) {
			target.RawQuery = "v=" + v
		}
	}
	return target.String(), true
}
