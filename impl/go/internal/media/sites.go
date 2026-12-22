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

// errNoSite: the link isn't one of the pages the bot fetches a video from.
var errNoSite = errors.New("not a link to a video on a site uploads cover")

// site is how one site's links are fetched. yt-dlp never gets a member's link: it gets an address
// built here from the ids in it.
type site struct {
	// extractors is yt-dlp's --use-extractors value: nothing else may read the page, nor anything
	// the page leads to. Each is a full name, and never one that reads other sites' pages.
	extractors string
	// options are more of yt-dlp's options.
	options []string
	// page is the address of the video's page for a link's path and query, "" when the link isn't to
	// a video; nil: the domain has only short links.
	page func(path string, query url.Values) string
	// short gives the address to ask where a link leads when the link is only a redirect to the
	// video's page, "" when it's not; nil: the site has no such links.
	short func(host, path string) string
	// next is the page to try after yt-dlp failed with err on page, "" for none; nil: the site has none.
	next func(page string, err error) string
	// noPairing: the site's separate video and audio tracks are never joined into one file.
	noPairing bool
}

// sites are the sites videos are fetched from, by domain. A link to any other isn't fetched. Before
// adding one, read its extractors in yt-dlp's source: every address they ask for has to be the
// site's own. Bluesky's also asks other servers, so it isn't here.
var sites = []struct {
	domain string
	site
}{
	{"instagram.com", site{extractors: "Instagram", page: instagramPage}},
	// The "audio" format is the post's music track, not the video's sound.
	{"tiktok.com", site{extractors: "TikTok", page: tiktokPage, short: tiktokShort, noPairing: true}},
	{"facebook.com", site{extractors: facebookExtractors, page: facebookPage, short: facebookShare}},
	// Facebook's short links: each is a redirect to a video's page there.
	{"fb.watch", site{extractors: facebookExtractors, short: fbWatch}},
	{"reddit.com", site{extractors: "Reddit", page: redditPage}},
	{"twitter.com", twitter},
	{"x.com", twitter},
}

const facebookExtractors = "facebook,facebook:reel"

// twitter: a post's page names the video in it, and with --no-playlist that's all that is read, not
// the cards and links the post has besides.
var twitter = site{extractors: "twitter", options: []string{"--no-playlist"}, page: twitterPage, next: twitterNext}

// siteFor returns how links on host are fetched; ok is false for a site that isn't covered.
func siteFor(host string) (s site, ok bool) {
	if strings.Contains(host, "@") {
		return site{}, false // a name to sign in with, and then the host
	}
	for _, s := range sites {
		if host == s.domain || strings.HasSuffix(host, "."+s.domain) {
			return s.site, true
		}
	}
	return site{}, false
}

var instagramPath = regexp.MustCompile(`^(?:/([A-Za-z0-9_.]+))?/(p|tv|reel)s?/([A-Za-z0-9_-]{1,64})(?:/.*)?$`)

func instagramPage(path string, _ url.Values) string {
	m := instagramPath.FindStringSubmatch(path)
	if m == nil || m[1] == "share" || m[3] == "audio" { // a code that's no post's id; a sound's page
		return ""
	}
	return "https://www.instagram.com/" + m[2] + "/" + m[3] + "/"
}

var (
	tiktokPath  = regexp.MustCompile(`^/(?:@([A-Za-z0-9_.-]*)/video|embed(?:/v2)?|share/video|v)/([0-9]{1,32})(?:\.html|/.*)?$`)
	tiktokShare = regexp.MustCompile(`^(/t)?/([A-Za-z0-9_]{1,64})/?$`)
)

// tiktokPage is a video's page. It opens under any account name, so a link without one needs none.
func tiktokPage(path string, _ url.Values) string {
	m := tiktokPath.FindStringSubmatch(path)
	if m == nil {
		return ""
	}
	return "https://www.tiktok.com/@" + m[1] + "/video/" + m[2]
}

// tiktokShort is where to ask what a short link leads to: vm.tiktok.com/<code>, vt.tiktok.com/<code>
// and tiktok.com/t/<code>.
func tiktokShort(host, path string) string {
	m := tiktokShare.FindStringSubmatch(path)
	short := host == "vm.tiktok.com" || host == "vt.tiktok.com"
	if m == nil || short != (m[1] == "") {
		return ""
	}
	if !short {
		host = "www.tiktok.com"
	}
	return "https://" + host + m[1] + "/" + m[2] + "/"
}

var (
	facebookPath      = regexp.MustCompile(`^/(?:(reel)|([A-Za-z0-9_.%-]+)/(videos|posts)(?:/[^/]+)?|groups/([A-Za-z0-9_.-]+)/(permalink|posts)(?:/[0-9a-f]+)?)/(pfbid[A-Za-z0-9]{1,128}|[0-9]{1,32})/?$`)
	facebookWatch     = regexp.MustCompile(`^/(?:watch(?:/live)?/?|video\.php|photo\.php|video/video\.php)$`)
	facebookStory     = regexp.MustCompile(`^/(?:story|permalink)\.php$`)
	facebookPost      = regexp.MustCompile(`^(?:pfbid[A-Za-z0-9]{1,128}|[0-9]{1,32})$`)
	facebookSharePath = regexp.MustCompile(`^/share/(?:([rv])/)?([A-Za-z0-9_-]{1,64})/?$`)
	fbWatchPath       = regexp.MustCompile(`^/([A-Za-z0-9_-]{1,64})/?$`)
	videoID           = regexp.MustCompile(`^[0-9]{1,32}$`)
)

func facebookPage(path string, query url.Values) string {
	const www = "https://www.facebook.com/"
	if facebookWatch.MatchString(path) {
		if v := query.Get("v"); videoID.MatchString(v) {
			return www + "watch/?v=" + v
		}
		return ""
	}
	if facebookStory.MatchString(path) {
		post, by := query.Get("story_fbid"), query.Get("id")
		if facebookPost.MatchString(post) && videoID.MatchString(by) {
			return www + "permalink.php?story_fbid=" + post + "&id=" + by
		}
		return ""
	}
	m := facebookPath.FindStringSubmatch(path)
	switch {
	case m == nil:
		return ""
	case m[1] != "":
		return www + "reel/" + m[6] + "/"
	case m[4] != "":
		return www + "groups/" + m[4] + "/" + m[5] + "/" + m[6] + "/"
	}
	return www + m[2] + "/" + m[3] + "/" + m[6] + "/"
}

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

var redditPath = regexp.MustCompile(`^(/(?:r|user)/[A-Za-z0-9_-]{1,64})?/comments/([a-z0-9]{1,16})(?:/.*)?$`)

func redditPage(path string, _ url.Values) string {
	m := redditPath.FindStringSubmatch(path)
	if m == nil {
		return ""
	}
	return "https://www.reddit.com" + m[1] + "/comments/" + m[2] + "/"
}

var twitterPath = regexp.MustCompile(`^/(?:(?:i/web|[A-Za-z0-9_]{1,64})/status|statuses)/([0-9]{1,32})(?:/(?:video|photo)/([1-9]))?(?:/.*)?$`)

// twitterPage is the page of one of a post's videos: the one the link names, or the first.
func twitterPage(path string, _ url.Values) string {
	m := twitterPath.FindStringSubmatch(path)
	if m == nil {
		return ""
	}
	if m[2] == "" {
		m[2] = "1"
	}
	return "https://x.com/i/status/" + m[1] + "/video/" + m[2]
}

// twitterNext is the page of a post's next attachment when yt-dlp says that page's isn't a video: a
// post has up to four, photos and videos mixed.
func twitterNext(page string, err error) string {
	last := len(page) - 1
	if page[last] >= '4' || !strings.Contains(err.Error(), "Media #"+page[last:]+" is not a video") {
		return ""
	}
	return page[:last] + string(page[last]+1)
}

var linkScheme = regexp.MustCompile(`(?i)^https?://`)

// splitLink cuts a link as text, the way the embed fixer built it: the host up to the first "/", "?"
// or "#", in lower case, the path up to the first "?" or "#", and the query. ok is false without
// http(s)://.
func splitLink(link string) (host, path string, query url.Values, ok bool) {
	loc := linkScheme.FindStringIndex(link)
	if loc == nil {
		return "", "", nil, false
	}
	rest, _, _ := strings.Cut(link[loc[1]:], "#")
	rest, raw, _ := strings.Cut(rest, "?")
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		rest, path = rest[:i], rest[i:]
	}
	query, _ = url.ParseQuery(raw) // what it could read
	return strings.ToLower(rest), path, query, true
}

// readLink finds how link is fetched: its video's page, or the address to ask where it leads. Both are ""
// when it isn't a link to a video on one of the sites.
func readLink(link string) (s site, page, short string) {
	host, path, query, ok := splitLink(link)
	if !ok {
		return site{}, "", ""
	}
	if s, ok = siteFor(host); !ok {
		return site{}, "", ""
	}
	if s.page != nil {
		page = s.page(path, query)
	}
	if page == "" && s.short != nil {
		short = s.short(host, path)
	}
	return s, page, short
}

// Covers reports whether link looks like a video's on a site the bot fetches from. Any other never
// gets as far as a request.
func Covers(link string) bool {
	_, page, short := readLink(link)
	return page != "" || short != ""
}

// prepare returns the address to give yt-dlp for link, and how its site is fetched. A link that is
// only a redirect costs one request, and has to lead to a video's page on the same site; that page is
// never asked for a redirect of its own. Errors are fixed text, without any address.
func (f *Fetcher) prepare(ctx context.Context, link string) (string, site, error) {
	s, page, short := readLink(link)
	if page == "" && short == "" {
		return "", s, errNoSite
	}
	if page != "" {
		return page, s, nil
	}
	loc, err := f.location(ctx, short)
	if err != nil {
		return "", s, err
	}
	page, ok := redirectTarget(short, loc, s)
	if !ok {
		return "", s, errors.New("share link: it leads somewhere that isn't a video's page on its site")
	}
	return page, s, nil
}

// redirectTimeout is how long the one request for a share link's redirect may take.
const redirectTimeout = 10 * time.Second

// maxRedirectHeader caps the header of the answer to that request. Its body is never read.
const maxRedirectHeader = 16 << 10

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

// redirectTarget turns the Location that asked was answered with into the address to give yt-dlp: ok
// only for an https address of a video's page on the site s fetches. Like any page's address, it is
// built from the ids alone, so the tracking parameters in the Location go nowhere.
func redirectTarget(asked, location string, s site) (string, bool) {
	base, err := url.Parse(asked)
	if err != nil {
		return "", false
	}
	ref, err := url.Parse(location)
	if err != nil {
		return "", false
	}
	u := base.ResolveReference(ref)
	to, ok := siteFor(strings.ToLower(u.Hostname()))
	if u.Scheme != "https" || u.User != nil || u.Port() != "" || !ok || to.page == nil || to.extractors != s.extractors {
		return "", false
	}
	page := to.page(u.EscapedPath(), u.Query())
	return page, page != ""
}
