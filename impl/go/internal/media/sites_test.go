package media

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"strings"
	"testing"
)

// asked fetches link with a yt-dlp that fails, and returns what yt-dlp was asked: the extractors
// it may use and the address.
func asked(t *testing.T, link string) (extractors, target string) {
	t.Helper()
	tools := &fakeTools{ytErr: errors.New("yt-dlp: exit status 1: ERROR: no")}
	f := newTestFetcher(t, tools, true)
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
