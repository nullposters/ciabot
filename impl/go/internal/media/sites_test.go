package media

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// askedVia fetches link, whose redirect r answers, with a yt-dlp that fails, and returns what yt-dlp
// was asked: the extractors it may use and the address. With r nil, a request for a redirect fails the
// test.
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
		t.Fatalf("yt-dlp ran %d times for %s", len(yt), link)
	}
	c := yt[0]
	i := slices.Index(c, "--use-extractors")
	if i < 0 || c[len(c)-2] != "--" {
		t.Fatalf("yt-dlp ran as %q, want --use-extractors, and the page last, after --", c)
	}
	return c[i+1], c[len(c)-1]
}

// refused fails the test if Fetch gives link to yt-dlp. With r nil, no request may go out either.
func refused(t *testing.T, link string, r *fakeRedirects) {
	t.Helper()
	tools := &fakeTools{info: `{"id":"x"}`}
	f := newTestFetcher(t, tools, true)
	f.http = nil // any request would panic
	if r != nil {
		f.redirects = r
	}
	if _, err := f.Fetch(context.Background(), link, 20<<20); err == nil || len(tools.commands) != 0 {
		t.Errorf("Fetch(%s) = %v and ran %q, want it refused before yt-dlp runs", link, err, tools.commands)
	}
}

// facebookOnly is the --use-extractors value for a Facebook link.
const facebookOnly = "facebook,facebook:reel"

// facebookSite is Facebook's row.
var facebookSite, _ = siteFor("facebook.com")

// shareLink is a Facebook share link, the way the bot gets it from a rule, and shareAsked the
// address asked for its redirect.
const (
	shareLink  = "https://www.facebook.com/share/r/MadeUpCode1/"
	shareAsked = shareLink
)

func TestPageAddresses(t *testing.T) {
	// yt-dlp gets an address made of the ids in a link, with the one site's extractors.
	const (
		reel    = "https://www.instagram.com/reel/AbC_1-x/"
		tiktok  = "https://www.tiktok.com/@someone/video/7000000000000000001"
		unnamed = "https://www.tiktok.com/@/video/7000000000000000001"
		fbReel  = "https://www.facebook.com/reel/1000000000000001/"
		fbVideo = "https://www.facebook.com/somepage/videos/1000000000000002/"
		watch   = "https://www.facebook.com/watch/?v=1000000000000003"
		reddit  = "https://www.reddit.com/r/some_sub/comments/1abc2d/"
	)
	for _, tt := range []struct{ link, extractors, want string }{
		{reel, "Instagram", reel},
		{"https://instagram.com/reels/AbC_1-x", "Instagram", reel},
		{"https://www.instagram.com/some.one/reel/AbC_1-x/", "Instagram", reel},
		{"https://m.instagram.com/p/AbC_1-x/?img_index=2", "Instagram", "https://www.instagram.com/p/AbC_1-x/"},
		{"https://www.instagram.com/tv/AbC_1-x/", "Instagram", "https://www.instagram.com/tv/AbC_1-x/"},
		{reel + "c/1000000000000009/", "Instagram", reel},
		{"https://www.instagram.com/p/AbC_1-x/embed/captioned/", "Instagram", "https://www.instagram.com/p/AbC_1-x/"},
		{tiktok, "TikTok", tiktok},
		{"HTTP://TikTok.com/@someone/video/7000000000000000001", "TikTok", tiktok},
		{"https://m.tiktok.com/@someone/video/7000000000000000001/?lang=en#top", "TikTok", tiktok},
		{"https://m.tiktok.com/v/7000000000000000001.html?lang=en", "TikTok", unnamed},
		{"https://www.tiktok.com/embed/v2/7000000000000000001", "TikTok", unnamed},
		{"https://www.tiktok.com/share/video/7000000000000000001/", "TikTok", unnamed},
		{fbReel, facebookOnly, fbReel},
		{"https://m.facebook.com/reel/1000000000000001", facebookOnly, fbReel},
		{fbVideo, facebookOnly, fbVideo},
		{"https://facebook.com/somepage/videos/a-title/1000000000000002/", facebookOnly, fbVideo},
		{"https://www.facebook.com/caf%C3%A9/videos/1000000000000002/", facebookOnly, "https://www.facebook.com/caf%C3%A9/videos/1000000000000002/"},
		{"https://www.facebook.com/somepage/posts/pfbid0MadeUp", facebookOnly, "https://www.facebook.com/somepage/posts/pfbid0MadeUp/"},
		{"https://www.facebook.com/groups/some.group/permalink/1000000000000004/", facebookOnly, "https://www.facebook.com/groups/some.group/permalink/1000000000000004/"},
		{"https://www.facebook.com/groups/12/posts/d41d8cd9/1000000000000004/", facebookOnly, "https://www.facebook.com/groups/12/posts/1000000000000004/"},
		{watch + "&mibextid=made-up", facebookOnly, watch},
		{"https://www.facebook.com/watch?ref=x&v=1000000000000003", facebookOnly, watch},
		{"https://m.facebook.com/story.php?story_fbid=pfbid0MadeUp&id=12&x=1", facebookOnly, "https://www.facebook.com/permalink.php?story_fbid=pfbid0MadeUp&id=12"},
		{"https://www.facebook.com/watch/live/?v=1000000000000003", facebookOnly, watch},
		{"https://www.reddit.com/r/some_sub/comments/1abc2d/a_title/", "Reddit", reddit},
		{"https://old.reddit.com/r/some_sub/comments/1abc2d", "Reddit", reddit},
		{"https://reddit.com/comments/1abc2d/", "Reddit", "https://www.reddit.com/comments/1abc2d/"},
		{"https://twitter.com/someone/status/1000000000000000005", "twitter", "https://x.com/i/status/1000000000000000005/video/1"},
		{"https://x.com/i/web/status/1000000000000000005?s=20", "twitter", "https://x.com/i/status/1000000000000000005/video/1"},
		{"https://mobile.x.com/someone/status/1000000000000000005/video/2", "twitter", "https://x.com/i/status/1000000000000000005/video/2"},
	} {
		if extractors, target := askedVia(t, tt.link, nil); extractors != tt.extractors || target != tt.want {
			t.Errorf("%s: yt-dlp was asked for %q with %q, want %q with %q", tt.link, target, extractors, tt.want, tt.extractors)
		}
		if !Covers(tt.link) {
			t.Errorf("Covers(%s) = false", tt.link)
		}
	}
}

func TestLinksThatArentVideos(t *testing.T) {
	// These cost nothing: no request, and no yt-dlp.
	for _, link := range []string{
		"", "https://", "https:///reel/x", "www.instagram.com/reel/x/", "ftp://www.instagram.com/reel/x/",
		"https://www.instagram.com/someone/", "https://www.instagram.com/stories/someone/1/", "https://www.instagram.com/reels/audio/1/",
		"https://www.instagram.com/reel/a%2Fb/", "https://www.instagram.com/share/reel/x/", "https://www.instagram.com/share/p/x/", "https://www.instagram.com/reel/" + strings.Repeat("a", 65),
		"https://www.instagram.com:443/reel/x/", "https://user@www.instagram.com/reel/x/", "https://www.instagram.com./reel/x/",
		// Not a video: a profile link would upload the newest one, and a live one never ends.
		"https://www.tiktok.com/@someone", "https://www.tiktok.com/@someone/live", "https://www.tiktok.com/@someone/photo/7000000000000000001",
		"https://live.tiktok.com/x", "https://www.tiktok.com/x", "https://m.tiktok.com/v/abc.html", "https://vm.tiktok.com/t/ZSmadeUp1/", "https://vm.tiktok.com/a/b/",
		"https://www.facebook.com/somepage", "https://www.facebook.com/share/p/MadeUpCode1/", "https://www.facebook.com/share/r/MadeUpCode1/x/",
		"https://www.facebook.com/share/", "https://www.facebook.com/share/r/Made%2FUp/", "https://www.facebook.com/share/r/" + strings.Repeat("a", 65) + "/",
		"https://www.facebook.com/permalink.php?story_fbid=1", "https://www.facebook.com/story.php?story_fbid=1%26u%3Dx&id=2",
		"https://www.facebook.com/watch/", "https://www.facebook.com/watch/?v=1%26u%3Dx", "https://www.facebook.com/watch/?v=" + strings.Repeat("1", 33),
		"https://www.facebook.com/flx/warn/?u=https%3A%2F%2Fsite.example%2Freel%2F1", "https://www.facebook.com/plugins/video.php?href=https%3A%2F%2Fsite.example",
		"https://www.facebook.com:443/share/r/MadeUpCode1/", "https://user@www.facebook.com/share/r/MadeUpCode1/",
		"https://fb.watch/", "https://fb.watch/MadeUpCode1/more/", "https://fb.watch/reel/1/",
		"https://www.reddit.com/r/some_sub/", "https://www.reddit.com/r/a%2Fb/comments/1abc2d/", "https://www.reddit.com/r/some_sub/s/MadeUp/",
		"https://x.com/someone", "https://x.com/i/broadcasts/1abc", "https://x.com/i/events/1", "https://twitter.com/i/cards/tfw/v1/1", "https://x.com/i/spaces/1AbCdEfGhIjKl",
		// Sites that aren't covered.
		"https://bsky.app/profile/someone.example/post/3abc", "https://site.example/reel/x/", "https://video.site.example/v/1",
		"https://notinstagram.com/reel/x/", "https://instagram.com.site.example/reel/x/", "https://site.example/https://www.instagram.com/reel/x/",
		"https://xfb.watch/MadeUpCode1/",
	} {
		refused(t, link, nil)
		if Covers(link) {
			t.Errorf("Covers(%s) = true", link)
		}
	}
}

func TestSitesNameTheirExtractors(t *testing.T) {
	// The full name of each extractor a site may use. Before one is added, its source has to be read:
	// see sites.
	known := []string{"Instagram", "TikTok", "facebook", "facebook:reel", "Reddit", "twitter"}
	for _, s := range sites {
		for _, name := range strings.Split(s.extractors, ",") {
			if !slices.Contains(known, name) {
				t.Errorf("%s uses the extractor %q", s.domain, name)
			}
		}
		if s.page == nil && s.short == nil {
			t.Errorf("%s has no links", s.domain)
		}
	}
	// A post on X can hold more than its video: only the video is read.
	tools := &fakeTools{ytErr: errors.New("no")}
	_, _ = newTestFetcher(t, tools, true).Fetch(context.Background(), "https://x.com/someone/status/1", 20<<20)
	if yt := tools.ran("yt-dlp"); len(yt) != 1 || !slices.Contains(yt[0], "--no-playlist") {
		t.Errorf("yt-dlp ran as %q for a post on X, want --no-playlist", yt)
	}
}

func TestShortLinks(t *testing.T) {
	// A short link is a redirect to the video's page. It's asked for once, at an address made of its
	// kind and code alone, and yt-dlp gets the page without what the site adds to follow people.
	const (
		reel   = "https://www.facebook.com/reel/1000000000000001/"
		video  = "https://www.facebook.com/somepage/videos/1000000000000002/"
		watch  = "https://www.facebook.com/watch/?v=1000000000000003"
		tiktok = "https://www.tiktok.com/@someone/video/7000000000000000001"
	)
	for _, tt := range []struct {
		name, link string
		asks       string // the address asked for its redirect
		location   string // the answer's Location
		want       string // what yt-dlp is asked for
	}{
		{"a shared reel", shareLink, shareAsked,
			reel + "?rdid=made-up&share_url=https%3A%2F%2Fwww.facebook.com%2Fshare%2Fr%2FMadeUpCode1%2F", reel},
		{"a shared video", "https://www.facebook.com/share/v/MadeUp-_2/", "https://www.facebook.com/share/v/MadeUp-_2/", video + "?rdid=made-up", video},
		{"a share link of no kind", "https://www.facebook.com/share/MadeUpCode3/", "https://www.facebook.com/share/MadeUpCode3/", video + "?rdid=made-up#", video},
		{"without the last slash", "https://www.facebook.com/share/r/MadeUpCode1", shareAsked, reel, reel},
		{"with a query the rule kept", shareLink + "?mibextid=made-up&u=https%3A%2F%2Fsite.example#top", shareAsked, reel, reel},
		{"on the mobile site", "https://m.facebook.com/share/r/MadeUpCode1/", shareAsked, reel, reel},
		{"any case, http", "HTTP://WWW.Facebook.com/share/r/MadeUpCode1/", shareAsked, reel, reel},
		{"a code that reads like a kind", "https://www.facebook.com/share/v/", "https://www.facebook.com/share/v/", reel, reel},
		{"a redirect without a host", shareLink, shareAsked, "/reel/1000000000000001/?rdid=made-up", reel},
		{"dots in the path", shareLink, shareAsked, "/share/../reel/1000000000000001/?rdid=made-up", reel},
		{"a redirect to the mobile site", shareLink, shareAsked, "https://m.facebook.com/reel/1000000000000001/?rdid=made-up", reel},
		{"fb.watch to a watch page", "https://fb.watch/MadeUpCode4/", "https://fb.watch/MadeUpCode4/", "https://www.facebook.com/watch?ref=sharing&v=1000000000000003&extid=made-up", watch},
		{"fb.watch with www and a query", "https://www.fb.watch/MadeUpCode4?x=1", "https://fb.watch/MadeUpCode4/", video + "?extid=made-up", video},
		{"a vm short link", "https://vm.tiktok.com/ZSmadeUp1", "https://vm.tiktok.com/ZSmadeUp1/", tiktok + "?_r=1", tiktok},
		{"a vt short link", "https://vt.tiktok.com/ZSmadeUp1/", "https://vt.tiktok.com/ZSmadeUp1/", "https://m.tiktok.com/v/7000000000000000001.html?_r=1", "https://www.tiktok.com/@/video/7000000000000000001"},
		{"a /t/ short link without www", "https://tiktok.com/t/ZSmadeUp1/", "https://www.tiktok.com/t/ZSmadeUp1/", tiktok, tiktok},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := &fakeRedirects{location: tt.location}
			_, target := askedVia(t, tt.link, r)
			if want := []string{tt.asks}; !slices.Equal(r.addresses(), want) {
				t.Errorf("asked %v for a redirect, want one request, for %v", r.addresses(), want)
			}
			if target != tt.want {
				t.Errorf("yt-dlp was asked for %q, want %q", target, tt.want)
			}
			if !Covers(tt.link) {
				t.Errorf("Covers(%s) = false", tt.link)
			}
		})
	}
	// A dead code leads to the site's front page.
	refused(t, "https://vm.tiktok.com/ZSmadeUp1/", &fakeRedirects{location: "https://www.tiktok.com/?_r=1"})
}

func TestRedirectAskedOnceNotFollowed(t *testing.T) {
	// The answer leads to another share link: whatever it leads to, nothing more is asked.
	r := &fakeRedirects{location: "https://www.facebook.com/share/v/MadeUpCode2/?rdid=made-up"}
	refused(t, shareLink, r)
	if want := []string{shareAsked}; !slices.Equal(r.addresses(), want) {
		t.Fatalf("asked %v for a redirect, want one request, for %v", r.addresses(), want)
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
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	f := localFetcher()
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
		f := localFetcher()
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
		{"another site that's covered", 0, "https://www.instagram.com/reel/MadeUp/"},
		{"the site's front page", 0, "https://www.facebook.com/watch/"},
		{"a login page", 0, "https://www.facebook.com/login/?next=https%3A%2F%2Fwww.facebook.com%2Freel%2F1%2F"},
		{"a page that leads on", 0, "https://www.facebook.com/flx/warn/?u=https%3A%2F%2Fsite.example%2Freel%2F1"},
		{"a page without a Location", http.StatusOK, ""},
		{"a redirect without a Location", 0, ""},
		{"a page with a Location", http.StatusOK, "https://www.facebook.com/reel/1000000000000001/"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got, ok := redirectTarget(shareAsked, tt.location, facebookSite); tt.location != "" && tt.status == 0 && ok {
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

	// A relative Location stays on the host that was asked, and fb.watch isn't Facebook.
	if got, ok := redirectTarget("https://fb.watch/MadeUpCode4/", "/reel/1000000000000001/", facebookSite); ok {
		t.Errorf("redirectTarget = %q for a redirect within fb.watch, want it refused", got)
	}
}

func TestTwitterVideoAfterPhotos(t *testing.T) {
	srv := newServer(t, map[string][]byte{"/prog.mp4": mp4("avc1")})
	const page = "https://x.com/i/status/1000000000000000005/video/"
	tests := []struct {
		name, link string
		kinds      string // of the post's attachments: p a photo, v a video
		want       string // the numbers asked for
		ok         bool
	}{
		{"a video first", "https://x.com/a/status/1000000000000000005", "vv", "1", true},
		{"after photos", "https://x.com/a/status/1000000000000000005", "ppv", "123", true},
		{"last", "https://x.com/a/status/1000000000000000005", "pppv", "1234", true},
		{"from the photo the link names", "https://x.com/a/status/1000000000000000005/photo/2", "vppv", "234", true},
		{"no video", "https://x.com/a/status/1000000000000000005", "pp", "123", false},
		{"four photos", "https://x.com/a/status/1000000000000000005", "pppp", "1234", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			asked := ""
			tools := &fakeTools{ytFn: func(args []string) (string, error) {
				number, ok := strings.CutPrefix(args[len(args)-1], page)
				if !ok || !slices.Contains(args, "--no-playlist") {
					t.Errorf("yt-dlp ran with %q", args)
				}
				asked += number
				n := int(number[0] - '0')
				switch {
				case n > len(tt.kinds):
					return "", fmt.Errorf("yt-dlp: exit status 1: ERROR: [twitter] 1: Video #%d is unavailable", n)
				case tt.kinds[n-1] == 'p':
					return "", fmt.Errorf("yt-dlp: exit status 1: ERROR: [twitter] 1: Media #%d is not a video", n)
				}
				return infoJSON(srv.URL, true), nil
			}}
			v, err := newTestFetcher(t, tools, true).Fetch(context.Background(), tt.link, 20<<20)
			if (err == nil) != tt.ok || (v != nil) != tt.ok || asked != tt.want {
				t.Errorf("Fetch() = %v, %v after asking for %s; want a video: %v, after %s", v, err, asked, tt.ok, tt.want)
			}
		})
	}
}
