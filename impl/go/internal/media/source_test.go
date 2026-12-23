package media

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// moovLast is an MP4 whose header comes after its data.
func moovLast() []byte {
	return bytes.Join([][]byte{ftyp, box("mdat", []byte("frames")), box("moov", box("mvhd", make([]byte, 100)), track("vide", "avc1"))}, nil)
}

func TestHeaderFirst(t *testing.T) {
	big := append([]byte{0, 0, 0, 1}, "mdat"...)
	for _, tt := range []struct {
		name      string
		head      []byte
		first, ok bool
	}{
		{"header first", mp4("avc1"), true, true},
		{"header first, after some room", append(slices.Clone(ftyp), append(box("free", make([]byte, 50)), box("moov")...)...), true, true},
		{"header last", moovLast(), false, true},
		{"header last, 64-bit size", append(slices.Clone(ftyp), big...), false, true},
		{"header past what was read", append(slices.Clone(ftyp), box("free", make([]byte, 100))[:50]...), false, true},
		{"nothing", nil, false, false},
		{"a playlist", []byte("#EXTM3U\n#EXTINF:1,\nhttps://cdn.test/1.ts\n"), false, false},
		{"a page", []byte("<!doctype html><html></html>"), false, false},
		{"a list of files", []byte("ffconcat version 1.0\nfile x\n"), false, false},
		{"a box smaller than its own head", append([]byte{0, 0, 0, 4}, "ftypisom"...), false, false},
	} {
		if first, ok := headerFirst(tt.head); first != tt.first || ok != tt.ok {
			t.Errorf("%s: headerFirst = %v, %v; want %v, %v", tt.name, first, ok, tt.first, tt.ok)
		}
	}
}

func TestToolsOnlyReadVideos(t *testing.T) {
	// What a rendition's address gives has to be an MP4 before a tool sees any of it.
	limit := int64(2_000_000)
	for name, data := range map[string][]byte{
		"a playlist": []byte("#EXTM3U\n#EXTINF:1,\nhttps://cdn.test/1.ts\n"),
		"a page":     []byte("<!doctype html><html></html>"),
		"nothing":    {},
	} {
		srv := newServer(t, map[string][]byte{"/prog.mp4": make([]byte, limit+1), "/hi.mp4": data, "/mid.mp4": data, "/a.mp4": mp4("mp4a")})
		for _, secs := range []string{"", `"duration":10,`} {
			tools := &fakeTools{info: strings.Replace(infoJSON(srv.URL, true), `{`, `{`+secs, 1), secs: "10.0\n", remuxed: file("avc1", "remuxed")}
			f := newTestFetcher(t, tools, true)
			if v, err := f.Fetch(context.Background(), "https://www.instagram.com/reel/x/", limit); v != nil || !errors.Is(err, errNotVideo) {
				t.Errorf("%s: Fetch() = %v, %v; want it refused", name, v, err)
			}
			noTools(t, tools)
			if left := tempFiles(t, f); len(left) != 0 {
				t.Errorf("%s: temp files left behind: %v", name, left)
			}
		}
		// The same for a sound track.
		srv.files["/hi.mp4"], srv.files["/mid.mp4"], srv.files["/a.mp4"] = mp4("avc1"), mp4("avc1"), data
		tools := &fakeTools{info: infoJSON(srv.URL, true), secs: "10.0\n", remuxed: file("avc1", "remuxed")}
		if v, err := newTestFetcher(t, tools, true).Fetch(context.Background(), "https://www.instagram.com/reel/x/", limit); v != nil || !errors.Is(err, errNotVideo) || len(tools.ran("ffmpeg")) != 0 {
			t.Errorf("%s for a sound track: Fetch() = %v, %v; want it refused", name, v, err)
		}
	}
}

func TestSourceWithItsHeaderLast(t *testing.T) {
	// ffmpeg can't read one as it arrives, so it gets it as a file, for as long as it runs.
	limit := int64(2_000_000)
	srv := newServer(t, map[string][]byte{"/prog.mp4": make([]byte, limit+1), "/hi.mp4": moovLast(), "/mid.mp4": moovLast(), "/a.mp4": mp4("mp4a")})
	tools := &fakeTools{info: infoJSON(srv.URL, true)}
	read := func(args []string) {
		i := slices.Index(args, "-i")
		if data, err := os.ReadFile(args[i+1]); err != nil || !bytes.Equal(data, moovLast()) {
			t.Errorf("the tool's input %s = %d bytes, %v; want the source", args[i+1], len(data), err)
		}
		if !slices.Equal(args[i-4:i], []string{"-protocol_whitelist", "file", "-f", "mov"}) {
			t.Errorf("the tool ran as %q, want the input's kind named", args)
		}
	}
	tools.probe = func(args []string) string { read(args); return "10.0\n" }
	tools.ffmpegFn = func(_ context.Context, args []string) error {
		read(args)
		return os.WriteFile(args[len(args)-1], file("avc1", "remuxed"), 0o600)
	}
	f := newTestFetcher(t, tools, true)
	if v, err := f.Fetch(context.Background(), "https://www.instagram.com/reel/x/", limit); err != nil || !bytes.Equal(v.Data, file("avc1", "remuxed")) {
		t.Fatalf("Fetch() = %v, %v; want the remuxed file", v, err)
	}
	if left := tempFiles(t, f); len(left) != 0 {
		t.Errorf("temp files left behind: %v", left)
	}
}

func TestSpoolLimit(t *testing.T) {
	// A source for a temp file is at most maxSpool, whether or not its server says how big it is.
	for _, length := range []int64{maxSpool + 1, -1} {
		f := newTestFetcher(t, &fakeTools{}, true)
		f.http = &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, ContentLength: length, Header: http.Header{}, Request: r,
				Body: io.NopCloser(io.MultiReader(bytes.NewReader(moovLast()), io.LimitReader(zeros{}, maxSpool)))}, nil
		})}
		in, err := f.openInputs(context.Background(), format{URL: "https://cdn.test/v.mp4"}, nil)
		if !errors.Is(err, ErrTooBig) || in == nil {
			t.Errorf("openInputs with a length of %d = %v, want ErrTooBig", length, err)
		}
		if left := tempFiles(t, f); len(left) != 0 {
			t.Errorf("temp files left behind: %v", left)
		}
	}
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

func TestStreamStalls(t *testing.T) {
	// The server sends a header and then nothing. Without a limit on that, a job would sit there.
	stop := make(chan struct{})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write(mp4("avc1"))
		w.(http.Flusher).Flush()
		<-stop
	}))
	defer srv.Close()
	defer close(stop)
	f := localFetcher()
	f.stall = 500 * time.Millisecond
	st, err := f.openStream(context.Background(), format{URL: srv.URL + "/v.mp4"})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	start := time.Now()
	data, err := io.ReadAll(st)
	if err == nil || !bytes.Equal(data, mp4("avc1")) || time.Since(start) > 10*time.Second {
		t.Errorf("read %d bytes, %v after %v; want what was sent, then an error", len(data), err, time.Since(start))
	}
	if err := st.failed(); err == nil || !strings.Contains(err.Error(), "stalled") {
		t.Errorf("failed() = %v, want the stall", err)
	}
}

func TestSpoolStalls(t *testing.T) {
	// The same for a source on its way to a temp file, before and after its header has come.
	for name, sent := range map[string][]byte{"nothing": nil, "a header": append(mp4("avc1"), make([]byte, 2*sourceHead)...)} {
		stop := make(chan struct{})
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Write(sent)
			w.(http.Flusher).Flush()
			<-stop
		}))
		f := newTestFetcher(t, &fakeTools{}, true)
		f.stall = 500 * time.Millisecond
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		in := &inputs{}
		_, err := f.spool(ctx, in, format{URL: srv.URL + "/a.mp4"})
		if err == nil || !strings.Contains(err.Error(), "stalled") {
			t.Errorf("after %s: spool() = %v, want the stall", name, err)
		}
		in.close()
		if left := tempFiles(t, f); len(left) != 0 {
			t.Errorf("after %s: temp files left behind: %v", name, left)
		}
		cancel()
		close(stop)
		srv.Close()
	}
}

func TestStreamWaitsForASlowTool(t *testing.T) {
	// Only the server's silence counts, not the time a tool takes over what it has. And a tool that
	// stops reading early isn't a failure of the source.
	srv := newServer(t, map[string][]byte{"/v.mp4": append(mp4("avc1"), make([]byte, 4*sourceHead)...)})
	f := localFetcher()
	f.stall = 500 * time.Millisecond
	st, err := f.openStream(context.Background(), format{URL: srv.URL + "/v.mp4"})
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 2*sourceHead)
	for range 2 {
		if _, err := io.ReadFull(st, buf[:sourceHead]); err != nil {
			t.Fatal(err)
		}
		time.Sleep(f.stall + f.stall/2)
	}
	st.Close()
	if err := st.failed(); err != nil {
		t.Errorf("failed() = %v, want nil", err)
	}
}
