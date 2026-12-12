package media

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/nullposters/ciabot/impl/go/internal/config"
)

func str(s string) *string { return &s }

// server serves files by path, and records the headers and the paths it got.
type server struct {
	*httptest.Server
	mu      sync.Mutex
	files   map[string][]byte
	headers []http.Header
	paths   []string
}

func newServer(t *testing.T, files map[string][]byte) *server {
	s := &server{files: files}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.headers = append(s.headers, r.Header.Clone())
		s.paths = append(s.paths, r.URL.Path)
		s.mu.Unlock()
		data, ok := s.files[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("chunked") == "" {
			w.Header().Set("Content-Length", fmt.Sprint(len(data)))
		} else {
			w.(http.Flusher).Flush() // no Content-Length: the body is chunked
		}
		w.Write(data)
	}))
	t.Cleanup(s.Close)
	return s
}

// fakeTools records commands and answers yt-dlp with info (or ytErr), ffprobe with secs, and ffmpeg
// by writing remuxed to its output file.
type fakeTools struct {
	info    string
	ytErr   error
	secs    string
	remuxed []byte
	ffErr   error
	// probe, when set, answers ffprobe in place of secs: a source and the file made from it can
	// differ.
	probe func(args []string) string
	// probeFn, when set, is ffprobe: it can wait for ctx to end, or fail.
	probeFn func(ctx context.Context, args []string) (string, error)
	// ffmpegFn, when set, is ffmpeg: it can wait for ctx to end, fail, or write its output (the last
	// of args) itself.
	ffmpegFn func(ctx context.Context, args []string) error
	commands [][]string
}

func (f *fakeTools) run(ctx context.Context, name string, args ...string) ([]byte, error) {
	f.commands = append(f.commands, append([]string{name}, args...))
	switch name {
	case "yt-dlp":
		if f.ytErr != nil {
			return nil, f.ytErr
		}
		return []byte(f.info), nil
	case "ffprobe":
		if f.probeFn != nil {
			out, err := f.probeFn(ctx, args)
			return []byte(out), err
		}
		if f.probe != nil {
			return []byte(f.probe(args)), nil
		}
		return []byte(f.secs), nil
	case "ffmpeg":
		if f.ffmpegFn != nil {
			return nil, f.ffmpegFn(ctx, args)
		}
		if f.ffErr != nil {
			return nil, f.ffErr
		}
		return nil, os.WriteFile(args[len(args)-1], f.remuxed, 0o600)
	}
	return nil, fmt.Errorf("unexpected command %s", name)
}

func (f *fakeTools) ran(name string) [][]string {
	var out [][]string
	for _, c := range f.commands {
		if c[0] == name {
			out = append(out, c)
		}
	}
	return out
}

func newTestFetcher(t *testing.T, tools *fakeTools, ffmpeg bool) *Fetcher {
	t.Helper()
	tt := Tools{YtDlp: "yt-dlp"}
	if ffmpeg {
		tt.FFmpeg, tt.FFprobe = "ffmpeg", "ffprobe"
	}
	f := New(tt)
	f.run = tools.run
	f.TempDir = t.TempDir()
	// No test asks a real site where a link leads: one that expects the request puts a
	// fakeRedirects here.
	f.redirects = roundTripper(func(r *http.Request) (*http.Response, error) {
		t.Errorf("a request for a redirect went out, to %s", r.URL)
		return nil, errors.New("no network in tests")
	})
	return f
}

// fakeRedirects answers the requests for where a share link leads, and records them.
type fakeRedirects struct {
	status   int    // 0: 302
	location string // the answer's Location; "": none
	err      error  // the request fails
	asked    []*http.Request
	bodies   []*unreadBody
}

func (r *fakeRedirects) RoundTrip(req *http.Request) (*http.Response, error) {
	r.asked = append(r.asked, req)
	if r.err != nil {
		return nil, r.err
	}
	body := &unreadBody{}
	r.bodies = append(r.bodies, body)
	resp := &http.Response{StatusCode: r.status, Header: http.Header{}, Body: body, Request: req}
	if resp.StatusCode == 0 {
		resp.StatusCode = http.StatusFound
	}
	if r.location != "" {
		resp.Header.Set("Location", r.location)
	}
	return resp, nil
}

// addresses are the addresses asked for.
func (r *fakeRedirects) addresses() []string {
	out := make([]string, len(r.asked))
	for i, req := range r.asked {
		out[i] = req.URL.String()
	}
	return out
}

// unreadBody is an answer's body that counts what's done with it.
type unreadBody struct{ reads, closes int }

func (b *unreadBody) Read([]byte) (int, error) { b.reads++; return 0, io.EOF }
func (b *unreadBody) Close() error             { b.closes++; return nil }

// infoJSON is yt-dlp's answer for a post the way Instagram's comes: progressive files with no
// video codec and acodec "none", then the DASH video ladder and an audio track.
func infoJSON(base string, withAudio bool) string {
	hdr := map[string]string{"User-Agent": "ua", "Referer": "https://www.instagram.com/"}
	fs := []map[string]any{
		{"format_id": "0", "url": base + "/prog.mp4", "protocol": "https", "acodec": "none", "http_headers": hdr},
		{"format_id": "1", "url": base + "/prog.mp4", "protocol": "https", "acodec": "none", "http_headers": hdr},
		{"format_id": "dash-lo", "url": base + "/lo.mp4", "protocol": "https", "vcodec": "avc1", "acodec": "none", "width": 472, "height": 840, "tbr": 100.0, "http_headers": hdr},
		{"format_id": "dash-mid", "url": base + "/mid.mp4", "protocol": "https", "vcodec": "avc1", "acodec": "none", "width": 720, "height": 1280, "tbr": 1000.0, "http_headers": hdr},
		{"format_id": "dash-hi", "url": base + "/hi.mp4", "protocol": "https", "vcodec": "avc1", "acodec": "none", "width": 720, "height": 1280, "tbr": 3000.0, "http_headers": hdr},
	}
	if withAudio {
		fs = append(fs, map[string]any{"format_id": "dash-a", "url": base + "/a.mp4", "protocol": "https", "vcodec": "none", "acodec": "mp4a", "tbr": 128.0, "http_headers": hdr})
	}
	b, _ := json.Marshal(map[string]any{"id": "AbC_1-x", "formats": fs})
	return string(b)
}

func TestFetchProgressive(t *testing.T) {
	srv := newServer(t, map[string][]byte{"/prog.mp4": []byte("the whole video")})
	tools := &fakeTools{info: infoJSON(srv.URL, true)}
	f := newTestFetcher(t, tools, true)

	v, err := f.Fetch(context.Background(), "https://www.instagram.com/reel/AbC_1-x/", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if string(v.Data) != "the whole video" || v.Name != "AbC_1-x.mp4" || v.How != "progressive" {
		t.Errorf("video = %+v", v)
	}
	if h := srv.headers[0]; h.Get("User-Agent") != "ua" || h.Get("Referer") != "https://www.instagram.com/" {
		t.Errorf("yt-dlp's headers weren't sent: %v", h)
	}
	yt := tools.ran("yt-dlp")
	if len(yt) != 1 || yt[0][len(yt[0])-2] != "--" || yt[0][len(yt[0])-1] != "https://www.instagram.com/reel/AbC_1-x/" {
		t.Errorf("yt-dlp ran as %q, want the link last, after --", yt)
	}
	for _, flag := range []string{"--ignore-config", "--no-cache-dir", "default,-generic"} {
		if !slices.Contains(yt[0], flag) {
			t.Errorf("yt-dlp ran without %s: %q", flag, yt[0])
		}
	}
	if len(tools.ran("ffmpeg")) != 0 {
		t.Error("ffmpeg ran for a video that fit")
	}
}

func TestFetchSmallerVersionWhenTooBig(t *testing.T) {
	// 10 s fits (1000+128) kbps → 1.48 MB with the 5% margin under 2 MB, not (3000+128) kbps → 4.1 MB.
	limit := int64(2_000_000)
	srv := newServer(t, map[string][]byte{"/prog.mp4": make([]byte, limit+1)})
	tools := &fakeTools{info: infoJSON(srv.URL, true), secs: "10.0\n", remuxed: []byte("remuxed")}
	f := newTestFetcher(t, tools, true)

	got, err := f.Fetch(context.Background(), "https://instagram.com/reel/x", limit)
	if err != nil {
		t.Fatal(err)
	}
	if string(got.Data) != "remuxed" || !strings.HasPrefix(got.How, "dash 720x1280 1000 kbps + audio") {
		t.Errorf("video = %q, %q; want the 1000 kbps rung with audio", got.Data, got.How)
	}
	ff := tools.ran("ffmpeg")
	if len(ff) != 1 {
		t.Fatalf("ffmpeg ran %d times", len(ff))
	}
	args := strings.Join(ff[0], " ")
	for _, want := range []string{"-i " + srv.URL + "/mid.mp4", "-i " + srv.URL + "/a.mp4", "-map 0:v:0 -map 1:a:0", "-c copy", "+faststart",
		"Referer: https://www.instagram.com/\r\nUser-Agent: ua\r\n",
		"-fs 3048576 ", // the limit plus 1 MiB: ffmpeg stops there if the estimate was wrong
	} {
		if !strings.Contains(args, want) {
			t.Errorf("ffmpeg args lack %q:\n%s", want, args)
		}
	}
	for i, a := range ff[0] {
		if a == "-protocol_whitelist" && ff[0][i+1] != "https,tls,tcp" {
			t.Errorf("protocol whitelist = %q, want https,tls,tcp only", ff[0][i+1])
		}
	}
	if n := strings.Count(args, "-protocol_whitelist https,tls,tcp "); n != 2 {
		t.Errorf("%d inputs limited to https, want both", n)
	}
	out := ff[0][len(ff[0])-1]
	if filepath.Dir(out) != f.TempDir {
		t.Errorf("remuxed to %s, want a file in %s", out, f.TempDir)
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Errorf("temp file %s left behind: %v", out, err)
	}
}

func TestFetchGivesUp(t *testing.T) {
	tests := []struct {
		name    string
		audio   bool
		ffmpeg  bool
		secs    string
		limit   int64
		ffErr   error
		wantErr string
		tooBig  bool
	}{
		{name: "no ffmpeg", audio: true, limit: 100, wantErr: "no ffmpeg", tooBig: true},
		{name: "no separate audio", ffmpeg: true, limit: 100, wantErr: "no separate audio", tooBig: true},
		{name: "too long for any rung", audio: true, ffmpeg: true, secs: "600", limit: 100_000, wantErr: "too long", tooBig: true},
		{name: "ffmpeg fails", audio: true, ffmpeg: true, secs: "1", limit: 100_000, ffErr: errors.New("ffmpeg: boom"), wantErr: "boom"},
		{name: "remux comes out too big", audio: true, ffmpeg: true, secs: "0.5", limit: 100_000, wantErr: "remux came out", tooBig: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := newServer(t, map[string][]byte{"/prog.mp4": make([]byte, 200_000)})
			tools := &fakeTools{info: infoJSON(srv.URL, tt.audio), secs: tt.secs, ffErr: tt.ffErr, remuxed: make([]byte, 100_001)}
			f := newTestFetcher(t, tools, tt.ffmpeg)
			_, err := f.Fetch(context.Background(), "https://instagram.com/reel/x", tt.limit)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Fetch() = %v, want an error about %q", err, tt.wantErr)
			}
			if errors.Is(err, ErrTooBig) != tt.tooBig {
				t.Errorf("errors.Is(%v, ErrTooBig) = %v, want %v", err, !tt.tooBig, tt.tooBig)
			}
		})
	}
}

func TestFetchDownloadFailureIsReported(t *testing.T) {
	srv := newServer(t, nil) // every file 404s
	tools := &fakeTools{info: infoJSON(srv.URL, true)}
	f := newTestFetcher(t, tools, true)
	_, err := f.Fetch(context.Background(), "https://instagram.com/reel/x", 1<<20)
	if err == nil || !strings.Contains(err.Error(), "404") {
		t.Errorf("Fetch() = %v, want the 404", err)
	}
	if len(tools.ran("ffmpeg")) != 0 {
		t.Error("ffmpeg ran after the download failed")
	}
}

func TestDownloadLimitWithoutContentLength(t *testing.T) {
	srv := newServer(t, map[string][]byte{"/v.mp4": make([]byte, 101)})
	f := New(Tools{})
	if _, err := f.download(context.Background(), format{URL: srv.URL + "/v.mp4?chunked=1"}, 100); !errors.Is(err, ErrTooBig) {
		t.Errorf("101 streamed bytes with limit 100: %v, want ErrTooBig", err)
	}
	data, err := f.download(context.Background(), format{URL: srv.URL + "/v.mp4?chunked=1"}, 101)
	if err != nil || len(data) != 101 {
		t.Errorf("101 bytes with limit 101: %d bytes, %v", len(data), err)
	}
}

func TestFetchCapsLimit(t *testing.T) {
	srv := newServer(t, map[string][]byte{"/prog.mp4": make([]byte, 2000)})
	tools := &fakeTools{info: infoJSON(srv.URL, false)}
	f := newTestFetcher(t, tools, false)
	f.MaxBytes = 1000
	if _, err := f.Fetch(context.Background(), "https://instagram.com/reel/x", 100<<20); !errors.Is(err, ErrTooBig) {
		t.Errorf("2000 bytes with MaxBytes 1000: %v, want ErrTooBig", err)
	}
}

func TestParseInfo(t *testing.T) {
	video := `{"format_id":"0","url":"https://cdn/v.mp4","protocol":"https","acodec":"none"}`
	tests := []struct {
		name, json, wantID string
		wantErr            error
	}{
		{"single video", `{"id":"a","formats":[` + video + `]}`, "a", nil},
		{"carousel takes the first video", `{"id":"c","entries":[{"id":"photo","formats":[]},{"id":"v1","formats":[` + video + `]},{"id":"v2","formats":[` + video + `]}]}`, "v1", nil},
		{"no video", `{"id":"p","formats":[{"format_id":"a","url":"https://cdn/a.m4a","protocol":"https","vcodec":"none","acodec":"mp4a"}]}`, "", ErrNoVideo},
		{"streams only", `{"id":"s","formats":[{"format_id":"hls","url":"https://cdn/x.m3u8","protocol":"m3u8_native"}]}`, "", ErrNoVideo},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in, err := parseInfo([]byte(tt.json))
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
			if err == nil && in.ID != tt.wantID {
				t.Errorf("id = %q, want %q", in.ID, tt.wantID)
			}
		})
	}
}

func TestParseInfoOddValues(t *testing.T) {
	// What the bot can do without never costs the answer: a value of another type than expected
	// reads as not given, and what's next to it as it is.
	parse := func(inFormat, inPost map[string]any) (*info, error) {
		f := map[string]any{"format_id": "0", "url": "https://cdn.test/v.mp4", "protocol": "https", "acodec": "none",
			"cookies": "a=1", "format_note": "540p", "filesize": 12345, "quality": -2}
		for k, v := range inFormat {
			f[k] = v
		}
		post := map[string]any{"id": "a", "duration": 10, "formats": []any{f}, "is_live": false, "live_status": "not_live"}
		for k, v := range inPost {
			post[k] = v
		}
		data, err := json.Marshal(post)
		if err != nil {
			t.Fatal(err)
		}
		return parseInfo(data)
	}
	type values struct {
		cookies, note string
		size          int64
		quality       float64 // -99: none
	}
	given := values{"a=1", "540p", 12345, -2}
	for _, tt := range []struct {
		name string
		odd  map[string]any
		want values
	}{
		{"as expected", nil, given},
		{"a number for a note", map[string]any{"format_note": 720}, values{"a=1", "", 12345, -2}},
		{"a list for a note", map[string]any{"format_note": []string{"a"}}, values{"a=1", "", 12345, -2}},
		{"a word for a ranking", map[string]any{"quality": "hd"}, values{"a=1", "540p", 12345, -99}},
		{"a size in quotes", map[string]any{"filesize": "12345"}, values{"a=1", "540p", 0, -2}},
		{"a size that's a flag", map[string]any{"filesize": true}, values{"a=1", "540p", 0, -2}},
		{"an object for cookies", map[string]any{"cookies": map[string]any{}}, values{"", "540p", 12345, -2}},
		{"a number for cookies", map[string]any{"cookies": 5}, values{"", "540p", 12345, -2}},
		{"all four at once", map[string]any{"cookies": []int{1}, "format_note": 1, "filesize": "x", "quality": "sd"}, values{"", "", 0, -99}},
		{"nothing for any of them", map[string]any{"cookies": nil, "format_note": nil, "filesize": nil, "quality": nil}, values{"", "", 0, -99}},
		{"fractions", map[string]any{"filesize": 1500000.5, "quality": 2.5}, values{"a=1", "540p", 1500000, 2.5}},
	} {
		in, err := parse(tt.odd, nil)
		if err != nil {
			t.Errorf("%s: parseInfo = %v, want the answer read", tt.name, err)
			continue
		}
		f := in.Formats[0]
		got := values{f.Cookies, f.Note, f.size(), -99}
		if f.Quality != nil {
			got.quality = *f.Quality
		}
		if got != tt.want || in.ID != "a" || in.Duration != 10 || f.ID != "0" || f.URL != "https://cdn.test/v.mp4" {
			t.Errorf("%s: read %+v of post %q, format %q; want %+v", tt.name, got, in.ID, f.ID, tt.want)
		}
	}
	// Whether the post is on air: an odd value says nothing, and the other one still counts.
	for _, tt := range []struct {
		name string
		odd  map[string]any
		live bool
	}{
		{"a word for is_live", map[string]any{"is_live": "yes"}, false},
		{"1 for is_live", map[string]any{"is_live": 1}, false},
		{"0 for is_live", map[string]any{"is_live": 0}, false},
		{"a number for live_status", map[string]any{"live_status": 1}, false},
		{"a word for is_live, and live_status says on air", map[string]any{"is_live": "yes", "live_status": "is_live"}, true},
		{"a number for live_status, and is_live says on air", map[string]any{"is_live": true, "live_status": 1}, true},
	} {
		in, err := parse(nil, tt.odd)
		if tt.live && !errors.Is(err, ErrNoVideo) || !tt.live && (err != nil || in.ID != "a") {
			t.Errorf("%s: parseInfo = %+v, %v; want on air: %v", tt.name, in, err, tt.live)
		}
	}
	// In a carousel's entry too.
	entry := `{"id":"v1","is_live":"no","formats":[{"format_id":"0","url":"https://cdn.test/v.mp4","protocol":"https","quality":"hd","filesize":"1"}]}`
	if in, err := parseInfo([]byte(`{"id":"c","live_status":7,"entries":[{"id":"photo","formats":[]},` + entry + `]}`)); err != nil || in.ID != "v1" || in.Formats[0].Quality != nil {
		t.Errorf("a carousel: parseInfo = %+v, %v; want its video", in, err)
	}
	// What the bot can't do without is still read as strictly as ever.
	for name, odd := range map[string]map[string]any{
		"a number for an address": {"url": 5},
		"a word for a bitrate":    {"tbr": "fast"},
		"a width in quotes":       {"width": "720"},
		"a number for a codec":    {"vcodec": 264},
		"a list for the headers":  {"http_headers": []string{"a"}},
	} {
		if _, err := parse(odd, nil); err == nil || !strings.Contains(err.Error(), "read yt-dlp's answer") {
			t.Errorf("%s: parseInfo = %v, want the answer refused", name, err)
		}
	}
	for name, odd := range map[string]map[string]any{"a length in quotes": {"duration": "10"}, "formats that aren't a list": {"formats": map[string]any{}}} {
		if _, err := parse(nil, odd); err == nil || !strings.Contains(err.Error(), "read yt-dlp's answer") {
			t.Errorf("%s: parseInfo = %v, want the answer refused", name, err)
		}
	}

	// Every saved answer reads the same this way as field by field.
	entries, err := os.ReadDir("testdata")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		data, err := os.ReadFile(filepath.Join("testdata", e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		var strict info
		var raw rawInfo
		if err := json.Unmarshal(data, &strict); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(data, &raw); err != nil {
			t.Fatal(err)
		}
		if got := raw.plain(); !reflect.DeepEqual(got, strict) {
			t.Errorf("%s reads as\n%+v, want\n%+v", e.Name(), got, strict)
		}
	}
}

func TestProgressive(t *testing.T) {
	fs := []format{
		{ID: "0", URL: "https://a", Protocol: "https", ACodec: str("none")},                                        // Instagram's: has sound
		{ID: "137", URL: "https://b", Protocol: "https", VCodec: str("avc1"), ACodec: str("none"), Height: 1080},   // video only
		{ID: "18", URL: "https://c", Protocol: "https", VCodec: str("avc1"), ACodec: str("mp4a"), Height: 360},     // both
		{ID: "22", URL: "https://d", Protocol: "https", VCodec: str("avc1"), ACodec: str("mp4a"), Height: 720},     // both, better
		{ID: "dash-v", URL: "https://e", Protocol: "https", VCodec: str("avc1"), ACodec: str("none"), Height: 720}, // DASH rung
		{ID: "hls", URL: "https://f", Protocol: "m3u8_native"},
	}
	var ids []string
	for _, f := range progressive(fs) {
		ids = append(ids, f.ID)
	}
	if want := []string{"22", "18", "0"}; !slices.Equal(ids, want) {
		t.Errorf("progressive = %v, want %v", ids, want)
	}
}

func TestPickRung(t *testing.T) {
	video := []format{
		{ID: "unknown"}, // no bitrate: can't be estimated
		{ID: "hi", TBR: 3000, Width: 720, Height: 1280},
		{ID: "mid", TBR: 1000, Width: 720, Height: 1280},
		{ID: "lo", TBR: 100, Width: 240, Height: 426},
	}
	audio := &format{TBR: 128}
	// mid with audio for 100 s: (1000+128) kbps × 100 s = 14,100,000 bytes, 14,805,000 with the 5%.
	tests := []struct {
		secs  float64
		limit int64
		want  string // "": none fits
	}{
		{10, 10 << 20, "hi"},     // hi: 4.1 MB
		{60, 10 << 20, "mid"},    // hi: 24.6 MB, mid: 8.9 MB
		{100, 14_805_001, "mid"}, // just over mid's estimate
		{100, 14_804_999, "lo"},  // just under it: the margin counts
		{600, 10 << 20, ""},      // lo: 18 MB
		{0.001, 1, ""},           // nothing fits a byte
		{300, 10 << 20, "lo"},    // lo: 9.0 MB, whatever its size in pixels
	}
	for _, tt := range tests {
		got, ok := pickRung(video, audio, tt.secs, tt.limit)
		if ok != (tt.want != "") || got.ID != tt.want {
			t.Errorf("pickRung(%v s, %d B) = %q %v, want %q", tt.secs, tt.limit, got.ID, ok, tt.want)
		}
	}
	if got, ok := pickRung(video, nil, 100, 14_100_000*105/100+1); !ok || got.ID != "mid" {
		// Without audio: 1000 kbps × 100 s = 12.5 MB, 13.1 MB with the margin.
		t.Errorf("without audio: %q %v, want mid", got.ID, ok)
	}
}

func TestFetchUsesYtDlpDuration(t *testing.T) {
	srv := newServer(t, map[string][]byte{"/prog.mp4": make([]byte, 2_000_001)})
	info := strings.Replace(infoJSON(srv.URL, true), `"id":"AbC_1-x"`, `"duration":10,"id":"AbC_1-x"`, 1)
	tools := &fakeTools{info: info, secs: "garbage", remuxed: []byte("remuxed")}
	f := newTestFetcher(t, tools, true)
	if _, err := f.Fetch(context.Background(), "https://instagram.com/reel/x", 2_000_000); err != nil {
		t.Fatal(err)
	}
	if len(tools.ran("ffprobe")) != 0 {
		t.Error("ffprobe ran though yt-dlp gave the duration")
	}
}

func TestFetchFFprobeFails(t *testing.T) {
	srv := newServer(t, map[string][]byte{"/prog.mp4": make([]byte, 2_000_001)})
	tools := &fakeTools{info: infoJSON(srv.URL, true), secs: "N/A\n"}
	f := newTestFetcher(t, tools, true)
	_, err := f.Fetch(context.Background(), "https://instagram.com/reel/x", 2_000_000)
	if err == nil || !strings.Contains(err.Error(), "read the duration") {
		t.Errorf("Fetch() = %v, want the duration error", err)
	}
	probe := tools.ran("ffprobe")
	if len(probe) != 1 || !slices.Contains(probe[0], srv.URL+"/lo.mp4") && !slices.Contains(probe[0], srv.URL+"/hi.mp4") {
		t.Errorf("ffprobe ran as %q", probe)
	}
	if len(tools.ran("ffmpeg")) != 0 {
		t.Error("ffmpeg ran without a duration")
	}
}

func TestFetchTriesNextProgressiveCopy(t *testing.T) {
	// Two progressive files: the first too big, the second fits.
	srv := newServer(t, map[string][]byte{"/big.mp4": make([]byte, 2000), "/small.mp4": []byte("small")})
	info := `{"id":"x","formats":[` +
		`{"format_id":"0","url":"` + srv.URL + `/big.mp4","protocol":"https","acodec":"none"},` +
		`{"format_id":"1","url":"` + srv.URL + `/small.mp4","protocol":"https","acodec":"none"}]}`
	f := newTestFetcher(t, &fakeTools{info: info}, false)
	v, err := f.Fetch(context.Background(), "https://instagram.com/reel/x", 1000)
	if err != nil || string(v.Data) != "small" {
		t.Fatalf("Fetch() = %v, %v; want the second copy", v, err)
	}

	// A copy that fails for another reason isn't retried with the next one.
	srv.files = map[string][]byte{"/small.mp4": []byte("small")} // big.mp4 now 404s
	srv.headers = nil
	if _, err := f.Fetch(context.Background(), "https://instagram.com/reel/x", 1000); err == nil || !strings.Contains(err.Error(), "404") {
		t.Errorf("Fetch() = %v, want the 404", err)
	}
	if len(srv.headers) != 1 {
		t.Errorf("%d downloads, want 1: a failed copy isn't retried", len(srv.headers))
	}
}

func TestNewDefaults(t *testing.T) {
	f := New(Tools{YtDlp: "yt-dlp"})
	if f.MaxBytes != 50<<20 {
		t.Errorf("MaxBytes = %d, want 50 MiB", f.MaxBytes)
	}
}

func TestDownloadDropsHeaders(t *testing.T) {
	srv := newServer(t, map[string][]byte{"/v.mp4": []byte("v")})
	f := New(Tools{})
	fm := format{URL: srv.URL + "/v.mp4", Headers: map[string]string{"Accept-Encoding": "gzip, deflate", "Host": "evil.example", "Referer": "r"}}
	if _, err := f.download(context.Background(), fm, 100); err != nil {
		t.Fatal(err)
	}
	h := srv.headers[0]
	if h.Get("Accept-Encoding") == "gzip, deflate" || h.Get("Referer") != "r" {
		t.Errorf("headers sent = %v; want Referer kept and Go's own Accept-Encoding", h)
	}
}

func TestHTTPSRedirectsOnly(t *testing.T) {
	req := func(u string) *http.Request {
		r, _ := http.NewRequest(http.MethodGet, u, nil)
		return r
	}
	if err := httpsRedirectsOnly(req("http://cdn/x"), []*http.Request{req("https://cdn/a")}); err == nil {
		t.Error("https → http redirect allowed")
	}
	if err := httpsRedirectsOnly(req("https://cdn2/x"), []*http.Request{req("https://cdn/a")}); err != nil {
		t.Errorf("https → https redirect refused: %v", err)
	}
}

func TestErrorsHoldNoCDNAddress(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	addr := srv.URL + "/v.mp4?sig=secret"
	srv.Close() // connection refused
	_, err := New(Tools{}).download(context.Background(), format{URL: addr}, 100)
	if err == nil || strings.Contains(err.Error(), "secret") {
		t.Errorf("download error = %v, want one without the address", err)
	}
	if got := lastLine("frame=1\nhttps://cdn.example/v.mp4?sig=secret: Server returned 403 Forbidden"); strings.Contains(got, "secret") || !strings.Contains(got, "403") {
		t.Errorf("lastLine = %q, want the 403 without the address", got)
	}
}

func TestCappedBuffer(t *testing.T) {
	b := &cappedBuffer{max: 5}
	b.Write([]byte("abc"))
	if n, err := b.Write([]byte("defg")); n != 4 || err != nil {
		t.Errorf("Write = %d, %v; want all of it taken", n, err)
	}
	if b.String() != "abcde" || !b.over {
		t.Errorf("buffer = %q, over %v; want the first 5 bytes, over", b.String(), b.over)
	}
}

func TestVersion(t *testing.T) {
	tools := &fakeTools{info: "2026.12.06\n"}
	f := newTestFetcher(t, tools, false)
	if v, err := f.Version(context.Background()); err != nil || v != "2026.12.06" {
		t.Errorf("Version() = %q, %v", v, err)
	}
}
func TestFileName(t *testing.T) {
	for id, want := range map[string]string{
		"DgtXpWsukeY": "DgtXpWsukeY.mp4",
		"a/../b c":    "abc.mp4",
		"":            "video.mp4",
		"../..":       "video.mp4",
	} {
		if got := fileName(id); got != want {
			t.Errorf("fileName(%q) = %q, want %q", id, got, want)
		}
	}
}

func TestFindToolsExplicitPath(t *testing.T) {
	tools, err := FindTools("/opt/yt-dlp")
	if err != nil || tools.YtDlp != "/opt/yt-dlp" {
		t.Errorf("FindTools = %+v, %v", tools, err)
	}
}

// The made-up values every answer in testdata holds in place of a site's own.
const (
	// fixtureCDN is where the formats are: each at fixtureCDN/<format_id>.mp4.
	fixtureCDN = "https://cdn.test"
	// fixturePage, followed by the post's id, is the Referer yt-dlp gives with a format.
	fixturePage = "https://www.site.test/@someone/video/"
	// fixtureCookies is a format's cookies as yt-dlp writes them: the last value came quoted.
	fixtureCookies = `sid=1%7Cabc%7Cdef; Domain=.cdn.test; Path=/; Secure; Expires=1900000000; csrf=AbCd-EfGh; Domain=.cdn.test; Path=/; Secure; chain="aB/cD+eF=="; Domain=.cdn.test; Path=/; Secure; Expires=1900000000`
	// fixtureCookieHeader is fixtureCookies as a Cookie header.
	fixtureCookieHeader = "sid=1%7Cabc%7Cdef; csrf=AbCd-EfGh; chain=aB/cD+eF=="
	// fixtureFFmpegCookies is fixtureCookies as ffmpeg's -cookies value.
	fixtureFFmpegCookies = "sid=1%7Cabc%7Cdef; path=/; domain=.cdn.test;\ncsrf=AbCd-EfGh; path=/; domain=.cdn.test;\nchain=aB/cD+eF==; path=/; domain=.cdn.test;"
)

// cookieValues are the secrets in fixtureCookies.
var cookieValues = []string{"1%7Cabc%7Cdef", "AbCd-EfGh", "aB/cD+eF"}

// tiktokVideo is a link to a TikTok video, the way the bot gets it from a rule.
const tiktokVideo = "https://www.tiktok.com/@someone/video/7000000000000000001"

// fixture loads testdata/<name>.json, an answer of yt-dlp's with made-up addresses, and puts its
// formats on base.
func fixture(t *testing.T, name, base string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	return strings.ReplaceAll(string(data), fixtureCDN, base)
}

// fixtureFormats are the formats of testdata/<name>.json.
func fixtureFormats(t *testing.T, name string) []format {
	t.Helper()
	var in info
	if err := json.Unmarshal([]byte(fixture(t, name, fixtureCDN)), &in); err != nil {
		t.Fatal(err)
	}
	return in.Formats
}

// serveFixture starts a server with every format of testdata/<name>.json, each file holding its
// format's id, and returns it with the answer that points there.
func serveFixture(t *testing.T, name string) (*server, string) {
	t.Helper()
	files := map[string][]byte{}
	for _, f := range fixtureFormats(t, name) {
		files["/"+f.ID+".mp4"] = []byte(f.ID)
	}
	srv := newServer(t, files)
	return srv, fixture(t, name, srv.URL)
}

func ids(fs []format) []string {
	out := make([]string, len(fs))
	for i, f := range fs {
		out[i] = f.ID
	}
	return out
}

// noTools fails the test if ffmpeg or ffprobe ran.
func noTools(t *testing.T, tools *fakeTools) {
	t.Helper()
	if n := len(tools.ran("ffmpeg")) + len(tools.ran("ffprobe")); n != 0 {
		t.Errorf("ffmpeg and ffprobe ran %d times, want none: %q", n, tools.commands)
	}
}

func TestFixturesHoldNoRealAddress(t *testing.T) {
	// The answers come from real posts. This is an allow-list: only keys the bot reads, and for
	// everything that names a place, a session, an account or a post, only the made-up values.
	var (
		address  = regexp.MustCompile(`(?i)[a-z][a-z0-9+.-]*://|www\.`)
		realSite = regexp.MustCompile(`(?i)tiktok|fbcdn|facebook\.com/[^"\s]*[0-9]`)
		account  = regexp.MustCompile(`@[\w.-]+`)
		madeUpID = regexp.MustCompile(`^[1-9]0{9,}[0-9]{1,3}$`)
		number   = regexp.MustCompile(`[0-9]{10,}`)
	)
	entries, err := os.ReadDir("testdata")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) == 0 {
		t.Fatal("no fixtures in testdata")
	}
	for _, e := range entries {
		t.Run(e.Name(), func(t *testing.T) {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
				t.Fatal("not a yt-dlp answer: this test can't vouch for it")
			}
			raw, err := os.ReadFile(filepath.Join("testdata", e.Name()))
			if err != nil {
				t.Fatal(err)
			}
			if m := realSite.Find(raw); m != nil {
				t.Errorf("holds %q, a real site's name or address", m)
			}
			for _, m := range account.FindAll(raw, -1) {
				if string(m) != "@someone" {
					t.Errorf("holds the account name %q, want only the made-up @someone", m)
				}
			}
			var in info
			dec := json.NewDecoder(bytes.NewReader(raw))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&in); err != nil {
				t.Fatalf("holds something the bot doesn't read: %v", err)
			}
			var check func(in info)
			check = func(in info) {
				if !madeUpID.MatchString(in.ID) {
					t.Errorf("id %q, want made-up digits like 7000000000000000001", in.ID)
				}
				for _, f := range in.Formats {
					if want := fixtureCDN + "/" + f.ID + ".mp4"; f.URL != want {
						t.Errorf("format %s is at %q, want %q", f.ID, f.URL, want)
					}
					// Facebook names a rendition after its own number there.
					for _, n := range number.FindAllString(f.ID, -1) {
						if !madeUpID.MatchString(n) {
							t.Errorf("format %s is named after %s, want made-up digits like 1000000000000001", f.ID, n)
						}
					}
					if f.Cookies != "" && f.Cookies != fixtureCookies {
						t.Errorf("format %s has cookies %q, want the made-up ones", f.ID, f.Cookies)
					}
					for k, v := range f.Headers {
						if address.MatchString(v) && v != fixturePage+in.ID {
							t.Errorf("format %s has the header %s: %q, want no address but %s", f.ID, k, v, fixturePage+in.ID)
						}
					}
				}
				for _, entry := range in.Entries {
					check(entry)
				}
			}
			check(in)
		})
	}
}

func TestIsH264(t *testing.T) {
	for codec, want := range map[string]bool{
		"h264": true, "H264": true, "avc1": true, "avc1.64001f": true, "avc3.4d401e": true, "AVC1.42E01E": true,
		// What a site calls it, which yt-dlp passes on as it is.
		"H.264": true, "h.264": true, "x264": true, "libx264": true, "AVC": true, "h264 (High)": true,
		" avc1.64001F": true, "H.264\n": true,
		"h265": false, "H.265": false, "x265": false, "hevc": false, "hev1.1.6.L93.B0": false, "hvc1": false,
		"vp09.00.31.08": false, "vp9": false, "av01.0.08M.08": false, "h263": false, "mp4v.20.3": false,
		"none": false, "unknown": false, "": false,
	} {
		if got := isH264(codec); got != want {
			t.Errorf("isH264(%q) = %v, want %v", codec, got, want)
		}
	}
	// A name that says nothing is no name: the file's own header has to say.
	for name, want := range map[string]string{
		"": "", " ": "", "unknown": "", "Unknown": "", " UNKNOWN\n": "",
		"none": "none", "H.264": "h.264", " avc1.64001F": "avc1.64001f", "vp09.00.31.08": "vp09.00.31.08",
	} {
		if got := (format{VCodec: str(name)}).vcodec(); got != want {
			t.Errorf("vcodec() of %q = %q, want %q", name, got, want)
		}
	}
	if got := (format{}).vcodec(); got != "" {
		t.Errorf("vcodec() without a codec = %q, want none", got)
	}
}

func TestFetchH264UnderAnotherName(t *testing.T) {
	// A site's own spelling of the codec: a post whose one file names "H.264", next to streams that
	// say avc1. It's 15 minutes long, so there's no re-encode to fall back on.
	answer := func(base, vcodec string) string {
		return `{"id":"x","duration":900,"formats":[` +
			`{"format_id":"hls-1","url":"` + base + `/1.m3u8","protocol":"m3u8_native","vcodec":"avc1.4d401f","acodec":"mp4a.40.2","height":720},` +
			`{"format_id":"http-main","url":"` + base + `/main.mp4","protocol":"https","vcodec":` + fmt.Sprintf("%q", vcodec) + `,"width":1280,"height":720}]}`
	}
	fetch := func(t *testing.T, vcodec string, file []byte) (*server, *fakeTools, *Video, error) {
		srv := newServer(t, map[string][]byte{"/main.mp4": file})
		tools := &fakeTools{info: answer(srv.URL, vcodec)}
		f := newTestFetcher(t, tools, true)
		v, err := f.Fetch(context.Background(), "https://video.example/v/1", 20<<20)
		return srv, tools, v, err
	}
	for _, vcodec := range []string{"H.264", "h.264", "x264", "libx264", " avc1.64001F", "AVC"} {
		// Named, so taken at its word: the file's header isn't what decides.
		srv, tools, v, err := fetch(t, vcodec, mp4("hvc1"))
		if err != nil || !bytes.Equal(v.Data, mp4("hvc1")) || v.How != "progressive" || v.Format != "http-main" {
			t.Errorf("vcodec %q: Fetch() = %+v, %v; want the file", vcodec, v, err)
		}
		if want := []string{"/main.mp4"}; !slices.Equal(srv.paths, want) {
			t.Errorf("vcodec %q: requests for %v, want %v", vcodec, srv.paths, want)
		}
		noTools(t, tools)
	}
	// An empty name or "unknown" names nothing: the file's own header says, as for Instagram's.
	for _, vcodec := range []string{"", "unknown", "Unknown "} {
		_, _, v, err := fetch(t, vcodec, mp4("avc1"))
		if err != nil || !bytes.Equal(v.Data, mp4("avc1")) || v.How != "progressive" {
			t.Errorf("vcodec %q, an H.264 file: Fetch() = %+v, %v; want the file", vcodec, v, err)
		}
		srv, tools, v, err := fetch(t, vcodec, mp4("hvc1"))
		if v != nil || !errors.Is(err, ErrNoH264) {
			t.Errorf("vcodec %q, an HEVC file: Fetch() = %+v, %v; want ErrNoH264", vcodec, v, err)
		}
		noOffer(t, err)
		if want := []string{"/main.mp4"}; !slices.Equal(srv.paths, want) {
			t.Errorf("vcodec %q: requests for %v, want %v", vcodec, srv.paths, want)
		}
		noTools(t, tools)
	}
	// Another codec by name still costs no request.
	srv, _, v, err := fetch(t, "H.265", mp4("avc1"))
	if v != nil || !errors.Is(err, ErrNoH264) || len(srv.paths) != 0 {
		t.Errorf("vcodec H.265: Fetch() = %+v, %v, requests for %v; want ErrNoH264 and no request", v, err, srv.paths)
	}
}

func TestProgressiveSkipsWatermarkAndOtherCodecs(t *testing.T) {
	// TikTok's answer for a video whose HEVC files are the taller ones and yt-dlp's own pick, with
	// "download", the H.264 copy that has the logo burnt in.
	fs := fixtureFormats(t, "tiktok_hevc_first")
	want := []string{
		"h264_540p_1143283-0", "h264_540p_1143283-1",
		"h264_540p_600983-0", "h264_540p_600983-1",
		"h264_540p_442612-0", "h264_540p_442612-1",
	}
	if got := ids(progressive(fs)); !slices.Equal(got, want) {
		t.Errorf("progressive = %v,\nwant only the H.264 files, best first: %v", got, want)
	}
	if _, _, refused := candidates(fs, 20<<20); !refused {
		t.Error("refused = false, though the HEVC files and the watermarked copy were left out")
	}

	note := func(n string) format {
		return format{ID: n, URL: "https://cdn.test/x", Protocol: "https", VCodec: str("h264"), ACodec: str("aac"), Note: n}
	}
	if got := ids(progressive([]format{note("watermarked"), note("Watermarked, 540p"), note("no watermark?"), note("540p"), note("")})); !slices.Equal(got, []string{"540p", ""}) {
		t.Errorf("progressive = %q, want no format whose note says watermark", got)
	}
	if _, _, refused := candidates([]format{note("540p")}, 20<<20); refused {
		t.Error("refused = true for an answer whose only file was kept")
	}
}

func TestCandidatesCollapseMirrors(t *testing.T) {
	pairs := func(cs []candidate) []string {
		var out []string
		for _, c := range cs {
			twin := "-"
			if c.twin != nil {
				twin = c.twin.ID
			}
			out = append(out, c.ID+" "+twin)
		}
		return out
	}
	// TikTok lists each file twice, on two hosts: three files in six formats.
	got, tooBig, _ := candidates(fixtureFormats(t, "tiktok_ladder"), 20<<20)
	want := []string{
		"h264_540p_800567-0 h264_540p_800567-1",
		"h264_540p_422061-0 h264_540p_422061-1",
		"h264_540p_293346-0 h264_540p_293346-1",
	}
	if !slices.Equal(pairs(got), want) || tooBig != 0 {
		t.Errorf("candidates = %q (too big: %d),\nwant every file once with its twin: %q", pairs(got), tooBig, want)
	}

	file := func(id string, size, tbr float64) format {
		return format{ID: id, URL: "https://cdn.test/" + id, Protocol: "https", VCodec: str("h264"), ACodec: str("aac"),
			Width: 720, Height: 1280, TBR: tbr, Filesize: size}
	}
	got, _, _ = candidates([]format{
		file("a-0", 100, 500), file("a-1", 100, 500), file("a-2", 100, 500), // a third mirror is dropped
		file("b", 100, 400),                      // the same size at another bitrate: another file
		file("c-0", 0, 300), file("c-1", 0, 300), // no size: can't be told to be one file
	}, 1000)
	if want := []string{"a-0 a-1", "b -", "c-0 -"}; !slices.Equal(pairs(got), want) {
		t.Errorf("candidates = %q, want %q: three files at most, a twin never one of them", pairs(got), want)
	}
}

func TestCandidatesSkipKnownTooBig(t *testing.T) {
	fs := fixtureFormats(t, "tiktok_ladder") // 2,748,647, 1,449,097 and 1,007,170 bytes
	tests := []struct {
		limit      int64
		want       []string
		wantTooBig int64
	}{
		{20 << 20, []string{"h264_540p_800567-0", "h264_540p_422061-0", "h264_540p_293346-0"}, 0},
		{2 << 20, []string{"h264_540p_422061-0", "h264_540p_293346-0"}, 2748647},
		{1 << 20, []string{"h264_540p_293346-0"}, 1449097}, // the smallest one left out
		{1007170, []string{"h264_540p_293346-0"}, 1449097}, // exactly the limit fits
		{1007169, nil, 1007170},
	}
	for _, tt := range tests {
		got, tooBig, _ := candidates(fs, tt.limit)
		var gotIDs []string
		for _, c := range got {
			gotIDs = append(gotIDs, c.ID)
		}
		if !slices.Equal(gotIDs, tt.want) || tooBig != tt.wantTooBig {
			t.Errorf("candidates(limit %d) = %v, too big %d; want %v, %d", tt.limit, gotIDs, tooBig, tt.want, tt.wantTooBig)
		}
	}
	if (format{Filesize: 1e30}).size() <= 100<<20 || (format{Filesize: -5}).size() != 0 || (format{}).size() != 0 {
		t.Error("size(): want an absurd size to stay too big, and none or a negative one to be unknown")
	}

	// Through Fetch: the one H.264 file of a long video is 45,773,140 bytes by yt-dlp's word, so
	// nothing is asked of the server.
	srv, answer := serveFixture(t, "tiktok_long")
	tools := &fakeTools{info: answer}
	f := newTestFetcher(t, tools, true)
	_, err := f.Fetch(context.Background(), tiktokVideo, 20<<20)
	if !errors.Is(err, ErrTooBig) || !strings.Contains(err.Error(), "45773140 bytes") {
		t.Errorf("Fetch() = %v, want ErrTooBig with the file's size", err)
	}
	if len(srv.paths) != 0 {
		t.Errorf("requests for %v, want none: yt-dlp gave the size", srv.paths)
	}
}

func TestFetchTikTok(t *testing.T) {
	tests := []struct {
		name, fixture string
		limit         int64
		want          string // the format that's posted
	}{
		{"the lowest rung of a ladder", "tiktok_ladder", 1 << 20, "h264_540p_293346-0"},
		{"H.264 though HEVC is taller", "tiktok_hevc_first", 20 << 20, "h264_540p_600983-0"}, // the 1143k rung is over 20 MiB
		{"the one H.264 file", "tiktok_single_h264", 20 << 20, "h264_720p_1055599-0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, answer := serveFixture(t, tt.fixture)
			tools := &fakeTools{info: answer}
			f := newTestFetcher(t, tools, true)
			v, err := f.Fetch(context.Background(), tiktokVideo, tt.limit)
			if err != nil {
				t.Fatal(err)
			}
			if string(v.Data) != tt.want || v.How != "progressive" || !strings.HasPrefix(v.Name, "700000000000000000") {
				t.Errorf("video = %q, %q, %q; want the file of %s", v.Data, v.How, v.Name, tt.want)
			}
			// One request: the files yt-dlp says are too big cost none, nor do the HEVC files, the
			// watermarked copy or the music track.
			if want := []string{"/" + tt.want + ".mp4"}; !slices.Equal(srv.paths, want) {
				t.Fatalf("requests for %v, want %v", srv.paths, want)
			}
			h := srv.headers[0]
			if got := h.Values("Cookie"); !slices.Equal(got, []string{fixtureCookieHeader}) {
				t.Errorf("Cookie sent = %q, want yt-dlp's cookies, the quoted value unquoted: %q", got, fixtureCookieHeader)
			}
			if !strings.HasPrefix(h.Get("Referer"), fixturePage) || h.Get("User-Agent") != "Mozilla/5.0 (made up)" {
				t.Errorf("yt-dlp's headers weren't sent: %v", h)
			}
			noTools(t, tools)
		})
	}
}

func TestFetchRetriesOnTheTwin(t *testing.T) {
	const first, twin, next = "/h264_540p_800567-0.mp4", "/h264_540p_800567-1.mp4", "/h264_540p_422061-0.mp4"
	fetch := func(t *testing.T, limit int64, change func(files map[string][]byte)) (*server, *Video, error) {
		srv, answer := serveFixture(t, "tiktok_ladder")
		change(srv.files)
		f := newTestFetcher(t, &fakeTools{info: answer}, false)
		v, err := f.Fetch(context.Background(), tiktokVideo, limit)
		return srv, v, err
	}

	t.Run("the twin has it", func(t *testing.T) {
		srv, v, err := fetch(t, 20<<20, func(files map[string][]byte) { delete(files, first) })
		if err != nil || string(v.Data) != "h264_540p_800567-1" {
			t.Fatalf("Fetch() = %v, %v; want the twin's file", v, err)
		}
		if want := []string{first, twin}; !slices.Equal(srv.paths, want) {
			t.Errorf("requests for %v, want %v", srv.paths, want)
		}
	})
	t.Run("the twin fails too", func(t *testing.T) {
		srv, _, err := fetch(t, 20<<20, func(files map[string][]byte) { delete(files, first); delete(files, twin) })
		if err == nil || !strings.Contains(err.Error(), "404") {
			t.Fatalf("Fetch() = %v, want the 404", err)
		}
		if want := []string{first, twin}; !slices.Equal(srv.paths, want) {
			t.Errorf("requests for %v, want %v: one retry, and no other version after a failure", srv.paths, want)
		}
	})
	t.Run("no retry for a file that's too big", func(t *testing.T) {
		// yt-dlp's size (2,748,647) fits 3 MiB, the server's doesn't: the twin is the same file.
		srv, v, err := fetch(t, 3<<20, func(files map[string][]byte) { files[first] = make([]byte, 3<<20+1) })
		if err != nil || string(v.Data) != "h264_540p_422061-0" {
			t.Fatalf("Fetch() = %v, %v; want the next file down", v, err)
		}
		if want := []string{first, next}; !slices.Equal(srv.paths, want) {
			t.Errorf("requests for %v, want %v", srv.paths, want)
		}
	})
	t.Run("no retry once the fetch is cancelled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		tries := 0
		f := newTestFetcher(t, &fakeTools{info: fixture(t, "tiktok_ladder", fixtureCDN)}, false)
		f.http.Transport = roundTripper(func(*http.Request) (*http.Response, error) {
			tries++
			cancel()
			return nil, errors.New("connection reset")
		})
		if _, err := f.Fetch(ctx, tiktokVideo, 20<<20); err == nil || !strings.Contains(err.Error(), "connection reset") {
			t.Fatalf("Fetch() = %v, want the failure", err)
		}
		if tries != 1 {
			t.Errorf("%d tries, want 1", tries)
		}
	})
}

// roundTripper is an http.RoundTripper made of a func.
type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestTikTokNeverJoinsAudio(t *testing.T) {
	// A long recent video: one H.264 file, too big, then HEVC renditions without sound and "audio",
	// which is the post's music track and not the video's sound.
	srv, answer := serveFixture(t, "tiktok_long")
	tools := &fakeTools{info: answer, secs: "367.0\n", remuxed: []byte("remuxed")}
	f := newTestFetcher(t, tools, true)
	if _, err := f.Fetch(context.Background(), tiktokVideo, 20<<20); !errors.Is(err, ErrTooBig) {
		t.Errorf("Fetch() = %v, want ErrTooBig", err)
	}
	noTools(t, tools)
	if len(srv.paths) != 0 {
		t.Errorf("requests for %v, want none", srv.paths)
	}

	// Nor are H.264 renditions joined to it. Another site's link gets a smaller version from this
	// answer (TestFetchSmallerVersionWhenTooBig); a TikTok link gets none.
	limit := int64(2_000_000)
	other := newServer(t, map[string][]byte{"/prog.mp4": make([]byte, limit+1)})
	tools = &fakeTools{info: infoJSON(other.URL, true), secs: "10.0\n", remuxed: []byte("remuxed")}
	f = newTestFetcher(t, tools, true)
	if _, err := f.Fetch(context.Background(), tiktokVideo, limit); !errors.Is(err, ErrTooBig) {
		t.Errorf("Fetch() = %v, want ErrTooBig", err)
	}
	noTools(t, tools)
}

func TestFetchTikTokSlideshow(t *testing.T) {
	// A photo post opened as a video: yt-dlp answers with the music track alone.
	srv, answer := serveFixture(t, "tiktok_slideshow")
	tools := &fakeTools{info: answer}
	f := newTestFetcher(t, tools, true)
	if _, err := f.Fetch(context.Background(), tiktokVideo, 20<<20); !errors.Is(err, ErrNoVideo) {
		t.Errorf("Fetch() = %v, want ErrNoVideo", err)
	}
	noTools(t, tools)
	if len(srv.paths) != 0 {
		t.Errorf("requests for %v, want none", srv.paths)
	}
}

func TestFetchLiveIsNotAVideo(t *testing.T) {
	// A stream on air comes with direct formats, and they never end.
	tests := []struct {
		name   string
		change func(answer string) string
		live   bool
	}{
		{"is_live and live_status", nil, true},
		{"is_live alone", func(a string) string { return strings.Replace(a, `"live_status": "is_live"`, `"live_status": null`, 1) }, true},
		{"live_status alone", func(a string) string { return strings.Replace(a, `"is_live": true`, `"is_live": null`, 1) }, true},
		{"the on-air entry of a list", func(a string) string { return `{"id": "list", "entries": [` + a + `]}` }, true},
		{"a stream that has ended", func(a string) string {
			a = strings.Replace(a, `"is_live": true`, `"is_live": false`, 1)
			return strings.Replace(a, `"live_status": "is_live"`, `"live_status": "was_live"`, 1)
		}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, answer := serveFixture(t, "live_stream")
			if tt.change != nil {
				changed := tt.change(answer)
				if changed == answer {
					t.Fatal("the fixture no longer has what this case changes")
				}
				answer = changed
			}
			tools := &fakeTools{info: answer, secs: "10.0\n"}
			f := newTestFetcher(t, tools, true)
			v, err := f.Fetch(context.Background(), "https://video.example/live/1", 20<<20)
			noTools(t, tools)
			if !tt.live {
				if err != nil || string(v.Data) != "flv-hd" {
					t.Errorf("Fetch() = %v, %v; want the file", v, err)
				}
				return
			}
			if !errors.Is(err, ErrNoVideo) {
				t.Errorf("Fetch() = %v, want ErrNoVideo", err)
			}
			if len(srv.paths) != 0 {
				t.Errorf("requests for %v, want none", srv.paths)
			}
		})
	}
}

func TestDashSkipsOtherCodecs(t *testing.T) {
	rung := func(id, codec string, tbr float64) format {
		return format{ID: id, URL: "https://cdn.test/" + id, Protocol: "https", VCodec: str(codec), ACodec: str("none"), TBR: tbr}
	}
	fs := []format{
		rung("av1", "av01.0.08M.08", 900), rung("vp9", "vp09.00.31.08", 800), rung("hevc", "hev1.1.6.L93.B0", 700), rung("h265", "h265", 650),
		rung("avc-lo", "avc1.4d401e", 300), rung("avc-hi", "avc1.64001f", 600), rung("h264", "h264", 450),
		{ID: "a", URL: "https://cdn.test/a", Protocol: "https", VCodec: str("none"), ACodec: str("mp4a.40.2"), TBR: 128},
	}
	video, audio, refused := dash(fs)
	if want := []string{"avc-hi", "h264", "avc-lo"}; !slices.Equal(ids(video), want) {
		t.Errorf("dash video = %v, want the H.264 renditions only, best first: %v", ids(video), want)
	}
	if audio == nil || audio.ID != "a" || !refused {
		t.Errorf("dash audio = %v, refused = %v; want the audio track, and refused", audio, refused)
	}
	if _, _, refused := dash(fs[4:]); refused {
		t.Error("refused = true, though every rendition is H.264")
	}
	// The best rendition that fits is an H.264 one, whatever the others would have fit.
	if got, ok := pickRung(video, audio, 10, 10<<20); !ok || got.ID != "avc-hi" {
		t.Errorf("pickRung = %q %v, want avc-hi", got.ID, ok)
	}
	// A site's own spelling of H.264 names it too. A rendition that names no codec isn't copied:
	// there's no file whose header could say before it's joined.
	video, _, refused = dash([]format{rung("site", "H.264", 500), rung("empty", "", 900), rung("unknown", "unknown", 800)})
	if want := []string{"site"}; !slices.Equal(ids(video), want) || !refused {
		t.Errorf("dash video = %v, refused = %v; want %v, and refused", ids(video), refused, want)
	}
}

func TestFetchNoH264(t *testing.T) {
	// Whole files and renditions that all name another codec: nothing is fetched or joined, and the
	// error says why.
	srv := newServer(t, map[string][]byte{"/v.mp4": []byte("hevc")})
	entry := func(id, vcodec, acodec string) string {
		return `{"format_id":"` + id + `","url":"` + srv.URL + `/v.mp4","protocol":"https","vcodec":"` + vcodec + `","acodec":"` + acodec + `","tbr":500}`
	}
	tests := []struct {
		name, formats string
	}{
		{"a whole file", entry("hevc", "h265", "aac")},
		{"renditions", entry("vp9", "vp09.00.31.08", "none") + "," + entry("a", "none", "mp4a.40.2")},
		{"both", entry("hevc", "hev1", "aac") + "," + entry("av1", "av01.0.08M.08", "none") + "," + entry("a", "none", "opus")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tools := &fakeTools{info: `{"id":"x","duration":10,"formats":[` + tt.formats + `]}`, remuxed: []byte("remuxed")}
			f := newTestFetcher(t, tools, true)
			_, err := f.Fetch(context.Background(), "https://video.example/v/1", 20<<20)
			if !errors.Is(err, ErrNoH264) || errors.Is(err, ErrTooBig) || errors.Is(err, ErrNoVideo) {
				t.Errorf("Fetch() = %v, want ErrNoH264", err)
			}
			noTools(t, tools)
			if len(srv.paths) != 0 {
				t.Errorf("requests for %v, want none", srv.paths)
			}
		})
	}

	// A size refusal says more: a file that's too big and one in another codec is ErrTooBig.
	srv.files["/v.mp4"] = make([]byte, 2000)
	tools := &fakeTools{info: `{"id":"x","formats":[` + entry("hevc", "h265", "aac") + "," + entry("avc", "h264", "aac") + `]}`}
	f := newTestFetcher(t, tools, true)
	if _, err := f.Fetch(context.Background(), "https://video.example/v/1", 1000); !errors.Is(err, ErrTooBig) {
		t.Errorf("Fetch() = %v, want ErrTooBig", err)
	}
}

func TestInstagramChoicesUnchanged(t *testing.T) {
	// Instagram's answer has no codec on its whole files, no sizes, no notes and no cookies: what's
	// tried, in which order and with which arguments must stay what it was before other sites came.
	// One thing was added for every site: the tools are told to check the server's certificate.
	limit := int64(2_000_000)
	srv := newServer(t, map[string][]byte{"/prog.mp4": make([]byte, limit+1)})
	answer := infoJSON(srv.URL, true)
	in, err := parseInfo([]byte(answer))
	if err != nil {
		t.Fatal(err)
	}
	files, tooBig, refused := candidates(in.Formats, limit)
	if len(files) != 2 || files[0].ID != "0" || files[1].ID != "1" || files[0].twin != nil || files[1].twin != nil || tooBig != 0 || refused {
		t.Errorf("candidates = %+v, too big %d, refused %v; want 0 then 1, as yt-dlp lists them", files, tooBig, refused)
	}
	video, audio, refused := dash(in.Formats)
	if want := []string{"dash-hi", "dash-mid", "dash-lo"}; !slices.Equal(ids(video), want) || audio == nil || audio.ID != "dash-a" || refused {
		t.Errorf("dash = %v, %v, refused %v; want %v and dash-a", ids(video), audio, refused, want)
	}

	const link = "https://www.instagram.com/reel/AbC_1-x/"
	tools := &fakeTools{info: answer, secs: "10.0\n", remuxed: []byte("remuxed")}
	f := newTestFetcher(t, tools, true)
	v, err := f.Fetch(context.Background(), link, limit)
	if err != nil || v.How != "dash 720x1280 1000 kbps + audio" || v.Name != "AbC_1-x.mp4" {
		t.Fatalf("Fetch() = %+v, %v", v, err)
	}
	if want := []string{"/prog.mp4", "/prog.mp4"}; !slices.Equal(srv.paths, want) {
		t.Errorf("requests for %v, want %v", srv.paths, want)
	}
	for _, h := range srv.headers {
		if h.Get("Cookie") != "" || h.Get("User-Agent") != "ua" || h.Get("Referer") != "https://www.instagram.com/" {
			t.Errorf("headers sent = %v, want yt-dlp's and no cookie", h)
		}
	}
	input := func(file string) []string {
		return []string{"-protocol_whitelist", "https,tls,tcp", "-tls_verify", "1", "-headers", "Referer: https://www.instagram.com/\r\nUser-Agent: ua\r\n", "-i", srv.URL + file}
	}
	want := [][]string{
		{"yt-dlp", "-J", "--no-warnings", "--no-progress", "--ignore-config", "--no-cache-dir", "--socket-timeout", "20",
			"--playlist-end", "20", "--use-extractors", "default,-generic", "--", link},
		slices.Concat([]string{"ffprobe", "-v", "error", "-show_entries", "format=duration", "-of", "csv=p=0"}, input("/hi.mp4")),
		slices.Concat([]string{"ffmpeg", "-hide_banner", "-loglevel", "error", "-nostdin", "-y"}, input("/mid.mp4"), input("/a.mp4"),
			[]string{"-map", "0:v:0", "-map", "1:a:0", "-c", "copy", "-movflags", "+faststart", "-fs", "3048576", "-f", "mp4"}),
	}
	if len(tools.commands) != len(want) {
		t.Fatalf("%d commands ran, want %d: %q", len(tools.commands), len(want), tools.commands)
	}
	for i, got := range tools.commands {
		if i == 2 {
			got = got[:len(got)-1] // then the temp file
		}
		if !slices.Equal(got, want[i]) {
			t.Errorf("command %d ran as\n%q, want\n%q", i, got, want[i])
		}
	}
}

func TestInstagramVP9LadderIsReencoded(t *testing.T) {
	// Recent reels list only VP9 below the whole file. A VP9 rendition is never stream-copied, as it
	// was before other sites came: it doesn't play in every Discord client. A reel too big to post
	// whole is re-encoded from the whole file, and one too long for that gets its link.
	limit := int64(2_000_000)
	const link = "https://www.instagram.com/reel/AbC_1-x/"
	vp9 := func(srv *server) string {
		answer := strings.ReplaceAll(infoJSON(srv.URL, true), `"vcodec":"avc1"`, `"vcodec":"vp09.00.31.08.00.01.01.01.00"`)
		if strings.Count(answer, "vp09") != 3 {
			t.Fatal("the ladder wasn't renamed")
		}
		return answer
	}
	fetch := func(t *testing.T, secs string) (*fakeTools, *server, Reencoder) {
		srv := newServer(t, map[string][]byte{"/prog.mp4": make([]byte, limit+1)})
		tools := &fakeTools{info: vp9(srv), secs: secs}
		tools.ffmpegFn = func(_ context.Context, args []string) error {
			return os.WriteFile(args[len(args)-1], []byte("re-encoded"), 0o600)
		}
		v, err := newTestFetcher(t, tools, true).Fetch(context.Background(), link, limit)
		if v != nil || !errors.Is(err, ErrTooBig) {
			t.Fatalf("Fetch() = %v, %v; want ErrTooBig and the offer", v, err)
		}
		if ff := tools.ran("ffmpeg"); len(ff) != 0 {
			t.Fatalf("ffmpeg ran before the offer was taken, a stream copy of a VP9 rendition: %q", ff)
		}
		return tools, srv, offerOf(t, err)
	}

	t.Run("short enough", func(t *testing.T) {
		tools, srv, offer := fetch(t, "10.0\n")
		v, err := offer.Run(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if string(v.Data) != "re-encoded" || v.Name != "AbC_1-x.mp4" || !strings.HasPrefix(v.How, "re-encoded 480p ") || v.Format != "0" {
			t.Errorf("video = %q, %q, %q, %q; want the whole file re-encoded to 480p", v.Data, v.Name, v.How, v.Format)
		}
		ff := tools.ran("ffmpeg")
		if len(ff) != 1 {
			t.Fatalf("ffmpeg ran %d times, want the re-encode alone", len(ff))
		}
		args := strings.Join(ff[0], " ")
		if !strings.Contains(args, " -i "+srv.URL+"/prog.mp4 ") || !strings.Contains(args, " -c:v libx264 ") {
			t.Errorf("ffmpeg ran as %q, want the whole file encoded to H.264", args)
		}
		for _, rung := range []string{"/hi.mp4", "/mid.mp4", "/lo.mp4"} {
			for _, c := range tools.commands {
				if strings.Contains(strings.Join(c, " "), srv.URL+rung) {
					t.Errorf("a tool was given the VP9 rendition %s: %q", rung, c)
				}
			}
		}
	})

	t.Run("too long", func(t *testing.T) {
		tools, _, offer := fetch(t, fmt.Sprintf("%.1f\n", maxEncodeSecs+1))
		v, err := offer.Run(context.Background())
		if v != nil || !errors.Is(err, ErrTooBig) || !strings.Contains(err.Error(), "too long to re-encode") {
			t.Errorf("Run() = %v, %v; want ErrTooBig, too long to re-encode", v, err)
		}
		if ff := tools.ran("ffmpeg"); len(ff) != 0 {
			t.Errorf("ffmpeg ran for a video too long to re-encode: %q", ff)
		}
	})
}

func TestDownloadSendsCookies(t *testing.T) {
	srv := newServer(t, map[string][]byte{"/v.mp4": []byte("v")})
	f := New(Tools{})
	fm := format{URL: srv.URL + "/v.mp4", Cookies: fixtureCookies,
		Headers: map[string]string{"Referer": "r", "Cookie": "stale=1", "cookie": "stale=2"}}
	if _, err := f.download(context.Background(), fm, 100); err != nil {
		t.Fatal(err)
	}
	if got := srv.headers[0].Values("Cookie"); !slices.Equal(got, []string{fixtureCookieHeader}) || srv.headers[0].Get("Referer") != "r" {
		t.Errorf("Cookie sent = %q, want the format's own cookies alone, the quoted value unquoted: %q", got, fixtureCookieHeader)
	}

	// A Cookie among the headers isn't kept to any address: it's never sent, cookies or not.
	fm.Cookies = ""
	if _, err := f.download(context.Background(), fm, 100); err != nil {
		t.Fatal(err)
	}
	if got := srv.headers[1].Values("Cookie"); len(got) != 0 {
		t.Errorf("Cookie sent = %q for a format without cookies, want none", got)
	}

	// A redirect to another site gets the other headers, not the cookies. Both names lead to one
	// test server, which tells them apart by the Host it's asked for.
	var mu sync.Mutex
	seen := map[string]http.Header{}
	both := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen[r.Host] = r.Header.Clone()
		mu.Unlock()
		if r.Host == "cdn.test" {
			http.Redirect(w, r, "http://other.test/v.mp4", http.StatusFound)
			return
		}
		w.Write([]byte("v"))
	}))
	defer both.Close()
	f.http.Transport = &http.Transport{DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, both.Listener.Addr().String())
	}}
	fm = format{URL: "http://cdn.test/v.mp4", Cookies: fixtureCookies, Headers: map[string]string{"Referer": "r"}}
	if _, err := f.download(context.Background(), fm, 100); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if seen["cdn.test"].Get("Cookie") != fixtureCookieHeader || seen["other.test"].Get("Referer") != "r" {
		t.Fatalf("requests seen = %v, want the cookies at cdn.test and the redirect followed", seen)
	}
	if got := seen["other.test"].Values("Cookie"); len(got) != 0 {
		t.Errorf("Cookie sent to another site after a redirect = %q, want none", got)
	}
}

func TestInputArgsCookies(t *testing.T) {
	const headers = "Referer: https://www.site.test/\r\nUser-Agent: ua\r\n"
	fm := format{URL: "https://v.cdn.test/x.mp4?sig=s", Cookies: fixtureCookies,
		Headers: map[string]string{"User-Agent": "ua", "Referer": "https://www.site.test/", "Cookie": "stale=1"}}
	want := []string{"-protocol_whitelist", "https,tls,tcp", "-tls_verify", "1", "-headers", headers, "-cookies", fixtureFFmpegCookies, "-i", fm.URL}
	if got := inputArgs(fm); !slices.Equal(got, want) {
		t.Errorf("inputArgs =\n%q, want\n%q", got, want)
	}
	fm.Cookies = ""
	want = []string{"-protocol_whitelist", "https,tls,tcp", "-tls_verify", "1", "-headers", headers, "-i", fm.URL}
	if got := inputArgs(fm); !slices.Equal(got, want) {
		t.Errorf("inputArgs without cookies =\n%q, want\n%q", got, want)
	}
	// A cookie yt-dlp gave no domain is kept to the format's own host.
	fm = format{URL: "https://V.CDN.test:8443/x.mp4", Cookies: "a=1"}
	want = []string{"-protocol_whitelist", "https,tls,tcp", "-tls_verify", "1", "-cookies", "a=1; path=/; domain=v.cdn.test;", "-i", fm.URL}
	if got := inputArgs(fm); !slices.Equal(got, want) {
		t.Errorf("inputArgs =\n%q, want\n%q", got, want)
	}

	// Through Fetch: ffprobe and the remux get the cookies with each of their inputs.
	limit := int64(2_000_000)
	srv := newServer(t, map[string][]byte{"/prog.mp4": make([]byte, limit+1)})
	var answer map[string]any
	if err := json.Unmarshal([]byte(infoJSON(srv.URL, true)), &answer); err != nil {
		t.Fatal(err)
	}
	for _, f := range answer["formats"].([]any) {
		f.(map[string]any)["cookies"] = fixtureCookies
	}
	withCookies, _ := json.Marshal(answer)
	tools := &fakeTools{info: string(withCookies), secs: "10.0\n", remuxed: []byte("remuxed")}
	f := newTestFetcher(t, tools, true)
	if _, err := f.Fetch(context.Background(), "https://instagram.com/reel/x", limit); err != nil {
		t.Fatal(err)
	}
	for name, inputs := range map[string]int{"ffprobe": 1, "ffmpeg": 2} {
		ran := tools.ran(name)
		if len(ran) != 1 {
			t.Fatalf("%s ran %d times", name, len(ran))
		}
		n := 0
		for i, a := range ran[0] {
			if strings.Contains(strings.ToLower(a), "cookie:") || a != fixtureFFmpegCookies && strings.Contains(a, "aB/cD+eF") {
				t.Errorf("%s got the cookies outside -cookies, in %q", name, a)
			}
			if a == "-cookies" {
				n++
				if ran[0][i+1] != fixtureFFmpegCookies || ran[0][i+2] != "-i" {
					t.Errorf("%s got -cookies %q then %q, want the cookies right before -i", name, ran[0][i+1], ran[0][i+2])
				}
			}
		}
		if n != inputs {
			t.Errorf("%s got -cookies %d times, want once for each of its %d inputs", name, n, inputs)
		}
	}

	t.Run("a re-encode", func(t *testing.T) {
		// A re-encode reads its source the same way: the cookies in -cookies, right before -i.
		tools := &fakeTools{info: fixture(t, "tiktok_single_h264", fixtureCDN), secs: "111.0\n", remuxed: []byte("re-encoded")}
		f := newTestFetcher(t, tools, true)
		_, err := f.Fetch(context.Background(), tiktokVideo, 8<<20)
		var offer Reencoder
		if !errors.As(err, &offer) {
			t.Fatalf("Fetch() = %v, want an offer to re-encode", err)
		}
		if _, err := offer.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
		ff, probe := tools.ran("ffmpeg"), tools.ran("ffprobe")
		if len(ff) != 1 || len(probe) != 1 {
			t.Fatalf("ffmpeg ran %d times and ffprobe %d, want once each", len(ff), len(probe))
		}
		n := 0
		for i, a := range ff[0] {
			if strings.Contains(strings.ToLower(a), "cookie:") || a != fixtureFFmpegCookies && strings.Contains(a, "aB/cD+eF") {
				t.Errorf("ffmpeg got the cookies outside -cookies, in %q", a)
			}
			if a == "-cookies" {
				n++
				if ff[0][i+1] != fixtureFFmpegCookies || ff[0][i+2] != "-i" {
					t.Errorf("ffmpeg got -cookies %q then %q, want the cookies right before -i", ff[0][i+1], ff[0][i+2])
				}
			}
		}
		if n != 1 {
			t.Errorf("ffmpeg got -cookies %d times, want once for its one input", n)
		}
		// What came out is a file on disk: ffprobe reads it without cookies or headers.
		if slices.Contains(probe[0], "-cookies") || slices.Contains(probe[0], "-headers") || slices.Contains(probe[0], "-protocol_whitelist") {
			t.Errorf("ffprobe ran as %q on the file that came out, want no network options", probe[0])
		}
	})
}

func TestInputArgsDropsHeaderInjection(t *testing.T) {
	fm := format{URL: "https://v.cdn.test/x.mp4", Headers: map[string]string{
		"Referer":      "r",
		"X-Value":      "ok\r\nEvil: 1",
		"X-Key\nEvil":  "1",
		"X-Bare-CR":    "a\rb",
		"X-Bare-LF\n":  "",
		"COOKIE":       "a=1",
		"X-Fine-Value": "kept, with: a colon",
	}}
	want := []string{"-protocol_whitelist", "https,tls,tcp", "-tls_verify", "1", "-headers", "Referer: r\r\nX-Fine-Value: kept, with: a colon\r\n", "-i", fm.URL}
	if got := inputArgs(fm); !slices.Equal(got, want) {
		t.Errorf("inputArgs =\n%q, want\n%q", got, want)
	}
	delete(fm.Headers, "Referer")
	delete(fm.Headers, "X-Fine-Value")
	want = []string{"-protocol_whitelist", "https,tls,tcp", "-tls_verify", "1", "-i", fm.URL}
	if got := inputArgs(fm); !slices.Equal(got, want) {
		t.Errorf("inputArgs with nothing left to send =\n%q, want no -headers at all:\n%q", got, want)
	}
}

func TestErrorsHoldNoCookieOrAddress(t *testing.T) {
	// clean fails the test if text holds a cookie's value or any part of a signed address.
	clean := func(t *testing.T, text string) {
		t.Helper()
		for _, secret := range append([]string{"made-up-signature", "sig=", "://", ".mp4"}, cookieValues...) {
			if strings.Contains(text, secret) {
				t.Errorf("%q holds %q", text, secret)
			}
		}
	}
	cleanErr := func(t *testing.T, err error) {
		t.Helper()
		if err == nil {
			t.Fatal("no error")
		}
		for _, verb := range []string{"%v", "%+v", "%s", "%q", "%#v"} {
			clean(t, fmt.Sprintf(verb, err))
		}
	}
	signed := func(base string) format {
		return format{ID: "v", URL: base + "/v.mp4?sig=made-up-signature", Protocol: "https", Cookies: fixtureCookies}
	}

	t.Run("403", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "no", http.StatusForbidden)
		}))
		defer srv.Close()
		_, err := New(Tools{}).download(context.Background(), signed(srv.URL), 100)
		cleanErr(t, err)
		if !strings.Contains(err.Error(), "403") {
			t.Errorf("download error = %v, want the 403", err)
		}
	})
	t.Run("a server with words of its own for its status", func(t *testing.T) {
		// What follows the number is the server's to choose, and as long as it likes.
		for status, want := range map[string]string{
			"403 no: https://cdn.test/v.mp4?sig=made-up-signature " + strings.Repeat("x", 5000): "download: 403 Forbidden",
			"599 sid=1%7Cabc%7Cdef": "download: 599",
		} {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, buf, err := w.(http.Hijacker).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				defer conn.Close()
				buf.WriteString("HTTP/1.1 " + status + "\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
				buf.Flush()
			}))
			_, err := New(Tools{}).download(context.Background(), signed(srv.URL), 100)
			srv.Close()
			cleanErr(t, err)
			if err.Error() != want {
				t.Errorf("download error = %.200q, want %q", err, want)
			}
		}
	})
	t.Run("network error", func(t *testing.T) {
		srv := httptest.NewServer(http.NotFoundHandler())
		srv.Close() // connection refused
		_, err := New(Tools{}).download(context.Background(), signed(srv.URL), 100)
		cleanErr(t, err)
	})
	t.Run("an address with white space in it", func(t *testing.T) {
		// A tool's error ends with the address it couldn't open, and only what comes before the white
		// space is recognized as one. Such an address isn't a file's: nothing is asked of it, by Go
		// or by a tool. The tools here answer the way ffprobe does.
		for _, path := range []string{
			"/v.mp4?a=1 sig=made-up-signature", "/v 1.mp4?sig=made-up-signature", "/v.mp4?a=1\tsig=made-up-signature",
			"/v.mp4?a=1\nsig=made-up-signature", "/v.mp4?a=1\rsig=made-up-signature", "/v.mp4?a=1\fsig=made-up-signature",
			"/v.mp4?a=1\x00sig=made-up-signature", "/v.mp4?a=1\x7fsig=made-up-signature", "/v.mp4?sig=made-up-signature ",
		} {
			srv := newServer(t, nil)
			rendition := map[string]any{"format_id": "v", "url": srv.URL + path, "protocol": "https", "vcodec": "avc1.64001f", "acodec": "none", "tbr": 500}
			sound := map[string]any{"format_id": "a", "url": srv.URL + "/a.mp4", "protocol": "https", "vcodec": "none", "acodec": "mp4a.40.2", "tbr": 128}
			for name, formats := range map[string][]any{"a rendition": {rendition, sound}, "a whole file": {map[string]any{"format_id": "w", "url": srv.URL + path, "protocol": "https"}}} {
				answer, err := json.Marshal(map[string]any{"id": "x", "formats": formats})
				if err != nil {
					t.Fatal(err)
				}
				tools := &fakeTools{info: string(answer)}
				tools.probeFn = func(_ context.Context, args []string) (string, error) {
					return "", errors.New("ffprobe: exit status 1: " + lastLine(args[len(args)-1]+": Server returned 403 Forbidden (access denied)\n"))
				}
				tools.ffmpegFn = func(_ context.Context, args []string) error {
					return errors.New("ffmpeg: exit status 1: " + lastLine(strings.Join(args, " ")))
				}
				f := newTestFetcher(t, tools, true)
				_, err = f.Fetch(context.Background(), "https://video.example/v/1", 20<<20)
				cleanErr(t, err)
				if !errors.Is(err, ErrNoVideo) {
					t.Errorf("%s at %q: Fetch() = %v, want ErrNoVideo", name, path, err)
				}
				noTools(t, tools)
				if len(srv.paths) != 0 {
					t.Errorf("%s at %q: requests for %q, want none", name, path, srv.paths)
				}
			}
		}
		for addr, want := range map[string]bool{
			"https://cdn.test/v.mp4?sig=s": true, "http://cdn.test/v.mp4": true, "https://cdn.test/v%201.mp4": true,
			"https://cdn.test/v 1.mp4": false, "https://cdn.test/v.mp4\n": false, " https://cdn.test/v.mp4": false, "ftp://cdn.test/v.mp4": false,
		} {
			if got := (format{URL: addr, Protocol: "https"}).direct(); got != want {
				t.Errorf("direct() of %q = %v, want %v", addr, got, want)
			}
		}
	})
	t.Run("cancelled", func(t *testing.T) {
		srv := httptest.NewServer(http.NotFoundHandler())
		defer srv.Close()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := New(Tools{}).download(ctx, signed(srv.URL), 100)
		cleanErr(t, err)
		if !errors.Is(err, context.Canceled) {
			t.Errorf("download error = %v, want it to still be the cancellation", err)
		}
	})
	t.Run("the twin fails too", func(t *testing.T) {
		srv := httptest.NewServer(http.NotFoundHandler())
		srv.Close()
		answer := strings.ReplaceAll(fixture(t, "tiktok_ladder", srv.URL), `.mp4"`, `.mp4?sig=made-up-signature"`)
		f := newTestFetcher(t, &fakeTools{info: answer}, true)
		_, err := f.Fetch(context.Background(), tiktokVideo, 20<<20)
		cleanErr(t, err)
	})
	t.Run("a redirect to an address that doesn't parse", func(t *testing.T) {
		// Go's client quotes the Location it can't parse, twice.
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", "https://cdn two.test/w.mp4?sig=made-up-signature")
			w.WriteHeader(http.StatusFound)
		}))
		defer srv.Close()
		_, err := New(Tools{}).download(context.Background(), signed(srv.URL), 100)
		cleanErr(t, err)
		if !strings.Contains(err.Error(), "Location") || strings.Contains(err.Error(), "cdn two") {
			t.Errorf("download error = %v, want the bad Location reported without it", err)
		}
	})
	t.Run("a share link that leads off the site", func(t *testing.T) {
		for _, location := range []string{
			"https://evil.example/w.mp4?sig=made-up-signature",
			"https://cdn two.test/w.mp4?sig=made-up-signature", // and doesn't parse
			"http://www.facebook.com/w.mp4?sig=made-up-signature",
		} {
			tools := &fakeTools{}
			f := newTestFetcher(t, tools, true)
			f.redirects = &fakeRedirects{location: location}
			_, err := f.Fetch(context.Background(), shareLink, 20<<20)
			cleanErr(t, err)
			if len(tools.commands) != 0 {
				t.Errorf("%q ran for a share link that leads off the site", tools.commands)
			}
		}
	})
	t.Run("a share link whose request fails", func(t *testing.T) {
		f := newTestFetcher(t, &fakeTools{}, true)
		f.redirects = &fakeRedirects{err: &url.Error{Op: "Get", URL: shareAsked + "?sig=made-up-signature",
			Err: errors.New(`proxyconnect tcp: dial "https://proxy.test/w.mp4?sig=made-up-signature": refused`)}}
		_, err := f.Fetch(context.Background(), shareLink, 20<<20)
		cleanErr(t, err)
	})
	t.Run("a share link's redirect that doesn't parse, from a server", func(t *testing.T) {
		// A client would refuse this Location and quote it. The one request reads it as text.
		const location = "https://cdn two.test/w.mp4?sig=made-up-signature"
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", location)
			w.WriteHeader(http.StatusFound)
		}))
		defer srv.Close()
		loc, err := New(Tools{}).location(context.Background(), srv.URL+"/share/r/MadeUpCode1/")
		if err != nil || loc != location {
			t.Fatalf("location = %q, %v; want the Location as it came", loc, err)
		}
		if target, ok := redirectTarget(shareAsked, loc); ok {
			t.Errorf("redirectTarget = %q, want it refused", target)
		}
	})
	t.Run("a share link's server that's gone", func(t *testing.T) {
		srv := httptest.NewServer(http.NotFoundHandler())
		srv.Close() // connection refused
		_, err := New(Tools{}).location(context.Background(), srv.URL+"/share/r/MadeUpCode1/?sig=made-up-signature")
		cleanErr(t, err)
	})
	t.Run("a tool quoting its cookies option", func(t *testing.T) {
		// ffmpeg quotes an option's value when it can't set it, each cookie on a line of its own.
		value := fixtureFFmpegCookies
		for _, stderr := range []string{
			"[https @ 0x1] Unable to parse \"cookies\" option value \"" + value + "\"\n[https @ 0x1] Error setting option cookies to value " + value + ".\n[in#0 @ 0x2] Error opening input: Invalid argument\n",
			"[https @ 0x1] Error setting option cookies to value " + value + ".\n",
			"Error setting option COOKIES to value " + value,
		} {
			clean(t, lastLine(stderr))
		}
		// The usual complaint keeps its start.
		got := lastLine("WARNING: something\nERROR: [Instagram] AbC: Requested content is not available, rate-limit reached or login required. Use --cookies, --cookies-from-browser, --username and --password")
		if !strings.HasPrefix(got, "ERROR: [Instagram] AbC: Requested content is not available") || strings.Contains(got, "cookies") {
			t.Errorf("lastLine = %q, want the error up to its talk of cookies", got)
		}
		// However much the tool goes on to say: only the end of its output is kept, and when the
		// mention of the cookies isn't in it any more, nothing of the output is used.
		for _, more := range []string{"", "\n" + strings.Repeat("[h264 @ 0x3] error while decoding MB 4 1\n", 4*maxStderr/40)} {
			for _, stderr := range []string{
				"[https @ 0x1] Error setting option cookies to value " + value + "." + more + "\n" + value + "\n",
				strings.Repeat("x", maxStderr-10) + " Error setting option cookies to value " + value + "." + more + "\n" + value,
			} {
				tail := &stderrTail{max: maxStderr}
				for len(stderr) > 0 { // in pieces, as a pipe hands it over
					n := min(len(stderr), 4096)
					tail.Write([]byte(stderr[:n]))
					stderr = stderr[n:]
				}
				clean(t, lastLine(tail.text()))
			}
		}
	})
	t.Run("an offer to re-encode", func(t *testing.T) {
		// The offer takes the source's signed address and its cookies to ffmpeg, and prints neither
		// whatever the verb: its fields are the reason, a number and a func.
		answer := strings.ReplaceAll(fixture(t, "tiktok_single_h264", fixtureCDN), `.mp4"`, `.mp4?sig=made-up-signature"`)
		tools := &fakeTools{info: answer, secs: "50.0\n", remuxed: []byte("re-encoded")}
		f := newTestFetcher(t, tools, true)
		_, err := f.Fetch(context.Background(), tiktokVideo, 8<<20)
		var offer Reencoder
		if !errors.As(err, &offer) {
			t.Fatalf("Fetch() = %v, want an offer to re-encode", err)
		}
		cleanErr(t, err)
		clean(t, fmt.Sprintf("%d", err)) // no verb for text: fmt prints the fields themselves
		// Nor do the errors of taking it: a video that came out cut short, an encode that's stopped.
		_, err = offer.Run(context.Background())
		cleanErr(t, err)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		tools.ffErr = errors.New("ffmpeg: signal: killed: ")
		_, err = offer.Run(ctx)
		cleanErr(t, err)
		// ffmpeg did get both: they're what the offer keeps to itself.
		if args := strings.Join(tools.ran("ffmpeg")[0], " "); !strings.Contains(args, "?sig=made-up-signature") || !strings.Contains(args, "aB/cD+eF==") {
			t.Errorf("ffmpeg ran without the signed address or the cookies:\n%s", args)
		}
	})
}

func TestStderrTail(t *testing.T) {
	write := func(max int, chunks ...string) *stderrTail {
		t.Helper()
		b := &stderrTail{max: max}
		for _, c := range chunks {
			if n, err := b.Write([]byte(c)); n != len(c) || err != nil {
				t.Fatalf("Write = %d, %v; want all %d bytes taken", n, err, len(c))
			}
		}
		return b
	}
	// What fits is kept whole.
	if got := write(100, "frame=1\n", "boom\n").text(); got != "frame=1\nboom\n" {
		t.Errorf("text = %q, want all of it", got)
	}
	if got := write(13, "frame=1\nboom\n").text(); got != "frame=1\nboom\n" {
		t.Errorf("text = %q, want all of it: it's exactly what fits", got)
	}
	// Of more, the end is kept, from the start of a line, however it was written.
	const line = "error while decoding MB\n" // 24 bytes
	all := strings.Repeat(line, 100_000) + "the last line\n"
	inPieces := func(size int) []string {
		var out []string
		for rest := all; len(rest) > 0; {
			n := min(len(rest), size)
			out, rest = append(out, rest[:n]), rest[n:]
		}
		return out
	}
	for name, chunks := range map[string][]string{"at once": {all}, "in pieces": inPieces(4096), "in odd pieces": inPieces(7)} {
		b := write(1000, chunks...)
		if cap(b.buf) > 8*1000 {
			t.Errorf("%s: %d bytes are held for the last 1000 of %d", name, cap(b.buf), len(all))
		}
		got := b.text()
		if len(got) > 1000 || len(got) < 1000-len(line) || !strings.HasPrefix(got, line) || !strings.HasSuffix(got, line+"the last line\n") {
			t.Errorf("%s: text = %d bytes, %.40q ... %q; want the last whole lines that fit 1000", name, len(got), got, got[max(len(got)-40, 0):])
		}
		if got := lastLine(got); got != "the last line" {
			t.Errorf("%s: lastLine = %q", name, got)
		}
	}
	// A line that lost its start is left out: half an address isn't recognized as one.
	const signed = "https://cdn.test/v.mp4?sig=made-up-signature-" // 45 bytes
	if got := write(64, "x\n", signed+strings.Repeat("s", 30)+": Server returned 403\n", "Error opening input\n").text(); got != "Error opening input\n" {
		t.Errorf("text = %q, want the whole lines only", got)
	}
	if got := write(40, signed+": Server returned 403 Forbidden\n").text(); got != "" {
		t.Errorf("text = %q, want nothing of a line that doesn't fit", got)
	}
	if got := write(40, signed+": Server returned 403 Forbidden").text(); got != "" {
		t.Errorf("text = %q, want nothing of a line that doesn't fit", got)
	}

	// lastLine ends the output where cookies are first mentioned. When that mention is gone, what
	// comes after it may still be there, so none of the output is used. The mention may be in what
	// was dropped, lie across the cut, or be in the line that lost its start.
	const mention = "set option cookies to value\n" // 28 bytes
	const secret = "sid=SECRET;\n"                  // 12 bytes
	for max := len(secret); max < len(mention)+len(secret); max++ {
		if got := write(max, mention, secret).text(); got != "" {
			t.Errorf("max %d: text = %q, want nothing: the mention of cookies is cut off", max, got)
		}
		if got := write(max, "Set-COOKIE: a\n", strings.Repeat("x", 3*max)+"\n", secret).text(); got != "" {
			t.Errorf("max %d: text = %q, want nothing: cookies were mentioned in what's gone", max, got)
		}
	}
	// When it's still there, lastLine does its work.
	if got := write(len(mention)+len(secret), "x\n", mention, secret).text(); got != mention+secret || lastLine(got) != "set option" {
		t.Errorf("text = %q, lastLine = %q; want the mention kept, for lastLine to end the output at", got, lastLine(got))
	}
}

func TestExecRunnerKeepsTheEndOfStderr(t *testing.T) {
	// About 10 MB of complaints.
	const lines = 200_000
	if os.Getenv("CIABOT_TEST_STDERR") == "1" { // this test, run as the tool
		w := bufio.NewWriter(os.Stderr)
		fmt.Fprintln(w, os.Getenv("CIABOT_TEST_STDERR_FIRST"))
		for i := 0; i < lines; i++ {
			fmt.Fprintln(w, "[h264 @ 0x1] error while decoding MB 12 7, bytestream -5")
		}
		fmt.Fprintln(w, os.Getenv("CIABOT_TEST_STDERR_LAST"))
		w.Flush()
		os.Exit(3)
	}
	run := func(first, last string) (error, uint64) {
		t.Setenv("CIABOT_TEST_STDERR", "1")
		t.Setenv("CIABOT_TEST_STDERR_FIRST", first)
		t.Setenv("CIABOT_TEST_STDERR_LAST", last)
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		_, err := execRunner(context.Background(), os.Args[0], "-test.run=^TestExecRunnerKeepsTheEndOfStderr$")
		runtime.ReadMemStats(&after)
		return err, after.TotalAlloc - before.TotalAlloc
	}
	// A tool that complains about every frame: its last line is the error, and its megabytes of
	// output aren't kept to find it.
	err, allocated := run("frame=1", "Conversion failed!")
	if err == nil || !strings.HasSuffix(err.Error(), "exit status 3: Conversion failed!") {
		t.Errorf("execRunner = %v, want the tool's exit status and its last line", err)
	}
	if allocated > 4<<20 {
		t.Errorf("%d bytes were allocated to run a tool that wrote %d lines to stderr, want its end kept and no more", allocated, lines)
	}
	// One whose output began with its cookies and ends with one: nothing of what it said is used.
	err, _ = run("[https @ 0x1] Error setting option cookies to value "+fixtureFFmpegCookies+".", "chain=aB/cD+eF==; path=/; domain=.cdn.test;")
	if err == nil || !strings.HasSuffix(err.Error(), "exit status 3: ") {
		t.Errorf("execRunner = %v, want the tool's exit status and none of its output", err)
	}
	for _, secret := range cookieValues {
		if strings.Contains(err.Error(), secret) {
			t.Errorf("execRunner's error %q holds the cookie %q", err, secret)
		}
	}
}

func TestWithoutURL(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want string
	}{
		{"the request's address", &url.Error{Op: "Get", URL: "https://cdn.test/v.mp4?sig=s", Err: errors.New("EOF")}, "Get: EOF"},
		{"a quoted address inside", &url.Error{Op: "Get", URL: "https://cdn.test/v.mp4?sig=s",
			Err: fmt.Errorf("failed to parse Location header %q: %v", "https://a b/?sig=s", errors.New(`parse "https://a b/?sig=s": invalid character " " in host name`))},
			`Get: failed to parse Location header "…": parse "…": invalid character "…" in host name`},
		{"a quote inside the quoted part", fmt.Errorf("bad header %q", `x" sig=s "y`), `bad header "…"`},
		{"a quote that never closes", errors.New(`bad "https://cdn.test/v.mp4?sig=s`), `bad "…`},
		{"an address outside quotes", errors.New("proxy https://cdn.test/v.mp4?sig=s refused it"), "proxy <address> refused it"},
		{"nothing to hide", errors.New("unexpected EOF"), "unexpected EOF"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := withoutURL(tt.err).Error(); got != tt.want {
				t.Errorf("withoutURL(%v) = %q, want %q", tt.err, got, tt.want)
			}
		})
	}
	// A cancel or a deadline stays what it is, for callers that look for it.
	for _, ctxErr := range []error{context.Canceled, context.DeadlineExceeded} {
		got := withoutURL(&url.Error{Op: "Get", URL: "https://cdn.test/v.mp4?sig=s", Err: ctxErr})
		if !errors.Is(got, ctxErr) || strings.Contains(got.Error(), "cdn.test") {
			t.Errorf("withoutURL = %v, want %v without the address", got, ctxErr)
		}
	}
}

func TestToolEnvDropsTheToken(t *testing.T) {
	if os.Getenv("CIABOT_TEST_PRINT_ENV") == "1" { // this test, run as the tool
		fmt.Println(strings.Join(os.Environ(), "\n"))
		os.Exit(0)
	}
	got := toolEnv([]string{"PATH=/usr/bin", config.EnvToken + "=made-up-token", "discord_token=made-up-token", "DISCORD_TOKEN_FILE=/x", "HTTPS_PROXY=http://proxy.test", "=C:=C:\\", "EMPTY="})
	if want := []string{"PATH=/usr/bin", "DISCORD_TOKEN_FILE=/x", "HTTPS_PROXY=http://proxy.test", "=C:=C:\\", "EMPTY="}; !slices.Equal(got, want) {
		t.Errorf("toolEnv = %q, want everything but the token, in any case: %q", got, want)
	}

	// What a tool really gets: this test binary stands in for one.
	t.Setenv(config.EnvToken, "made-up-token")
	t.Setenv("CIABOT_TEST_PRINT_ENV", "1")
	out, err := execRunner(context.Background(), os.Args[0], "-test.run=^TestToolEnvDropsTheToken$")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), "made-up-token") || strings.Contains(strings.ToUpper(string(out)), config.EnvToken+"=") {
		t.Error("the tool was given the bot's token")
	}
	if !strings.Contains(string(out), "CIABOT_TEST_PRINT_ENV=1") {
		t.Errorf("the tool's environment lacks the rest of the bot's:\n%s", out)
	}
}

func TestFetchOtherCodecFallsToRenditions(t *testing.T) {
	// The whole file is HEVC, and H.264 only comes as a rendition with its sound apart.
	srv := newServer(t, nil)
	answer := func(audio bool) string {
		entry := func(id, vcodec, acodec string) string {
			return `{"format_id":"` + id + `","url":"` + srv.URL + `/` + id + `.mp4","protocol":"https","vcodec":"` + vcodec + `","acodec":"` + acodec + `","width":720,"height":1280,"tbr":800}`
		}
		formats := entry("whole", "hev1.1.6.L93.B0", "mp4a.40.2") + "," + entry("rung", "avc1.64001f", "none")
		if audio {
			formats += "," + entry("sound", "none", "mp4a.40.2")
		}
		return `{"id":"x","duration":10,"formats":[` + formats + `]}`
	}

	tools := &fakeTools{info: answer(true), remuxed: []byte("remuxed")}
	f := newTestFetcher(t, tools, true)
	v, err := f.Fetch(context.Background(), "https://video.example/v/1", 20<<20)
	if err != nil || string(v.Data) != "remuxed" || v.How != "dash 720x1280 800 kbps + audio" {
		t.Errorf("Fetch() = %+v, %v; want the H.264 rendition joined with its sound", v, err)
	}
	if len(srv.paths) != 0 {
		t.Errorf("requests for %v, want none: the whole file is HEVC", srv.paths)
	}

	tools = &fakeTools{info: answer(true)}
	f = newTestFetcher(t, tools, false)
	if _, err := f.Fetch(context.Background(), "https://video.example/v/1", 20<<20); err == nil || !strings.Contains(err.Error(), "no ffmpeg to join them") || errors.Is(err, ErrTooBig) {
		t.Errorf("Fetch() without ffmpeg = %v, want the error about joining, and no talk of size", err)
	}

	// The whole file has sound, so a rendition without any isn't the video: no silent copies.
	tools = &fakeTools{info: answer(false), remuxed: []byte("remuxed")}
	f = newTestFetcher(t, tools, true)
	if _, err := f.Fetch(context.Background(), "https://video.example/v/1", 20<<20); !errors.Is(err, ErrNoH264) || !strings.Contains(err.Error(), "no separate audio track") {
		t.Errorf("Fetch() without an audio track = %v, want ErrNoH264 and the missing audio track", err)
	}
	noTools(t, tools)
}

func TestSizeError(t *testing.T) {
	srv := newServer(t, map[string][]byte{"/v.mp4": make([]byte, 2000)})
	f := New(Tools{})
	// The server gave the size: the error has it, in the words it always had.
	_, err := f.download(context.Background(), format{URL: srv.URL + "/v.mp4"}, 1000)
	var size *sizeError
	if !errors.As(err, &size) || size.n != 2000 || !errors.Is(err, ErrTooBig) || err.Error() != "the video doesn't fit the upload limit: 2000 bytes" {
		t.Errorf("download = %v, want ErrTooBig with the 2000 bytes", err)
	}
	// It gave none: the download stopped past the limit, and nobody knows the size.
	_, err = f.download(context.Background(), format{URL: srv.URL + "/v.mp4?chunked=1"}, 1000)
	if errors.As(err, &size) || !errors.Is(err, ErrTooBig) || err.Error() != "the video doesn't fit the upload limit: over 1000 bytes" {
		t.Errorf("download without a Content-Length = %v, want ErrTooBig without a size", err)
	}
}

// facebookReel is a link to a Facebook reel, the way the bot gets it from a rule.
const facebookReel = "https://www.facebook.com/reel/1000000000000001"

// file is an MP4 in the given codec, as mp4 builds it, that ends in its format's id.
func file(fourcc, id string) []byte { return append(mp4(fourcc), id...) }

func TestFetchFacebook(t *testing.T) {
	// A reel through its share link: one request for where the link leads, then the reel like any
	// other. "hd" is the better of the two whole files, though yt-dlp lists it second.
	srv, answer := serveFixture(t, "facebook_reel")
	srv.files["/hd.mp4"], srv.files["/sd.mp4"] = file("avc1", "hd"), file("avc1", "sd")
	tools := &fakeTools{info: answer}
	f := newTestFetcher(t, tools, true)
	r := &fakeRedirects{location: "https://www.facebook.com/reel/1000000000000001/?rdid=made-up&share_url=https%3A%2F%2Fwww.facebook.com%2Fshare%2Fr%2FMadeUpCode1%2F"}
	f.redirects = r

	v, err := f.Fetch(context.Background(), shareLink, 20<<20)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(v.Data, file("avc1", "hd")) || v.How != "progressive" || v.Name != "7000000000000000007.mp4" {
		t.Errorf("video = %d bytes, %q, %q; want the hd file", len(v.Data), v.How, v.Name)
	}
	if want := []string{shareAsked}; !slices.Equal(r.addresses(), want) {
		t.Errorf("asked %v for a redirect, want %v", r.addresses(), want)
	}
	yt := tools.ran("yt-dlp")
	if len(yt) != 1 || yt[0][len(yt[0])-1] != "https://www.facebook.com/reel/1000000000000001/" || !slices.Contains(yt[0], facebookOnly) {
		t.Errorf("yt-dlp ran as %q, want the reel's page, without the tracking, and only %s", yt, facebookOnly)
	}
	if want := []string{"/hd.mp4"}; !slices.Equal(srv.paths, want) {
		t.Fatalf("requests for %v, want %v", srv.paths, want)
	}
	if h := srv.headers[0]; h.Get("User-Agent") != "Mozilla/5.0 (made up)" || h.Get("Sec-Fetch-Mode") != "navigate" || h.Get("Cookie") != "" {
		t.Errorf("headers sent = %v, want yt-dlp's and no cookie", h)
	}
	noTools(t, tools)
}

func TestFacebookPrefersHD(t *testing.T) {
	// Facebook lists "sd" before "hd" and gives neither a size, a height or a bitrate: yt-dlp's
	// ranking is all that tells them apart.
	for _, name := range []string{"facebook_reel", "facebook_no_dash"} {
		files, tooBig, refused := candidates(fixtureFormats(t, name), 20<<20)
		if len(files) != 2 || files[0].ID != "hd" || files[1].ID != "sd" || files[0].twin != nil || files[1].twin != nil || tooBig != 0 || refused {
			t.Errorf("%s: candidates = %+v, too big %d, refused %v; want hd then sd", name, files, tooBig, refused)
		}
	}

	// The ranking only breaks a tie, and only between two formats that both have one.
	ranked := func(id string, height int, tbr float64, quality ...float64) format {
		f := format{ID: id, URL: "https://cdn.test/" + id, Protocol: "https", Height: height, TBR: tbr}
		if len(quality) > 0 {
			f.Quality = &quality[0]
		}
		return f
	}
	tests := []struct {
		name string
		fs   []format
		want []string
	}{
		{"the higher rank first", []format{ranked("sd", 0, 0, -3), ranked("hd", 0, 0, -2)}, []string{"hd", "sd"}},
		{"already in order", []format{ranked("hd", 0, 0, -2), ranked("sd", 0, 0, -3)}, []string{"hd", "sd"}},
		{"three", []format{ranked("b", 0, 0, 2), ranked("c", 0, 0, 1), ranked("a", 0, 0, 3.5)}, []string{"a", "b", "c"}},
		{"equal ranks keep yt-dlp's order", []format{ranked("x", 0, 0, 1), ranked("y", 0, 0, 1)}, []string{"x", "y"}},
		{"no ranks keep yt-dlp's order", []format{ranked("0", 0, 0), ranked("1", 0, 0)}, []string{"0", "1"}},
		{"one rank alone says nothing", []format{ranked("0", 0, 0), ranked("1", 0, 0, 9)}, []string{"0", "1"}},
		{"nor the other way round", []format{ranked("0", 0, 0, -9), ranked("1", 0, 0)}, []string{"0", "1"}},
		{"the height says more", []format{ranked("low", 360, 0, 9), ranked("tall", 720, 0, 1)}, []string{"tall", "low"}},
		{"and the bitrate", []format{ranked("thin", 720, 500, 9), ranked("fat", 720, 900, 1)}, []string{"fat", "thin"}},
	}
	for _, tt := range tests {
		if got := ids(progressive(tt.fs)); !slices.Equal(got, tt.want) {
			t.Errorf("%s: progressive = %v, want %v", tt.name, got, tt.want)
		}
	}

	// Through Fetch: hd fits and is H.264, so it's the one request.
	srv, answer := serveFixture(t, "facebook_reel")
	srv.files["/hd.mp4"], srv.files["/sd.mp4"] = file("avc1", "hd"), file("avc1", "sd")
	tools := &fakeTools{info: answer}
	f := newTestFetcher(t, tools, true)
	v, err := f.Fetch(context.Background(), facebookReel, 20<<20)
	if err != nil || !bytes.Equal(v.Data, file("avc1", "hd")) || v.How != "progressive" {
		t.Fatalf("Fetch() = %v, %v; want the hd file", v, err)
	}
	if want := []string{"/hd.mp4"}; !slices.Equal(srv.paths, want) {
		t.Errorf("requests for %v, want %v", srv.paths, want)
	}
	noTools(t, tools)
}

func TestFacebookFallsToSD(t *testing.T) {
	const limit = 1 << 20
	tests := []struct {
		name, fixture string
		hd            []byte
	}{
		{"hd is too big", "facebook_reel", make([]byte, limit+1)},
		{"hd is VP9", "facebook_reel", file("vp09", "hd")},
		{"hd is AV1", "facebook_reel", file("av01", "hd")},
		{"hd is VP9 and there are no renditions", "facebook_no_dash", file("vp09", "hd")},
		{"hd is too big and there are no renditions", "facebook_no_dash", make([]byte, limit+1)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, answer := serveFixture(t, tt.fixture)
			srv.files["/hd.mp4"], srv.files["/sd.mp4"] = tt.hd, file("avc1", "sd")
			tools := &fakeTools{info: answer, secs: "10.0\n", remuxed: []byte("remuxed")}
			f := newTestFetcher(t, tools, true)
			v, err := f.Fetch(context.Background(), facebookReel, limit)
			if err != nil || !bytes.Equal(v.Data, file("avc1", "sd")) || v.How != "progressive" {
				t.Fatalf("Fetch() = %v, %v; want the sd file", v, err)
			}
			if want := []string{"/hd.mp4", "/sd.mp4"}; !slices.Equal(srv.paths, want) {
				t.Errorf("requests for %v, want %v", srv.paths, want)
			}
			noTools(t, tools)
		})
	}

	// sd doesn't fit either: nothing is posted, and none of the renditions is H.264 to join.
	for name, hd := range map[string][]byte{"too big": make([]byte, limit+1), "VP9": file("vp09", "hd")} {
		srv, answer := serveFixture(t, "facebook_reel")
		srv.files["/hd.mp4"], srv.files["/sd.mp4"] = hd, make([]byte, limit+2)
		tools := &fakeTools{info: answer, secs: "10.0\n", remuxed: []byte("remuxed")}
		f := newTestFetcher(t, tools, true)
		_, err := f.Fetch(context.Background(), facebookReel, limit)
		if !errors.Is(err, ErrTooBig) || !strings.Contains(err.Error(), fmt.Sprint(limit+2)) {
			t.Errorf("hd %s: Fetch() = %v, want ErrTooBig with sd's size", name, err)
		}
		noTools(t, tools)
	}
}

func TestFetchDropsNonH264ByHeader(t *testing.T) {
	// Instagram and Facebook name no codec for a whole file, and it isn't always H.264: the file's
	// own header says.
	t.Run("the renditions are H.264", func(t *testing.T) {
		srv := newServer(t, map[string][]byte{"/prog.mp4": mp4("hvc1")})
		tools := &fakeTools{info: infoJSON(srv.URL, true), secs: "10.0\n", remuxed: []byte("remuxed")}
		f := newTestFetcher(t, tools, true)
		v, err := f.Fetch(context.Background(), "https://www.instagram.com/reel/AbC_1-x/", 20<<20)
		if err != nil || string(v.Data) != "remuxed" || v.How != "dash 720x1280 3000 kbps + audio" {
			t.Fatalf("Fetch() = %+v, %v; want the best H.264 rendition joined with the audio", v, err)
		}
		if want := []string{"/prog.mp4", "/prog.mp4"}; !slices.Equal(srv.paths, want) {
			t.Errorf("requests for %v, want %v", srv.paths, want)
		}
	})
	t.Run("the renditions are H.264, and there's no ffmpeg", func(t *testing.T) {
		srv := newServer(t, map[string][]byte{"/prog.mp4": mp4("hvc1")})
		f := newTestFetcher(t, &fakeTools{info: infoJSON(srv.URL, true)}, false)
		_, err := f.Fetch(context.Background(), "https://www.instagram.com/reel/AbC_1-x/", 20<<20)
		if err == nil || !strings.Contains(err.Error(), "no ffmpeg to join them") || errors.Is(err, ErrTooBig) {
			t.Errorf("Fetch() = %v, want the error about joining, and no talk of size", err)
		}
	})
	t.Run("no file is H.264", func(t *testing.T) {
		for _, name := range []string{"facebook_no_dash", "facebook_reel"} { // the reel's renditions are AV1
			srv, answer := serveFixture(t, name)
			srv.files["/hd.mp4"], srv.files["/sd.mp4"] = file("vp09", "hd"), file("av01", "sd")
			tools := &fakeTools{info: answer, secs: "10.0\n", remuxed: []byte("remuxed")}
			f := newTestFetcher(t, tools, true)
			_, err := f.Fetch(context.Background(), facebookReel, 20<<20)
			if !errors.Is(err, ErrNoH264) || errors.Is(err, ErrTooBig) || errors.Is(err, ErrNoVideo) {
				t.Errorf("%s: Fetch() = %v, want ErrNoH264", name, err)
			}
			if want := []string{"/hd.mp4", "/sd.mp4"}; !slices.Equal(srv.paths, want) {
				t.Errorf("%s: requests for %v, want %v", name, srv.paths, want)
			}
			noTools(t, tools)
		}
	})
	t.Run("only where yt-dlp names no codec", func(t *testing.T) {
		// A codec yt-dlp names is taken at its word, as before.
		srv := newServer(t, map[string][]byte{"/v.mp4": mp4("hvc1")})
		info := `{"id":"x","formats":[{"format_id":"v","url":"` + srv.URL + `/v.mp4","protocol":"https","vcodec":"h264","acodec":"aac"}]}`
		f := newTestFetcher(t, &fakeTools{info: info}, true)
		v, err := f.Fetch(context.Background(), "https://video.example/v/1", 20<<20)
		if err != nil || !bytes.Equal(v.Data, mp4("hvc1")) {
			t.Errorf("Fetch() = %v, %v; want the file yt-dlp calls H.264", v, err)
		}
	})
}

func TestFetchKeepsUnreadableHeader(t *testing.T) {
	// A file whose header doesn't say is posted, as every file was before the header was read.
	whole := mp4("hvc1")
	tests := []struct {
		name string
		data []byte
	}{
		{"not an MP4", []byte("the whole video")},
		{"an MP4 cut in its header", whole[:len(whole)-40]},
		{"an MP4 with sound alone", bytes.Join([][]byte{ftyp, box("moov", track("soun", "mp4a"))}, nil)},
		{"H.264", mp4("avc1")},
		{"H.264 with its parameters in the stream", mp4("avc3")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if codec, ok := videoCodec(tt.data); ok && !isH264(codec) {
				t.Fatalf("videoCodec = %q: this file's header does say", codec)
			}
			srv := newServer(t, map[string][]byte{"/prog.mp4": tt.data})
			tools := &fakeTools{info: infoJSON(srv.URL, true), secs: "10.0\n", remuxed: []byte("remuxed")}
			f := newTestFetcher(t, tools, true)
			v, err := f.Fetch(context.Background(), "https://www.instagram.com/reel/AbC_1-x/", 20<<20)
			if err != nil || !bytes.Equal(v.Data, tt.data) || v.How != "progressive" {
				t.Fatalf("Fetch() = %+v, %v; want the file as it is", v, err)
			}
			if len(srv.paths) != 1 {
				t.Errorf("requests for %v, want one", srv.paths)
			}
			noTools(t, tools)
		})
	}
}
