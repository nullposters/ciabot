package media

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func str(s string) *string { return &s }

// server serves files by path, and records the headers it got.
type server struct {
	*httptest.Server
	mu      sync.Mutex
	files   map[string][]byte
	headers []http.Header
}

func newServer(t *testing.T, files map[string][]byte) *server {
	s := &server{files: files}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.headers = append(s.headers, r.Header.Clone())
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

// fakeTools records commands and answers yt-dlp with info, ffprobe with secs, and ffmpeg by writing
// remuxed to its output file.
type fakeTools struct {
	info     string
	secs     string
	remuxed  []byte
	ffErr    error
	commands [][]string
}

func (f *fakeTools) run(_ context.Context, name string, args ...string) ([]byte, error) {
	f.commands = append(f.commands, append([]string{name}, args...))
	switch name {
	case "yt-dlp":
		return []byte(f.info), nil
	case "ffprobe":
		return []byte(f.secs), nil
	case "ffmpeg":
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
	return f
}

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
	for _, want := range []string{"-i " + srv.URL + "/mid.mp4", "-i " + srv.URL + "/a.mp4", "-map 0:v:0 -map 1:a:0", "-c copy", "+faststart", "-protocol_whitelist https,tls,tcp", "Referer: https://www.instagram.com/\r\nUser-Agent: ua\r\n"} {
		if !strings.Contains(args, want) {
			t.Errorf("ffmpeg args lack %q:\n%s", want, args)
		}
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
			f.MinShortSide = 0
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
		{ID: "hi", TBR: 3000, Width: 720, Height: 1280},
		{ID: "mid", TBR: 1000, Width: 720, Height: 1280},
		{ID: "lo", TBR: 100, Width: 240, Height: 426},
	}
	audio := &format{TBR: 128}
	tests := []struct {
		secs    float64
		limit   int64
		minSide int
		want    string // "": none fits
	}{
		{10, 10 << 20, 320, "hi"},  // hi: 4.1 MB
		{60, 10 << 20, 320, "mid"}, // hi: 24.6 MB, mid: 8.9 MB
		{300, 10 << 20, 320, ""},   // mid: 44 MB; lo fits but is under 320 px
		{300, 10 << 20, 0, "lo"},   // lo: 9.0 MB
		{600, 10 << 20, 0, ""},     // lo: 18 MB
	}
	for _, tt := range tests {
		got, ok := pickRung(video, audio, tt.secs, tt.limit, tt.minSide)
		if ok != (tt.want != "") || got.ID != tt.want {
			t.Errorf("pickRung(%v s, %d B, %d px) = %q %v, want %q", tt.secs, tt.limit, tt.minSide, got.ID, ok, tt.want)
		}
	}
}

func TestFetchOneAtATime(t *testing.T) {
	f := New(Tools{YtDlp: "yt-dlp"})
	f.slots <- struct{}{} // a fetch in progress
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := f.Fetch(ctx, "https://instagram.com/reel/x", 1); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Fetch() while another runs = %v, want it to wait until the deadline", err)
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
