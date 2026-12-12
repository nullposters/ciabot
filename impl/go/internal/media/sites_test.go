package media

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// asked fetches link with a yt-dlp that fails, and returns what yt-dlp was asked: the extractors
// it may use and the address.
func asked(t *testing.T, link string) (extractors, target string) {
	t.Helper()
	return askedVia(t, link, nil)
}

// askedVia is asked for a link whose redirect r answers; with nil, a request for one fails the test.
func askedVia(t *testing.T, link string, r *fakeRedirects) (extractors, target string) {
	t.Helper()
	tools := &fakeTools{ytErr: errors.New("yt-dlp: exit status 1: ERROR: no")}
	f := newTestFetcher(t, tools, true)
	if r != nil {
		f.redirects = r
	}
	if _, err := f.Fetch(context.Background(), link, 20<<20); err == nil {
		t.Fatal("Fetch() = nil, want yt-dlp's error")
	}
	yt := tools.ran("yt-dlp")
	if len(yt) != 1 {
		t.Fatalf("yt-dlp ran %d times", len(yt))
	}
	c := yt[0]
	i := slices.Index(c, "--use-extractors")
	if i < 0 || c[len(c)-2] != "--" {
		t.Fatalf("yt-dlp ran as %q, want --use-extractors, and the link last, after --", c)
	}
	return c[i+1], c[len(c)-1]
}

func TestTikTokLinkShapes(t *testing.T) {
	// yt-dlp reads a video's page on www.tiktok.com only, and short links at vm., vt. and www's /t/.
	const page = "https://www.tiktok.com/@someone/video/7000000000000000001"
	tests := []struct {
		name, link, want string
	}{
		{"www", page, page},
		{"no www", "https://tiktok.com/@someone/video/7000000000000000001", page},
		{"the mobile site", "https://m.tiktok.com/@someone/video/7000000000000000001", page},
		{"the mobile site's old path", "https://m.tiktok.com/v/7000000000000000001.html", "https://www.tiktok.com/@/video/7000000000000000001"},
		{"the old path without www", "https://tiktok.com/v/7000000000000000001.html", "https://www.tiktok.com/@/video/7000000000000000001"},
		{"a vm short link", "https://vm.tiktok.com/ZSmadeUp1/", "https://vm.tiktok.com/ZSmadeUp1/"},
		{"a vt short link", "https://vt.tiktok.com/ZSmadeUp1/", "https://vt.tiktok.com/ZSmadeUp1/"},
		{"a /t/ short link", "https://www.tiktok.com/t/ZSmadeUp1/", "https://www.tiktok.com/t/ZSmadeUp1/"},
		{"a /t/ short link without www", "https://tiktok.com/t/ZSmadeUp1/", "https://www.tiktok.com/t/ZSmadeUp1/"},
		{"a kept query", "https://m.tiktok.com/v/7000000000000000001.html?lang=en#top", "https://www.tiktok.com/@/video/7000000000000000001?lang=en#top"},
		{"any case, http", "HTTP://TikTok.com/@someone/video/7000000000000000001", page},
		{"an old path that isn't a video's", "https://m.tiktok.com/v/abc.html", "https://www.tiktok.com/v/abc.html"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			extractors, target := asked(t, tt.link)
			if target != tt.want || extractors != "TikTok,vm.tiktok" {
				t.Errorf("yt-dlp was asked for %q with %q, want %q with TikTok,vm.tiktok", target, extractors, tt.want)
			}
		})
	}

	// A rewritten link is fetched like any other.
	srv, answer := serveFixture(t, "tiktok_single_h264")
	f := newTestFetcher(t, &fakeTools{info: answer}, false)
	v, err := f.Fetch(context.Background(), "https://m.tiktok.com/v/7000000000000000003.html", 20<<20)
	if err != nil || string(v.Data) != "h264_720p_1055599-0" || len(srv.paths) != 1 {
		t.Errorf("Fetch() = %v, %v after requests for %v; want the H.264 file", v, err, srv.paths)
	}
}

func TestTikTokOnlyVideoExtractorsRun(t *testing.T) {
	// A profile link would upload the account's newest video, and a live link would hold the upload
	// slot until it timed out. Their extractors never run, however the link is written: unchanged
	// here means the link isn't one the bot builds, so it's left as it is.
	tests := []struct {
		name, link, want string // want "": unchanged
	}{
		{"a profile", "https://www.tiktok.com/@someone", ""},
		{"a live stream", "https://www.tiktok.com/@someone/live", ""},
		{"a photo post", "https://www.tiktok.com/@someone/photo/7000000000000000001", ""},
		{"a profile without www", "https://tiktok.com/@someone", "https://www.tiktok.com/@someone"},
		{"a live stream on the mobile site", "http://m.tiktok.com/@someone/live", "https://www.tiktok.com/@someone/live"},
		{"a link Go doesn't parse", "https://www.tiktok.com/@u/live%zz", ""},
		{"in capitals", "https://WWW.TIKTOK.COM/@someone/live", ""},
		{"with a port", "https://tiktok.com:443/@someone/live", ""},
		{"with userinfo", "https://user:pw@tiktok.com/@someone/live", ""},
		{"with a trailing dot", "https://tiktok.com./@someone/live", ""},
		{"another host of the site", "https://live.tiktok.com/x", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.want == "" {
				tt.want = tt.link
			}
			extractors, target := asked(t, tt.link)
			if extractors != "TikTok,vm.tiktok" || target != tt.want {
				t.Errorf("yt-dlp was asked for %q with %q, want %q with TikTok,vm.tiktok", target, extractors, tt.want)
			}
		})
	}
	if _, err := url.Parse("https://www.tiktok.com/@u/live%zz"); err == nil {
		t.Error("Go parses the link that stands for one it doesn't: pick another")
	}

	// Other sites keep every extractor but the generic one, and their links as they are.
	for _, link := range []string{
		"https://www.instagram.com/reel/AbC_1-x/",
		"https://nottiktok.com/@someone/live",
		"https://tiktok.com.site.example/@someone/live",
		"https://site.example/https://www.tiktok.com/@someone/live",
		"www.tiktok.com/@someone/live", // no scheme: not a link the bot builds
	} {
		if extractors, target := asked(t, link); extractors != "default,-generic" || target != link {
			t.Errorf("yt-dlp was asked for %q with %q, want %q with default,-generic", target, extractors, link)
		}
	}
}

func TestFetchTikTokNoExtractor(t *testing.T) {
	// What yt-dlp says, at once and without a request, to a link no allowed extractor takes.
	tools := &fakeTools{ytErr: errors.New("yt-dlp: exit status 1: ERROR: No suitable extractor found for URL <address>")}
	f := newTestFetcher(t, tools, true)
	f.http = nil // any request would panic
	links := []string{"https://www.tiktok.com/@someone", "https://www.tiktok.com/@someone/live", "https://www.tiktok.com/@someone/photo/7000000000000000001"}
	for _, link := range links {
		_, err := f.Fetch(context.Background(), link, 20<<20)
		if err == nil || !strings.Contains(err.Error(), "No suitable extractor") || errors.Is(err, ErrTooBig) {
			t.Errorf("Fetch(%s) = %v, want yt-dlp's error", link, err)
		}
	}
	if len(tools.ran("yt-dlp")) != len(links) {
		t.Errorf("yt-dlp ran %d times, want once a link", len(tools.ran("yt-dlp")))
	}
	noTools(t, tools)
}

func TestSplitLink(t *testing.T) {
	tests := []struct {
		link, authority, host, path, tail string
	}{
		{"https://www.tiktok.com/@someone/video/1", "www.tiktok.com", "www.tiktok.com", "/@someone/video/1", ""},
		{"https://vm.tiktok.com/ZSmadeUp1/?k=v#f", "vm.tiktok.com", "vm.tiktok.com", "/ZSmadeUp1/", "?k=v#f"},
		{"HTTP://WWW.TikTok.COM/x", "WWW.TikTok.COM", "www.tiktok.com", "/x", ""},
		{"https://tiktok.com", "tiktok.com", "tiktok.com", "", ""},
		{"https://tiktok.com?k=v", "tiktok.com", "tiktok.com", "", "?k=v"},
		{"https://tiktok.com#f?x", "tiktok.com", "tiktok.com", "", "#f?x"},
		{"https://tiktok.com/a#f?x", "tiktok.com", "tiktok.com", "/a", "#f?x"},
		{"https://tiktok.com:443/a", "tiktok.com:443", "tiktok.com", "/a", ""},
		{"https://user:pw@tiktok.com/a", "user:pw@tiktok.com", "tiktok.com", "/a", ""},
		{"https://a@b@tiktok.com:1:2/a", "a@b@tiktok.com:1:2", "tiktok.com", "/a", ""},
		{"https://tiktok.com../a", "tiktok.com..", "tiktok.com", "/a", ""},
		{"https://www.tiktok.com/@u/live%zz", "www.tiktok.com", "www.tiktok.com", "/@u/live%zz", ""},
		{"https:///a", "", "", "/a", ""},
	}
	for _, tt := range tests {
		authority, host, path, tail, ok := splitLink(tt.link)
		if !ok || authority != tt.authority || host != tt.host || path != tt.path || tail != tt.tail {
			t.Errorf("splitLink(%q) = %q, %q, %q, %q, %v; want %q, %q, %q, %q", tt.link, authority, host, path, tail, ok,
				tt.authority, tt.host, tt.path, tt.tail)
		}
	}
	for _, link := range []string{"", "tiktok.com/a", "//tiktok.com/a", "ftp://tiktok.com/a", " https://tiktok.com/a", "https:/tiktok.com/a"} {
		if _, _, _, _, ok := splitLink(link); ok {
			t.Errorf("splitLink(%q) = ok, want not a link", link)
		}
	}
}

func TestSiteFor(t *testing.T) {
	for _, host := range []string{"tiktok.com", "www.tiktok.com", "m.tiktok.com", "vm.tiktok.com", "vt.tiktok.com", "a.b.tiktok.com"} {
		if s := siteFor(host); s.extractors != "TikTok,vm.tiktok" || !s.noPairing || s.rewrite == nil {
			t.Errorf("siteFor(%q) = %+v, want TikTok's row", host, s)
		}
	}
	for _, host := range []string{"", "instagram.com", "nottiktok.com", "tiktok.com.site.example", "tiktok.co", "com"} {
		if s := siteFor(host); s.extractors != "default,-generic" || s.noPairing || s.rewrite != nil {
			t.Errorf("siteFor(%q) = %+v, want the default row", host, s)
		}
	}
}

// facebookOnly is the --use-extractors value for a Facebook link.
const facebookOnly = "facebook,facebook:reel"

// shareLink is a Facebook share link, the way the bot gets it from a rule, and shareAsked the
// address asked for its redirect.
const (
	shareLink  = "https://www.facebook.com/share/r/MadeUpCode1/"
	shareAsked = shareLink
)

func TestFacebookLinkShapes(t *testing.T) {
	const (
		reel  = "https://www.facebook.com/reel/1000000000000001/"
		video = "https://www.facebook.com/somepage/videos/1000000000000002/"
		watch = "https://www.facebook.com/watch/?v=1000000000000003"
	)
	// A link to a video's page goes to yt-dlp as it is and costs no request. Nor do the links that
	// only look like share links: yt-dlp has no extractor for them among the two, and says so at
	// once.
	for _, link := range []string{
		reel, "https://www.facebook.com/reel/1000000000000001", video, watch,
		"https://m.facebook.com/reel/1000000000000001/",
		"https://facebook.com/somepage/videos/1000000000000002/",
		"https://www.facebook.com/watch/?v=1000000000000003&mibextid=made-up",
		"https://www.facebook.com/somepage",
		"https://www.facebook.com/share/p/MadeUpCode1/",   // a shared post
		"https://www.facebook.com/share/r/MadeUpCode1/x/", // more path than a share link has
		"https://www.facebook.com/share/",
		"https://www.facebook.com/share/r/Made%2FUp/",
		"https://www.facebook.com/share/r/Made.Up/",
		"https://www.facebook.com/share/r/" + strings.Repeat("a", 65) + "/",
		"https://www.facebook.com/SHARE/r/MadeUpCode1/",
		"https://www.facebook.com:443/share/r/MadeUpCode1/",  // not a link the bot builds
		"https://user@www.facebook.com/share/r/MadeUpCode1/", // nor this
		"https://fb.watch/",
		"https://fb.watch/MadeUpCode1/more/",
		"https://fb.watch/Made.Up/",
		"https://fb.watch:443/MadeUpCode1/",
		// yt-dlp has an extractor that hands the u of such a link to any other: it never runs.
		"https://www.facebook.com/flx/warn/?u=https%3A%2F%2Fsite.example%2Fx",
		"https://www.facebook.com/flx/warn/%zz?u=https%3A%2F%2Fsite.example%2Fx", // one Go doesn't parse
		"https://m.facebook.com/flx/warn/?u=http%3A%2F%2F127.0.0.1%2Fx",
	} {
		r := &fakeRedirects{location: reel}
		extractors, target := askedVia(t, link, r)
		if len(r.asked) != 0 {
			t.Errorf("%s: asked %v for a redirect, want no request", link, r.addresses())
		}
		if extractors != facebookOnly || target != link {
			t.Errorf("yt-dlp was asked for %q with %q, want %q with %s", target, extractors, link, facebookOnly)
		}
	}
	if _, err := url.Parse("https://www.facebook.com/flx/warn/%zz?u=x"); err == nil {
		t.Error("Go parses the link that stands for one it doesn't: pick another")
	}

	// A share link is a redirect to the video's page. It's asked for once, at an address made of
	// its kind and code alone, and yt-dlp gets the page without what Facebook adds to follow people.
	tests := []struct {
		name, link string
		asks       string // the address asked for its redirect
		location   string // the answer's Location
		want       string // what yt-dlp is asked for
	}{
		{"a shared reel", shareLink, shareAsked,
			reel + "?rdid=made-up&share_url=https%3A%2F%2Fwww.facebook.com%2Fshare%2Fr%2FMadeUpCode1%2F", reel},
		{"a shared video", "https://www.facebook.com/share/v/MadeUp-_2/", "https://www.facebook.com/share/v/MadeUp-_2/",
			video + "?rdid=made-up", video},
		{"a share link of no kind", "https://www.facebook.com/share/MadeUpCode3/", "https://www.facebook.com/share/MadeUpCode3/",
			video + "?rdid=made-up#", video},
		{"without the last slash", "https://www.facebook.com/share/r/MadeUpCode1", shareAsked, reel, reel},
		{"with a query the rule kept", shareLink + "?mibextid=made-up&u=https%3A%2F%2Fsite.example#top", shareAsked, reel, reel},
		{"on the mobile site", "https://m.facebook.com/share/r/MadeUpCode1/", shareAsked, reel, reel},
		{"without www", "https://facebook.com/share/r/MadeUpCode1/", shareAsked, reel, reel},
		{"any case, http", "HTTP://WWW.Facebook.com/share/r/MadeUpCode1/", shareAsked, reel, reel},
		{"a code that reads like a kind", "https://www.facebook.com/share/v/", "https://www.facebook.com/share/v/", reel, reel},
		{"a redirect without a host", shareLink, shareAsked, "/reel/1000000000000001/?rdid=made-up", reel},
		{"a redirect to the mobile site", shareLink, shareAsked, "https://m.facebook.com/reel/1000000000000001/?rdid=made-up",
			"https://m.facebook.com/reel/1000000000000001/"},
		{"fb.watch to a watch page", "https://fb.watch/MadeUpCode4/", "https://fb.watch/MadeUpCode4/",
			watch + "&ref=sharing&extid=made-up", watch},
		{"fb.watch to a page's video", "https://fb.watch/MadeUpCode4", "https://fb.watch/MadeUpCode4/",
			video + "?extid=made-up", video},
		{"fb.watch with www and a query", "https://www.fb.watch/MadeUpCode4/?x=1", "https://fb.watch/MadeUpCode4/", video, video},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &fakeRedirects{location: tt.location}
			extractors, target := askedVia(t, tt.link, r)
			if want := []string{tt.asks}; !slices.Equal(r.addresses(), want) {
				t.Errorf("asked %v for a redirect, want one request, for %v", r.addresses(), want)
			}
			if extractors != facebookOnly || target != tt.want {
				t.Errorf("yt-dlp was asked for %q with %q, want %q with %s", target, extractors, tt.want, facebookOnly)
			}
		})
	}

	for _, host := range []string{"facebook.com", "www.facebook.com", "m.facebook.com", "fb.watch", "www.fb.watch"} {
		if s := siteFor(host); s.extractors != facebookOnly || s.redirect == nil || s.rewrite != nil || s.noPairing {
			t.Errorf("siteFor(%q) = %+v, want a Facebook row", host, s)
		}
	}
	for _, host := range []string{"notfacebook.com", "facebook.com.site.example", "facebook.co", "xfb.watch", "fb.watch.site.example", "watch"} {
		if s := siteFor(host); s.extractors != "default,-generic" || s.redirect != nil {
			t.Errorf("siteFor(%q) = %+v, want the default row", host, s)
		}
	}
}

func TestRedirectAskedOnceNotFollowed(t *testing.T) {
	// The answer leads to another share link: whatever it leads to, nothing more is asked.
	r := &fakeRedirects{location: "https://www.facebook.com/share/v/MadeUpCode2/?rdid=made-up"}
	extractors, target := askedVia(t, shareLink, r)
	if want := []string{shareAsked}; !slices.Equal(r.addresses(), want) {
		t.Fatalf("asked %v for a redirect, want one request, for %v", r.addresses(), want)
	}
	if target != "https://www.facebook.com/share/v/MadeUpCode2/" || extractors != facebookOnly {
		t.Errorf("yt-dlp was asked for %q with %q, want where the one redirect led", target, extractors)
	}
	req := r.asked[0]
	if req.Method != http.MethodGet || len(req.Header) != 0 || req.Body != nil {
		t.Errorf("the request was %s with the headers %v, want a bare GET: no cookies, and Go's own User-Agent", req.Method, req.Header)
	}
	if deadline, ok := req.Context().Deadline(); !ok || time.Until(deadline) > redirectTimeout {
		t.Errorf("the request may take until %v, want %v at most", deadline, redirectTimeout)
	}
	if b := r.bodies[0]; b.reads != 0 || b.closes != 1 {
		t.Errorf("the answer's body was read %d times and closed %d times, want it closed unread", b.reads, b.closes)
	}

	// The fetcher's own transport against a server here: one request, the Location as it came.
	var mu sync.Mutex
	var seen []*http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r)
		mu.Unlock()
		switch r.URL.Path {
		case "/a":
			w.Header().Set("Location", "/b?rdid=made-up")
			w.WriteHeader(http.StatusFound)
		case "/half", "/big":
			filler := maxRedirectHeader / 2
			if r.URL.Path == "/big" {
				filler = 2 * maxRedirectHeader
			}
			w.Header().Set("X-Filler", strings.Repeat("x", filler))
			w.Header().Set("Location", "/b")
			w.WriteHeader(http.StatusFound)
		}
		w.Write([]byte("a page"))
	}))
	defer srv.Close()
	f := New(Tools{})
	loc, err := f.location(context.Background(), srv.URL+"/a")
	if err != nil || loc != "/b?rdid=made-up" {
		t.Errorf("location = %q, %v; want the answer's Location as it came", loc, err)
	}
	mu.Lock()
	if len(seen) != 1 || seen[0].URL.Path != "/a" {
		t.Errorf("%d requests reached the server, want the one for /a: the redirect isn't followed", len(seen))
	} else if h := seen[0].Header; h.Get("Cookie") != "" || !strings.HasPrefix(h.Get("User-Agent"), "Go-http-client/") {
		t.Errorf("the request came with %v, want no cookie and Go's own User-Agent", h)
	}
	mu.Unlock()
	// An answer with more header than any redirect needs isn't read to its end.
	if loc, err := f.location(context.Background(), srv.URL+"/half"); err != nil || loc != "/b" {
		t.Errorf("location = %q, %v for an answer with %d bytes of header, want it read", loc, err, maxRedirectHeader/2)
	}
	if loc, err := f.location(context.Background(), srv.URL+"/big"); err == nil {
		t.Errorf("location = %q for an answer with %d bytes of header, want it refused", loc, 2*maxRedirectHeader)
	}

	// Only a redirect with a Location counts.
	for _, tt := range []struct {
		status   int
		location string
		ok       bool
	}{
		{301, "/x", true}, {302, "/x", true}, {303, "/x", true}, {307, "/x", true}, {308, "/x", true},
		{200, "/x", false}, {201, "/x", false}, {300, "/x", false}, {304, "/x", false}, {404, "/x", false},
		{200, "", false}, {302, "", false}, // what a dead code gets: a page
	} {
		f := New(Tools{})
		r := &fakeRedirects{status: tt.status, location: tt.location}
		f.redirects = r
		loc, err := f.location(context.Background(), shareAsked)
		if tt.ok && (err != nil || loc != tt.location) || !tt.ok && (err == nil || loc != "") {
			t.Errorf("location for a %d with Location %q = %q, %v; want ok %v", tt.status, tt.location, loc, err, tt.ok)
		}
		if len(r.asked) != 1 || r.bodies[0].reads != 0 || r.bodies[0].closes != 1 {
			t.Errorf("a %d: %d requests, want one, its body closed unread", tt.status, len(r.asked))
		}
	}

	// A fetch that's cancelled, or out of time, still says so.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	f.redirects = roundTripper(func(r *http.Request) (*http.Response, error) { return nil, r.Context().Err() })
	if _, err := f.location(ctx, shareAsked); !errors.Is(err, context.Canceled) {
		t.Errorf("location once cancelled = %v, want the cancellation", err)
	}
	ctx, cancel = context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()
	f.redirects = roundTripper(func(r *http.Request) (*http.Response, error) {
		<-r.Context().Done()
		return nil, errors.New("the request was dropped")
	})
	if _, err := f.location(ctx, shareAsked); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("location out of time = %v, want the deadline", err)
	}
}

func TestRedirectTargetRefused(t *testing.T) {
	tests := []struct {
		name     string
		status   int // 0: 302
		location string
	}{
		{"http", 0, "http://www.facebook.com/reel/1000000000000001/"},
		{"another site", 0, "https://evil.example/reel/1000000000000001/"},
		{"a site that starts like it", 0, "https://facebook.com.evil.example/reel/1"},
		{"a site that ends like it", 0, "https://evilfacebook.com/reel/1"},
		{"userinfo", 0, "https://user:pw@www.facebook.com/reel/1"},
		{"userinfo that reads like the site", 0, "https://www.facebook.com@evil.example/reel/1"},
		{"a port", 0, "https://www.facebook.com:8443/reel/1"},
		{"the port https has anyway", 0, "https://www.facebook.com:443/reel/1"},
		{"another site, no scheme", 0, "//evil.example/x"},
		{"a ; in the host", 0, "https://evil.example;.facebook.com/x"},
		{"a , in the host", 0, "https://evil.example,.facebook.com/x"},
		{"a <x> in the host", 0, "https://evil.example<x>.facebook.com/x"},
		{"an ideographic full stop in the host", 0, "https://evil.example\u3002.facebook.com/x"},
		{"the same, escaped", 0, "https://evil.example%E3%80%82.facebook.com/x"},
		{"a host with a dot at its end", 0, "https://www.facebook.com./reel/1"},
		{"a host that's a number", 0, "https://127.0.0.1/reel/1"},
		{"no host", 0, "https:///reel/1"},
		{"no host or slashes", 0, "https:reel/1"},
		{"another scheme", 0, "ftp://www.facebook.com/reel/1"},
		{"a script", 0, "javascript:alert(1)"},
		{"an address that doesn't parse", 0, "https://www.facebook.com /reel/1"},
		{"an escape that doesn't parse", 0, "https://www.facebook.com/reel/%zz"},
		{"a page without a Location", http.StatusOK, ""},
		{"a redirect without a Location", 0, ""},
		{"a page with a Location", http.StatusOK, "https://www.facebook.com/reel/1000000000000001/"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got, ok := redirectTarget(shareAsked, tt.location); tt.location != "" && tt.status == 0 && ok {
				t.Errorf("redirectTarget = %q, want it refused", got)
			}
			// Through Fetch: an error, and yt-dlp never hears of it.
			tools := &fakeTools{info: `{"id":"x"}`}
			f := newTestFetcher(t, tools, true)
			r := &fakeRedirects{status: tt.status, location: tt.location}
			f.redirects = r
			_, err := f.Fetch(context.Background(), shareLink, 20<<20)
			if err == nil || !strings.HasPrefix(err.Error(), "share link: ") {
				t.Errorf("Fetch() = %v, want the share link refused", err)
			}
			if len(r.asked) != 1 || len(tools.commands) != 0 {
				t.Errorf("%d requests and the commands %q, want one request and no command", len(r.asked), tools.commands)
			}
		})
	}

	// Why the host is matched whole: Go parses these, and they end in .facebook.com.
	for _, location := range []string{"https://evil.example;.facebook.com/x", "https://evil.example,.facebook.com/x", "https://evil.example<x>.facebook.com/x"} {
		if u, err := url.Parse(location); err != nil || !strings.HasSuffix(u.Hostname(), ".facebook.com") {
			t.Errorf("Go no longer parses %q into a host under facebook.com (%v): pick another", location, err)
		}
	}
	// A relative Location stays on the host that was asked, and fb.watch isn't Facebook.
	if got, ok := redirectTarget("https://fb.watch/MadeUpCode4/", "/reel/1000000000000001/"); ok {
		t.Errorf("redirectTarget = %q for a redirect within fb.watch, want it refused", got)
	}
	// Go takes a colon without a port. If it passes, it isn't sent on.
	if got, ok := redirectTarget(shareAsked, "https://www.facebook.com:/reel/1"); ok && got != "https://www.facebook.com/reel/1" {
		t.Errorf("redirectTarget = %q, want the address built again without the colon", got)
	}
}

func TestRedirectTargetDropsTracking(t *testing.T) {
	tests := []struct {
		name, location, want string
	}{
		{"a reel", "https://www.facebook.com/reel/1000000000000001/?rdid=made-up&share_url=https%3A%2F%2Fwww.facebook.com%2Fshare%2Fr%2FMadeUpCode1%2F",
			"https://www.facebook.com/reel/1000000000000001/"},
		{"a page's video", "https://www.facebook.com/somepage/videos/1000000000000002/?rdid=made-up#top",
			"https://www.facebook.com/somepage/videos/1000000000000002/"},
		{"a watch page keeps the video's id", "https://www.facebook.com/watch/?v=1000000000000003&ref=sharing&extid=made-up",
			"https://www.facebook.com/watch/?v=1000000000000003"},
		{"the id anywhere in the query", "https://www.facebook.com/watch?ref=sharing&v=1000000000000003&extid=made-up",
			"https://www.facebook.com/watch?v=1000000000000003"},
		{"an id that isn't a number", "https://www.facebook.com/watch/?v=1000000000000003%26u%3Dx&ref=sharing", "https://www.facebook.com/watch/"},
		{"an id too long to be one", "https://www.facebook.com/watch/?v=" + strings.Repeat("1", 33), "https://www.facebook.com/watch/"},
		{"a watch page without an id", "https://www.facebook.com/watch/?ref=sharing", "https://www.facebook.com/watch/"},
		{"a v on another page", "https://www.facebook.com/reel/1000000000000001/?v=1000000000000003", "https://www.facebook.com/reel/1000000000000001/"},
		{"a v on a page under /watch", "https://www.facebook.com/watch/live/?v=1000000000000003", "https://www.facebook.com/watch/live/"},
		{"no host", "/reel/1000000000000001/?rdid=made-up", "https://www.facebook.com/reel/1000000000000001/"},
		{"no host or path", "?rdid=made-up", shareAsked},
		{"dots in the path", "/share/../reel/1000000000000001/?rdid=made-up", "https://www.facebook.com/reel/1000000000000001/"},
		{"another host of the site", "https://m.facebook.com/reel/1000000000000001/?rdid=made-up", "https://m.facebook.com/reel/1000000000000001/"},
		{"the site itself", "https://facebook.com/reel/1000000000000001/?rdid=made-up", "https://facebook.com/reel/1000000000000001/"},
		{"capitals", "HTTPS://WWW.FACEBOOK.COM/reel/1000000000000001/?rdid=made-up", "https://www.facebook.com/reel/1000000000000001/"},
		{"a query hidden in the path", "https://www.facebook.com/reel/1000000000000001%3Frdid=made-up%23x", "https://www.facebook.com/reel/1000000000000001%3Frdid=made-up%23x"},
		{"a space in the path", "https://www.facebook.com/some%20page/videos/1000000000000002/", "https://www.facebook.com/some%20page/videos/1000000000000002/"},
		{"a login page", "https://www.facebook.com/login/?next=https%3A%2F%2Fwww.facebook.com%2Fshare%2Fr%2FMadeUpCode1%2F", "https://www.facebook.com/login/"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := redirectTarget(shareAsked, tt.location)
			if !ok || got != tt.want {
				t.Errorf("redirectTarget(%q) = %q, %v; want %q", tt.location, got, ok, tt.want)
			}
		})
	}
}
