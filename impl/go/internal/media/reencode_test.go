package media

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// offerOf is the re-encode err offers; the test fails if it offers none.
func offerOf(t *testing.T, err error) Reencoder {
	t.Helper()
	var r Reencoder
	if !errors.As(err, &r) {
		t.Fatalf("Fetch() = %v, want an offer to re-encode", err)
	}
	return r
}

// must is v, for a call that can't fail here.
func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

// noOffer fails the test if err offers a re-encode, or isn't an error at all.
func noOffer(t *testing.T, err error) {
	t.Helper()
	var r Reencoder
	if err == nil || errors.As(err, &r) {
		t.Fatalf("Fetch() = %v, want an error that offers no re-encode", err)
	}
}

// probing answers ffprobe, as fakeTools' probe: source for an address, made for a file on disk.
func probing(source, made string) func(args []string) string {
	return func(args []string) string {
		if strings.HasPrefix(args[len(args)-1], "http") {
			return source
		}
		return made
	}
}

// tempFiles are the files in f's temp folder.
func tempFiles(t *testing.T, f *Fetcher) []string {
	t.Helper()
	entries, err := os.ReadDir(f.TempDir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// tiktokLimit is an upload limit that tiktok_single_h264's one H.264 file is over.
const tiktokLimit = 8 << 20

// tiktokOffer fetches testdata's tiktok_single_h264 at tiktokLimit and returns the offer that comes
// back. The video is 111 s by yt-dlp's word and its one H.264 file 14,688,135 bytes, which costs
// no request; a re-encode is planned for 112 s, so 360p at 515 kbit/s.
func tiktokOffer(t *testing.T, tools *fakeTools) (*Fetcher, Reencoder) {
	t.Helper()
	tools.info = fixture(t, "tiktok_single_h264", fixtureCDN)
	f := newTestFetcher(t, tools, true)
	f.http = nil // any request would panic
	_, err := f.Fetch(context.Background(), tiktokVideo, tiktokLimit)
	return f, offerOf(t, err)
}

func TestEncodePlan(t *testing.T) {
	const mib = 1 << 20
	tests := []struct {
		secs              float64
		limit             int64
		v, a, long, short int // all 0: nothing worth watching fits
	}{
		{180, 20 * mib, 810, 96, 854, 480},
		{272, 20 * mib, 501, 96, 854, 480},
		{273, 20 * mib, 530, 64, 640, 360}, // 480p would get under 500 kbit/s
		{442, 20 * mib, 300, 64, 640, 360},
		{443, 20 * mib, 0, 0, 0, 0},         // 360p would get under 300
		{10, 20 * mib, 2500, 96, 854, 480},  // more room than 480p has use for
		{270, 20 * mib, 506, 96, 854, 480},  // the longest video that's tried
		{270, 50 * mib, 1419, 96, 854, 480}, // and at a boosted server's limit
		{112, 8 * mib, 515, 64, 640, 360},
		{121, 8 * mib, 472, 64, 640, 360},
		{121, 10 * mib, 576, 96, 854, 480},
		{0.5, 100_000, 1465, 96, 854, 480},
		{60, 60_000, 0, 0, 0, 0}, // less than the MP4's own tables
		{0, 20 * mib, 0, 0, 0, 0},
		{-5, 20 * mib, 0, 0, 0, 0},
	}
	for _, tt := range tests {
		v, a, long, short, ok := encodePlan(tt.secs, tt.limit)
		if ok != (tt.v != 0) || v != tt.v || a != tt.a || long != tt.long || short != tt.short {
			t.Errorf("encodePlan(%v s, %d B) = %d/%d kbps in %dx%d, %v; want %d/%d in %dx%d",
				tt.secs, tt.limit, v, a, long, short, ok, tt.v, tt.a, tt.long, tt.short)
		}
		if !ok {
			continue
		}
		// What's planned fits: the bitrates over the video's length, and the tables.
		if size := float64(v+a)*125*tt.secs + 1100*tt.secs; size > float64(tt.limit) {
			t.Errorf("encodePlan(%v s, %d B) plans %.0f bytes", tt.secs, tt.limit, size)
		}
	}

	// A length yt-dlp gave is planned a second longer; one ffprobe measured, as it is.
	cause := &sizeError{14688135}
	if to, err := encodeTarget(cause, 111, false, 8*mib); err != nil || to != (target{515, 64, 640, 360}) {
		t.Errorf("encodeTarget for yt-dlp's 111 s = %+v, %v; want the plan for 112 s", to, err)
	}
	if to, err := encodeTarget(cause, 111, true, 8*mib); err != nil || to != (target{521, 64, 640, 360}) {
		t.Errorf("encodeTarget for a measured 111 s = %+v, %v; want the plan for 111 s", to, err)
	}
	// The cap is on the video's own length, not the padded one, and a refusal still is its cause.
	if _, err := encodeTarget(cause, maxEncodeSecs, false, 50*mib); err != nil {
		t.Errorf("encodeTarget at the longest length allowed = %v, want a plan", err)
	}
	_, err := encodeTarget(cause, maxEncodeSecs+0.1, true, 50*mib)
	if !errors.Is(err, ErrTooBig) || !strings.Contains(err.Error(), "14688135 bytes, and it's too long to re-encode") {
		t.Errorf("encodeTarget past the longest length = %v, want the cause, and too long", err)
	}
	_, err = encodeTarget(ErrNoH264, 200, true, 5*mib)
	if !errors.Is(err, ErrNoH264) || !strings.Contains(err.Error(), "unwatchable") {
		t.Errorf("encodeTarget under the quality floor = %v, want the cause, and unwatchable", err)
	}
}

func TestEncodeSource(t *testing.T) {
	const most = maxEncodeSource
	whole := func(id, vcodec string, height int, tbr float64) format {
		f := format{ID: id, URL: "https://cdn.test/" + id, Protocol: "https", ACodec: str("aac"), Width: height * 9 / 16, Height: height, TBR: tbr}
		if vcodec != "" {
			f.VCodec = str(vcodec)
		}
		return f
	}
	rung := func(id, vcodec string, height int, tbr float64) format {
		f := whole(id, vcodec, height, tbr)
		f.ACodec = str("none")
		return f
	}
	sized := func(f format, size float64) format { f.Filesize = size; return f }
	noted := func(f format, note string) format { f.Note = note; return f }
	wide := func(f format, w, h int) format { f.Width, f.Height = w, h; return f }
	ranked := func(f format, q float64) format { f.Quality = &q; return f }
	called := func(f format, vcodec string) format { f.VCodec = &vcodec; return f }
	sound := format{ID: "a", URL: "https://cdn.test/a", Protocol: "https", VCodec: str("none"), ACodec: str("mp4a.40.2"), TBR: 128}
	music := format{ID: "a2", URL: "https://cdn.test/a2", Protocol: "https", VCodec: str("none"), ACodec: str("mp3"), TBR: 64}
	pairing := site{noPairing: true}

	tests := []struct {
		name  string
		fs    []format
		site  site
		sizes map[string]int64
		secs  float64
		want  string // the source's id, "+" and the audio track's when one is joined; "": none
	}{
		{name: "H.264 before a taller file in another codec",
			fs: []format{whole("hevc", "h265", 1080, 900), whole("lo", "h264", 540, 600), whole("hi", "avc1.64001f", 720, 1000)}, want: "hi"},
		{name: "a file that names no codec counts as H.264",
			fs: []format{whole("hevc", "hev1", 1080, 900), whole("0", "", 0, 0)}, want: "0"},
		{name: "a site's own name for H.264 counts as H.264",
			fs: []format{whole("hevc", "H.265", 1080, 900), whole("site", "H.264", 540, 600)}, want: "site"},
		{name: "an empty name counts as none",
			fs: []format{whole("hevc", "hev1", 1080, 900), called(whole("empty", "", 0, 0), "")}, want: "empty"},
		{name: "and so does unknown",
			fs: []format{whole("hevc", "hev1", 1080, 900), called(whole("who", "", 0, 0), "unknown")}, want: "who"},
		{name: "any codec when that's all there is",
			fs: []format{whole("vp9", "vp09.00.31.08", 720, 800), whole("av1", "av01.0.08M.08", 1080, 900)}, want: "av1"},
		{name: "yt-dlp's ranking breaks a tie",
			fs: []format{ranked(whole("sd", "", 0, 0), -3), ranked(whole("hd", "", 0, 0), -2)}, want: "hd"},
		{name: "never the watermarked copy",
			fs: []format{noted(whole("download", "h264", 0, 0), "watermarked"), whole("hevc", "h265", 720, 500)}, want: "hevc"},
		{name: "the watermarked copy alone", fs: []format{noted(whole("download", "h264", 0, 0), "Watermarked")}},

		{name: "yt-dlp's size is over the cap",
			fs: []format{sized(whole("big", "h264", 720, 0), most+1), whole("hevc", "h265", 540, 0)}, want: "hevc"},
		{name: "yt-dlp's size is at the cap", fs: []format{sized(whole("big", "h264", 720, 0), most)}, want: "big"},
		{name: "a learned size is over the cap",
			fs: []format{whole("hd", "", 0, 0), whole("sd", "", 0, 0)}, sizes: map[string]int64{"hd": most + 1, "sd": 9 << 20}, want: "sd"},
		{name: "yt-dlp's size says more than a learned one",
			fs: []format{sized(whole("v", "h264", 720, 0), 9<<20)}, sizes: map[string]int64{"v": most + 1}, want: "v"},
		{name: "the bitrate over the video's length is over the cap", // 10 Mbit/s for 200 s: 250 MB
			fs: []format{whole("fat", "h264", 1080, 10000), whole("thin", "h265", 720, 800)}, secs: 200, want: "thin"},
		{name: "the bitrate over a shorter video isn't", // 125 MB
			fs: []format{whole("fat", "h264", 1080, 10000), whole("thin", "h265", 720, 800)}, secs: 100, want: "fat"},
		{name: "a learned size says more than the bitrate",
			fs: []format{whole("fat", "h264", 1080, 10000)}, sizes: map[string]int64{"fat": 9 << 20}, secs: 200, want: "fat"},
		{name: "a bitrate without a length says nothing", fs: []format{whole("fat", "h264", 1080, 10000)}, want: "fat"},
		{name: "a size nobody knows is let through", fs: []format{whole("0", "", 0, 0)}, secs: 200, want: "0"},

		{name: "a picture over the longest side, upright",
			fs: []format{wide(whole("4k", "h264", 0, 0), 2160, 3840), whole("hevc", "h265", 720, 500)}, want: "hevc"},
		{name: "a picture over the longest side, lying",
			fs: []format{wide(whole("4k", "h264", 0, 0), 3840, 2160)}},
		{name: "a picture too wide alone", fs: []format{wide(whole("wide", "h264", 0, 0), 2560, 1440)}},
		{name: "a picture too tall alone", fs: []format{wide(whole("tall", "h264", 0, 0), 1440, 2560)}},
		{name: "a picture at the longest side", fs: []format{wide(whole("full", "h264", 0, 0), 1080, 1920)}, want: "full"},

		{name: "renditions when there's no whole file: H.264 first, with the audio track",
			fs: []format{rung("vp9", "vp09.00.31.08", 720, 800), rung("av1", "av01.0.08M.08", 1080, 900), rung("avc", "avc1.4d401e", 360, 300), music, sound}, want: "avc+a"},
		{name: "renditions in other codecs, the best one",
			fs: []format{rung("vp9", "vp09.00.31.08", 720, 800), rung("av1", "av01.0.08M.08", 1080, 900), sound}, want: "av1+a"},
		{name: "a rendition and no audio track", fs: []format{rung("vp9", "vp09.00.31.08", 720, 800)}, want: "vp9"},
		{name: "renditions under the same caps",
			fs: []format{wide(rung("4k", "av01.0.12M.08", 0, 4500), 2160, 3840), sized(rung("big", "vp09", 1080, 3000), most+1), rung("ok", "vp09", 720, 800), sound}, want: "ok+a"},
		{name: "never renditions when there's a whole file, even one that can't be read",
			fs: []format{sized(whole("big", "h264", 720, 0), most+1), rung("vp9", "vp09.00.31.08", 720, 800), sound}},
		{name: "never renditions for a site whose tracks aren't joined",
			fs: []format{rung("hevc", "h265", 720, 400), sound}, site: pairing},
		{name: "a whole file for such a site",
			fs: []format{whole("v", "h264", 720, 1000), rung("hevc", "h265", 720, 400), sound}, site: pairing, want: "v"},
		{name: "an audio track alone", fs: []format{sound}},
		{name: "nothing"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			video, audio, ok := encodeSource(tt.fs, tt.site, tt.sizes, tt.secs)
			got := video.ID
			if audio != nil {
				got += "+" + audio.ID
			}
			if ok != (tt.want != "") || got != tt.want {
				t.Errorf("encodeSource = %q, %v; want %q", got, ok, tt.want)
			}
		})
	}

	// TikTok's answers: the H.264 file, never the watermarked copy, the HEVC files or the music.
	for name, want := range map[string]string{"tiktok_single_h264": "h264_720p_1055599-0", "tiktok_long": "h264_720p_995528-0", "tiktok_hevc_first": "h264_540p_1143283-0"} {
		video, audio, ok := encodeSource(fixtureFormats(t, name), siteFor("www.tiktok.com"), nil, 100)
		if !ok || video.ID != want || audio != nil {
			t.Errorf("%s: encodeSource = %q, %v, %v; want %s alone", name, video.ID, audio, ok, want)
		}
	}
}

func TestReencodeArgs(t *testing.T) {
	tools := &fakeTools{secs: "111.0\n", remuxed: []byte("re-encoded")}
	f, offer := tiktokOffer(t, tools)
	if _, err := offer.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	ff := tools.ran("ffmpeg")
	if len(ff) != 1 {
		t.Fatalf("ffmpeg ran %d times", len(ff))
	}
	source := format{}
	for _, fm := range fixtureFormats(t, "tiktok_single_h264") {
		if fm.ID == "h264_720p_1055599-0" {
			source = fm
		}
	}
	want := slices.Concat(
		[]string{"ffmpeg", "-hide_banner", "-loglevel", "error", "-nostdin", "-y", "-threads", "1", "-rw_timeout", "20000000"},
		inputArgs(source),
		[]string{"-map", "0:v:0", "-map", "0:a:0?",
			"-vf", "scale=w='min(iw,if(gte(iw,ih),640,360))':h='min(ih,if(gte(iw,ih),360,640))':force_original_aspect_ratio=decrease:force_divisible_by=2:flags=bicubic,setsar=1,format=yuv420p",
			"-filter_threads", "1", "-fpsmax", "30",
			"-c:v", "libx264", "-preset", "veryfast", "-tune", "zerolatency", "-threads", "1",
			"-b:v", "515k", "-maxrate", "515k", "-bufsize", "1030k",
			"-c:a", "aac", "-b:a", "64k", "-ac", "2", "-map_metadata", "-1", "-sn", "-dn",
			"-movflags", "+faststart", "-fs", "8388608", "-f", "mp4"})
	got, out := ff[0][:len(ff[0])-1], ff[0][len(ff[0])-1]
	if !slices.Equal(got, want) {
		t.Errorf("ffmpeg ran as\n%q, want\n%q", got, want)
	}
	if filepath.Dir(out) != f.TempDir || !strings.HasPrefix(filepath.Base(out), "ciabot-video-") || !strings.HasSuffix(out, ".mp4") {
		t.Errorf("re-encoded to %s, want a ciabot-video-*.mp4 in %s", out, f.TempDir)
	}
	// The source is read from its address, over https alone and from the server its certificate is
	// for, with its cookies.
	if in := inputArgs(source); !slices.Equal(in[:4], []string{"-protocol_whitelist", "https,tls,tcp", "-tls_verify", "1"}) ||
		!slices.Equal(in[len(in)-4:], []string{"-cookies", fixtureFFmpegCookies, "-i", fixtureCDN + "/h264_720p_1055599-0.mp4"}) {
		t.Errorf("the source's options are %q, want https only, the certificate checked, the cookies and the address", in)
	}
	// What came out is measured as a file, without any of the options an address gets.
	probe := tools.ran("ffprobe")
	if want := []string{"ffprobe", "-v", "error", "-show_entries", "format=duration", "-of", "csv=p=0", "-i", out}; len(probe) != 1 || !slices.Equal(probe[0], want) {
		t.Errorf("ffprobe ran as %q, want once, as %q", probe, want)
	}

	// Each input gets one decoder thread and the I/O timeout of its own; a separate audio track is
	// the second input.
	video := format{ID: "v", URL: "https://cdn.test/v.mp4", Protocol: "https", VCodec: str("vp09"), ACodec: str("none")}
	audio := format{ID: "a", URL: "https://cdn.test/a.mp4", Protocol: "https", VCodec: str("none"), ACodec: str("mp4a.40.2")}
	args := encodeArgs(video, &audio, target{810, 96, 854, 480}, 20<<20, "out.mp4")
	want = []string{"-hide_banner", "-loglevel", "error", "-nostdin", "-y",
		"-threads", "1", "-rw_timeout", "20000000", "-protocol_whitelist", "https,tls,tcp", "-tls_verify", "1", "-i", "https://cdn.test/v.mp4",
		"-threads", "1", "-rw_timeout", "20000000", "-protocol_whitelist", "https,tls,tcp", "-tls_verify", "1", "-i", "https://cdn.test/a.mp4",
		"-map", "0:v:0", "-map", "1:a:0",
		"-vf", "scale=w='min(iw,if(gte(iw,ih),854,480))':h='min(ih,if(gte(iw,ih),480,854))':force_original_aspect_ratio=decrease:force_divisible_by=2:flags=bicubic,setsar=1,format=yuv420p",
		"-filter_threads", "1", "-fpsmax", "30",
		"-c:v", "libx264", "-preset", "veryfast", "-tune", "zerolatency", "-threads", "1",
		"-b:v", "810k", "-maxrate", "810k", "-bufsize", "1620k",
		"-c:a", "aac", "-b:a", "96k", "-ac", "2", "-map_metadata", "-1", "-sn", "-dn",
		"-movflags", "+faststart", "-fs", "20971520", "-f", "mp4", "out.mp4"}
	if !slices.Equal(args, want) {
		t.Errorf("encodeArgs with an audio track =\n%q, want\n%q", args, want)
	}
	// Each of the two is sent its own cookies, right before its address.
	video.Cookies, audio.Cookies = "pic=1; Domain=.cdn.test; Path=/v", fixtureCookies
	args = encodeArgs(video, &audio, target{810, 96, 854, 480}, 20<<20, "out.mp4")
	input := func(cookies, address string) []string {
		return []string{"-threads", "1", "-rw_timeout", "20000000", "-protocol_whitelist", "https,tls,tcp", "-tls_verify", "1", "-cookies", cookies, "-i", address}
	}
	if want := slices.Concat(input("pic=1; path=/v; domain=.cdn.test;", "https://cdn.test/v.mp4"), input(fixtureFFmpegCookies, "https://cdn.test/a.mp4"), []string{"-map", "0:v:0", "-map", "1:a:0"}); !slices.Equal(args[5:5+len(want)], want) {
		t.Errorf("encodeArgs with cookies on both inputs =\n%q, want after the first five\n%q", args, want)
	}
	video.Cookies, audio.Cookies = "", ""
	// A rendition with no audio track to join maps no sound at all.
	args = encodeArgs(video, nil, target{810, 96, 854, 480}, 20<<20, "out.mp4")
	if i := slices.Index(args, "-map"); i < 0 || !slices.Equal(args[i:i+3], []string{"-map", "0:v:0", "-vf"}) {
		t.Errorf("encodeArgs for a rendition alone = %q, want the picture mapped and nothing else", args)
	}
	if n := strings.Count(strings.Join(args, " "), " -i "); n != 1 {
		t.Errorf("encodeArgs for a rendition alone has %d inputs, want 1", n)
	}
	if encodeIOTimeout != 20*time.Second {
		t.Errorf("encodeIOTimeout = %v: this test spells out 20 s in microseconds", encodeIOTimeout)
	}
}

func TestReencodeRefusesOverLimit(t *testing.T) {
	for _, tt := range []struct {
		name string
		size int
		ok   bool
	}{
		{"a byte over", tiktokLimit + 1, false},
		{"what -fs leaves when it cuts", tiktokLimit + 98_235, false},
		{"the limit itself", tiktokLimit, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tools := &fakeTools{secs: "111.0\n", remuxed: make([]byte, tt.size)}
			_, offer := tiktokOffer(t, tools)
			v, err := offer.Run(context.Background())
			if tt.ok {
				if err != nil || len(v.Data) != tt.size {
					t.Fatalf("Run() = %v, %v; want the %d bytes", v, err, tt.size)
				}
				return
			}
			if v != nil || !errors.Is(err, ErrTooBig) || !strings.Contains(err.Error(), fmt.Sprintf("the re-encode came out at %d bytes", tt.size)) {
				t.Errorf("Run() = %v, %v; want ErrTooBig with the file's size", v, err)
			}
			if len(tools.ran("ffprobe")) != 0 {
				t.Error("ffprobe ran on a file that's over the limit anyway")
			}
		})
	}
}

func TestReencodeRefusesCutShort(t *testing.T) {
	// ffmpeg ends well when its source ends early, with a video that stops there. The video is 111 s
	// by yt-dlp's word: 2 s short, or 2% for a long one, is how far lengths differ on their own.
	for _, tt := range []struct {
		made string // what ffprobe says of the file that came out
		ok   bool
	}{
		{"111.03\n", true},
		{"112.4\n", true}, // yt-dlp's whole seconds, rounded down
		{"108.9\n", true}, // 2%: up to 2.22 s short
		{"108.6\n", false},
		{"64.2\n", false},
		{"0.04\n", false},
		{"N/A\n", false},
		{"", false},
	} {
		tools := &fakeTools{remuxed: []byte("re-encoded"), probe: probing("unused", tt.made)}
		_, offer := tiktokOffer(t, tools)
		v, err := offer.Run(context.Background())
		switch {
		case tt.ok && (err != nil || string(v.Data) != "re-encoded"):
			t.Errorf("a file of %q s: Run() = %v, %v; want the video", tt.made, v, err)
		case !tt.ok && (v != nil || err == nil || errors.Is(err, ErrTooBig)):
			t.Errorf("a file of %q s: Run() = %v, %v; want it refused, and not for its size", tt.made, v, err)
		}
	}
	tools := &fakeTools{remuxed: []byte("re-encoded"), probe: probing("unused", "64.2\n")}
	_, offer := tiktokOffer(t, tools)
	if _, err := offer.Run(context.Background()); err == nil || !strings.Contains(err.Error(), "the re-encode came out cut short") {
		t.Errorf("Run() = %v, want the error to say the video was cut short", err)
	}

	// A short video may be 2 s short, however little is left of it by then.
	short := `{"id":"x","duration":10,"formats":[{"format_id":"v","url":"https://cdn.test/v.mp4","protocol":"https","vcodec":"h264","acodec":"aac","filesize":3000000}]}`
	for made, ok := range map[string]bool{"8.0": true, "7.9": false} {
		tools := &fakeTools{info: short, remuxed: []byte("re-encoded"), probe: probing("unused", made)}
		f := newTestFetcher(t, tools, true)
		_, err := f.Fetch(context.Background(), "https://video.example/v/1", 1<<20)
		if _, err := offerOf(t, err).Run(context.Background()); (err == nil) != ok {
			t.Errorf("a 10 s video that came out at %s s: Run() = %v, want ok %v", made, err, ok)
		}
	}
}

func TestReencodeRemovesTempFile(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	tests := []struct {
		name  string
		ctx   context.Context
		tools *fakeTools
		ok    bool
	}{
		{name: "it worked", tools: &fakeTools{secs: "111.0\n", remuxed: []byte("re-encoded")}, ok: true},
		{name: "ffmpeg fails", tools: &fakeTools{ffErr: errors.New("ffmpeg: exit status 1: boom")}},
		{name: "ffmpeg fails after writing some of it", tools: &fakeTools{ffmpegFn: func(_ context.Context, args []string) error {
			if err := os.WriteFile(args[len(args)-1], []byte("half"), 0o600); err != nil {
				return err
			}
			return errors.New("ffmpeg: exit status 1: boom")
		}}},
		{name: "over the limit", tools: &fakeTools{secs: "111.0\n", remuxed: make([]byte, tiktokLimit+1)}},
		{name: "cut short", tools: &fakeTools{secs: "50.0\n", remuxed: []byte("re-encoded")}},
		{name: "ffprobe can't read it", tools: &fakeTools{secs: "N/A\n", remuxed: []byte("re-encoded")}},
		{name: "cancelled", ctx: cancelled, tools: &fakeTools{ffmpegFn: func(ctx context.Context, args []string) error {
			if err := os.WriteFile(args[len(args)-1], []byte("half"), 0o600); err != nil {
				return err
			}
			<-ctx.Done()
			return errors.New("ffmpeg: signal: killed: ")
		}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, offer := tiktokOffer(t, tt.tools)
			ctx := tt.ctx
			if ctx == nil {
				ctx = context.Background()
			}
			v, err := offer.Run(ctx)
			if (err == nil) != tt.ok || (v != nil) != tt.ok {
				t.Errorf("Run() = %v, %v; want ok %v", v, err, tt.ok)
			}
			ff := tt.tools.ran("ffmpeg")
			if len(ff) != 1 {
				t.Fatalf("ffmpeg ran %d times", len(ff))
			}
			if out := ff[0][len(ff[0])-1]; filepath.Dir(out) != f.TempDir {
				t.Errorf("re-encoded to %s, want a file in %s", out, f.TempDir)
			}
			if left := tempFiles(t, f); len(left) != 0 {
				t.Errorf("temp files left behind: %v", left)
			}
		})
	}
}

func TestReencodeStopsOnCancel(t *testing.T) {
	// The encode ends when its context does, as a fetch does: the runner stops the tool (its whole
	// process group, TestCancelStopsTheWholeProcessGroup), and the error says whose time it was.
	for _, tt := range []struct {
		name string
		ctx  func() (context.Context, context.CancelFunc)
		want error
	}{
		{"its time runs out", func() (context.Context, context.CancelFunc) {
			return context.WithTimeout(context.Background(), 30*time.Millisecond)
		}, context.DeadlineExceeded},
		{"the bot shuts down", func() (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(context.Background())
			time.AfterFunc(30*time.Millisecond, cancel)
			return ctx, cancel
		}, context.Canceled},
	} {
		t.Run(tt.name, func(t *testing.T) {
			started := make(chan struct{})
			tools := &fakeTools{ffmpegFn: func(ctx context.Context, _ []string) error {
				close(started)
				select {
				case <-ctx.Done():
					return errors.New("ffmpeg: signal: terminated: ")
				case <-time.After(30 * time.Second):
					return errors.New("ffmpeg was never stopped")
				}
			}}
			f, offer := tiktokOffer(t, tools)
			ctx, cancel := tt.ctx()
			defer cancel()
			begin := time.Now()
			v, err := offer.Run(ctx)
			select {
			case <-started:
			default:
				t.Fatal("ffmpeg never ran")
			}
			if v != nil || !errors.Is(err, tt.want) {
				t.Errorf("Run() = %v, %v; want %v", v, err, tt.want)
			}
			if took := time.Since(begin); took > 10*time.Second {
				t.Errorf("Run took %v to stop", took)
			}
			if len(tools.ran("ffprobe")) != 0 {
				t.Error("ffprobe ran after the encode was stopped")
			}
			if left := tempFiles(t, f); len(left) != 0 {
				t.Errorf("temp files left behind: %v", left)
			}
		})
	}
}

func TestReencodeStopsOnCancelWhileProbing(t *testing.T) {
	// The same when the time runs out, or the bot stops, while ffprobe runs: before the encode, when
	// nobody has said how long the video is, or after it, on what came out.
	stopsWith := map[string]func() (context.Context, context.CancelFunc){
		"its time runs out": func() (context.Context, context.CancelFunc) {
			return context.WithTimeout(context.Background(), 30*time.Millisecond)
		},
		"the bot shuts down": func() (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(context.Background())
			time.AfterFunc(30*time.Millisecond, cancel)
			return ctx, cancel
		},
	}
	wants := map[string]error{"its time runs out": context.DeadlineExceeded, "the bot shuts down": context.Canceled}
	// stuck is an ffprobe that never answers, and says what a stopped tool says.
	stuck := func(started chan struct{}) func(context.Context, []string) (string, error) {
		return func(ctx context.Context, _ []string) (string, error) {
			close(started)
			select {
			case <-ctx.Done():
				return "", errors.New("ffprobe: signal: terminated: ")
			case <-time.After(30 * time.Second):
				return "", errors.New("ffprobe was never stopped")
			}
		}
	}
	for name, newCtx := range stopsWith {
		t.Run("reading the source's length, "+name, func(t *testing.T) {
			limit := int64(2_000_000)
			srv := newServer(t, map[string][]byte{"/prog.mp4": make([]byte, limit+1)})
			started := make(chan struct{})
			tools := &fakeTools{info: infoJSON(srv.URL, false), remuxed: []byte("re-encoded"), probeFn: stuck(started)}
			f := newTestFetcher(t, tools, true)
			_, err := f.Fetch(context.Background(), "https://www.instagram.com/reel/AbC_1-x/", limit)
			offer := offerOf(t, err)
			ctx, cancel := newCtx()
			defer cancel()
			v, err := offer.Run(ctx)
			select {
			case <-started:
			default:
				t.Fatal("ffprobe never ran")
			}
			if v != nil || !errors.Is(err, wants[name]) {
				t.Errorf("Run() = %v, %v; want %v", v, err, wants[name])
			}
			if len(tools.ran("ffmpeg")) != 0 {
				t.Error("ffmpeg ran after the re-encode was stopped")
			}
		})
		t.Run("reading what came out, "+name, func(t *testing.T) {
			started := make(chan struct{})
			tools := &fakeTools{remuxed: []byte("re-encoded"), probeFn: stuck(started)}
			f, offer := tiktokOffer(t, tools)
			ctx, cancel := newCtx()
			defer cancel()
			v, err := offer.Run(ctx)
			select {
			case <-started:
			default:
				t.Fatal("ffprobe never ran")
			}
			if v != nil || !errors.Is(err, wants[name]) {
				t.Errorf("Run() = %v, %v; want %v", v, err, wants[name])
			}
			if len(tools.ran("ffmpeg")) != 1 || len(tools.ran("ffprobe")) != 1 {
				t.Errorf("ran %q, want the encode and one ffprobe", tools.commands)
			}
			if left := tempFiles(t, f); len(left) != 0 {
				t.Errorf("temp files left behind: %v", left)
			}
		})
	}
}

func TestReencodeMeasuresPictureAndSound(t *testing.T) {
	// A video made from a rendition and an audio track is as long as the longer of the two. When one
	// of them ends early or stalls, ffmpeg still ends well, and the file's own length says nothing:
	// the picture and the sound are each measured.
	entry := func(id, vcodec, acodec string, tbr int) string {
		return fmt.Sprintf(`{"format_id":%q,"url":"https://cdn.test/%s.mp4","protocol":"https","vcodec":%q,"acodec":%q,"tbr":%d}`, id, id, vcodec, acodec, tbr)
	}
	info := `{"id":"x","duration":30,"formats":[` + entry("hi", "vp09.00.31.08", "none", 900) + "," + entry("snd", "none", "mp4a.40.2", 128) + `]}`
	for _, tt := range []struct {
		name           string
		picture, sound string // what ffprobe says of each in the file that came out
		want           string // the error's words; "": the video is returned
	}{
		{"both whole", "30.000000\n", "29.98\n", ""},
		{"both short by what lengths differ on their own", "28.0\n", "28.4\n", ""},
		{"the picture ends early", "7.066667\n", "30.0\n", "the re-encode came out cut short: its picture is 7.1 s of 30.0"},
		{"the picture is a little too short", "27.9\n", "30.0\n", "the re-encode came out cut short: its picture is 27.9 s of 30.0"},
		{"the sound ends early", "30.0\n", "9.78\n", "the re-encode came out cut short: its sound is 9.8 s of 30.0"},
		{"the picture has no length", "N/A\n", "30.0\n", "read what came out"},
		{"the sound has no length", "30.0\n", "\n", "read what came out"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tools := &fakeTools{info: info, remuxed: []byte("re-encoded")}
			tools.probe = func(args []string) string {
				i := slices.Index(args, "-select_streams")
				switch {
				case i < 0:
					return "30.0\n" // the file as a whole: its longer part
				case args[i+1] == "v:0":
					return tt.picture
				case args[i+1] == "a:0":
					return tt.sound
				}
				return "N/A\n"
			}
			f := newTestFetcher(t, tools, true)
			f.http = nil
			_, err := f.Fetch(context.Background(), "https://video.example/v/1", 20<<20)
			v, err := offerOf(t, err).Run(context.Background())
			if tt.want == "" {
				if err != nil || string(v.Data) != "re-encoded" || v.Format != "hi+snd" {
					t.Fatalf("Run() = %+v, %v; want the video", v, err)
				}
			} else if v != nil || err == nil || !strings.Contains(err.Error(), tt.want) || errors.Is(err, ErrTooBig) {
				t.Fatalf("Run() = %+v, %v; want an error about %q", v, err, tt.want)
			}
			out := tools.ran("ffmpeg")[0]
			stream := func(which string) []string {
				return []string{"ffprobe", "-v", "error", "-select_streams", which, "-show_entries", "stream=duration", "-of", "csv=p=0", "-i", out[len(out)-1]}
			}
			probe := tools.ran("ffprobe")
			if len(probe) == 0 || !slices.Equal(probe[0], stream("v:0")) || len(probe) > 1 && !slices.Equal(probe[1], stream("a:0")) || len(probe) > 2 {
				t.Errorf("ffprobe ran as %q, want the picture's length asked for, then the sound's", probe)
			}
			if tt.want == "" && len(probe) != 2 {
				t.Errorf("ffprobe ran %d times for a video that was returned, want both measured", len(probe))
			}
			if left := tempFiles(t, f); len(left) != 0 {
				t.Errorf("temp files left behind: %v", left)
			}
		})
	}
}

func TestFetchOffersReencode(t *testing.T) {
	t.Run("a smaller version came out too big", func(t *testing.T) {
		// Instagram's shape. ffprobe measured the 10 s for the smaller version, so the re-encode is
		// planned for 10 s as they are: 1465 kbit/s into 2,000,000 bytes.
		limit := int64(2_000_000)
		srv := newServer(t, map[string][]byte{"/prog.mp4": make([]byte, limit+1)})
		tools := &fakeTools{info: infoJSON(srv.URL, true), secs: "10.0\n"}
		ffmpegs := 0
		tools.ffmpegFn = func(_ context.Context, args []string) error {
			ffmpegs++
			out := []byte("re-encoded")
			if ffmpegs == 1 {
				out = make([]byte, limit+1) // the remux
			}
			return os.WriteFile(args[len(args)-1], out, 0o600)
		}
		f := newTestFetcher(t, tools, true)
		v, err := f.Fetch(context.Background(), "https://www.instagram.com/reel/AbC_1-x/", limit)
		if v != nil || !errors.Is(err, ErrTooBig) || !strings.Contains(err.Error(), "the remux came out at 2000001 bytes (a re-encode may fit)") {
			t.Fatalf("Fetch() = %v, %v; want ErrTooBig for the remux, and the offer", v, err)
		}
		offer := offerOf(t, err)
		if offer.Seconds() != 10 {
			t.Errorf("Seconds() = %v, want the 10 s ffprobe measured", offer.Seconds())
		}
		if n := len(tools.commands); n != 3 {
			t.Fatalf("%d commands ran before the offer was taken, want yt-dlp, ffprobe and the remux: %q", n, tools.commands)
		}
		v, err = offer.Run(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if string(v.Data) != "re-encoded" || v.Name != "AbC_1-x.mp4" || v.How != "re-encoded 480p 1465 kbps" || v.Format != "0" {
			t.Errorf("video = %q, %q, %q, %q; want the first whole file re-encoded at 1465 kbit/s", v.Data, v.Name, v.How, v.Format)
		}
		ff := tools.ran("ffmpeg")
		if len(ff) != 2 {
			t.Fatalf("ffmpeg ran %d times, want the remux and the re-encode", len(ff))
		}
		args := strings.Join(ff[1], " ")
		for _, want := range []string{
			"-threads 1 -rw_timeout 20000000 -protocol_whitelist https,tls,tcp -tls_verify 1 -headers Referer: https://www.instagram.com/\r\nUser-Agent: ua\r\n -i " + srv.URL + "/prog.mp4 -map 0:v:0 -map 0:a:0? ",
			" -b:v 1465k -maxrate 1465k -bufsize 2930k ", " -b:a 96k ", " -fs 2000000 ", "),854,480))'",
		} {
			if !strings.Contains(args, want) {
				t.Errorf("ffmpeg args lack %q:\n%s", want, args)
			}
		}
		if strings.Contains(args, "-cookies") || strings.Count(args, " -i ") != 1 {
			t.Errorf("ffmpeg args have cookies, or more than the one input:\n%s", args)
		}
		if left := tempFiles(t, f); len(left) != 0 {
			t.Errorf("temp files left behind: %v", left)
		}
	})

	t.Run("TikTok's one H.264 file is too big", func(t *testing.T) {
		tools := &fakeTools{secs: "111.4\n", remuxed: []byte("re-encoded")}
		_, offer := tiktokOffer(t, tools)
		if !errors.Is(offer, ErrTooBig) || offer.Error() != "the video doesn't fit the upload limit: 14688135 bytes (a re-encode may fit)" {
			t.Errorf("the offer = %v, want ErrTooBig with the file's size", offer)
		}
		if offer.Seconds() != 111 {
			t.Errorf("Seconds() = %v, want yt-dlp's 111", offer.Seconds())
		}
		noTools(t, tools) // yt-dlp gave the length, and nothing is made before Run
		v, err := offer.Run(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		// yt-dlp's seconds are whole, so 112 are planned for: 515 kbit/s where 111 would get 521.
		if string(v.Data) != "re-encoded" || v.Name != "7000000000000000003.mp4" || v.How != "re-encoded 360p 515 kbps" || v.Format != "h264_720p_1055599-0" {
			t.Errorf("video = %q, %q, %q, %q; want the H.264 file re-encoded to 360p at 515 kbit/s", v.Data, v.Name, v.How, v.Format)
		}
		ff := tools.ran("ffmpeg")
		if len(ff) != 1 {
			t.Fatalf("ffmpeg ran %d times", len(ff))
		}
		i := slices.Index(ff[0], "-cookies")
		if i < 0 || ff[0][i+1] != fixtureFFmpegCookies || ff[0][i+2] != "-i" || ff[0][i+3] != fixtureCDN+"/h264_720p_1055599-0.mp4" {
			t.Errorf("ffmpeg ran as %q, want the H.264 file with its cookies in -cookies", ff[0])
		}
		if n := strings.Count(strings.Join(ff[0], " "), " -i "); n != 1 {
			t.Errorf("ffmpeg got %d inputs, want one: the music track is never joined", n)
		}
	})

	t.Run("nobody said how long the video is", func(t *testing.T) {
		// No smaller version needed the length and yt-dlp gave none: Fetch runs no tool for it. Run
		// asks ffprobe first, and plans for what it measured as it is: 20 s, so 681 kbit/s.
		limit := int64(2_000_000)
		srv := newServer(t, map[string][]byte{"/prog.mp4": make([]byte, limit+1)})
		answer := infoJSON(srv.URL, false)
		fetch := func(source string) (*fakeTools, Reencoder) {
			tools := &fakeTools{info: answer, remuxed: []byte("re-encoded"), probe: probing(source, "20.02\n")}
			f := newTestFetcher(t, tools, true)
			_, err := f.Fetch(context.Background(), "https://www.instagram.com/reel/AbC_1-x/", limit)
			if !errors.Is(err, ErrTooBig) || !strings.Contains(err.Error(), "no separate audio track") {
				t.Fatalf("Fetch() = %v, want ErrTooBig, and the missing audio track", err)
			}
			noTools(t, tools)
			return tools, offerOf(t, err)
		}

		tools, offer := fetch("20.0\n")
		if offer.Seconds() != 0 {
			t.Errorf("Seconds() = %v before Run, want 0", offer.Seconds())
		}
		v, err := offer.Run(context.Background())
		if err != nil || v.How != "re-encoded 480p 681 kbps" || v.Format != "0" || offer.Seconds() != 20 {
			t.Fatalf("Run() = %+v, %v, and %v s; want 20 s re-encoded at 681 kbit/s", v, err, offer.Seconds())
		}
		probe := tools.ran("ffprobe")
		if len(probe) != 2 || probe[0][len(probe[0])-1] != srv.URL+"/prog.mp4" || !slices.Contains(probe[0], "-protocol_whitelist") {
			t.Errorf("ffprobe ran as %q, want the source first, as an address, then what came out", probe)
		}
		// Run has minutes, so its ffprobe gets the I/O timeout a fetch's does without: a source that
		// stalls ends it. The rest is what any network input gets.
		const headers = "Referer: https://www.instagram.com/\r\nUser-Agent: ua\r\n"
		asked := []string{"ffprobe", "-v", "error", "-show_entries", "format=duration", "-of", "csv=p=0", "-rw_timeout", "20000000",
			"-protocol_whitelist", "https,tls,tcp", "-tls_verify", "1", "-headers", headers}
		if want := append(slices.Clone(asked), "-i", srv.URL+"/prog.mp4"); !slices.Equal(probe[0], want) {
			t.Errorf("ffprobe ran on the source as\n%q, want\n%q", probe[0], want)
		}
		// With the source's cookies, when it has any.
		var withCookies map[string]any
		if err := json.Unmarshal([]byte(answer), &withCookies); err != nil {
			t.Fatal(err)
		}
		for _, f := range withCookies["formats"].([]any) {
			f.(map[string]any)["cookies"] = fixtureCookies
		}
		plain := answer
		answer = string(must(json.Marshal(withCookies)))
		tools, offer = fetch("20.0\n")
		if _, err := offer.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
		probe = tools.ran("ffprobe")
		if want := append(slices.Clone(asked), "-cookies", fixtureFFmpegCookies, "-i", srv.URL+"/prog.mp4"); len(probe) != 2 || !slices.Equal(probe[0], want) {
			t.Errorf("ffprobe ran on a source with cookies as\n%q, want\n%q", probe, want)
		}
		if slices.Contains(probe[1], "-cookies") || slices.Contains(probe[1], "-headers") {
			t.Errorf("ffprobe ran as %q on the file that came out, want no network options", probe[1])
		}
		answer = plain

		// What it measures can still rule the re-encode out, or be unreadable.
		for source, want := range map[string]string{
			fmt.Sprint(maxEncodeSecs + 1): "too long to re-encode",
			"100.0\n":                     "unwatchable", // 2,000,000 bytes over 100 s
			"N/A\n":                       "read the duration",
		} {
			tools, offer := fetch(source)
			v, err := offer.Run(context.Background())
			if v != nil || err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("a source of %q s: Run() = %v, %v; want an error about %q", source, v, err, want)
			}
			if len(tools.ran("ffmpeg")) != 0 {
				t.Errorf("a source of %q s: ffmpeg ran", source)
			}
		}
	})

	t.Run("the video is in another codec", func(t *testing.T) {
		// One whole file, HEVC by yt-dlp's word: never posted as it is, and no request for it.
		info := `{"id":"x","duration":30,"formats":[{"format_id":"hevc","url":"https://cdn.test/hevc.mp4","protocol":"https","vcodec":"hev1.1.6.L93.B0","acodec":"mp4a.40.2","width":1080,"height":1920,"tbr":900}]}`
		tools := &fakeTools{info: info, secs: "30.0\n", remuxed: []byte("re-encoded")}
		f := newTestFetcher(t, tools, true)
		f.http = nil
		_, err := f.Fetch(context.Background(), "https://video.example/v/1", 20<<20)
		if !errors.Is(err, ErrNoH264) || errors.Is(err, ErrTooBig) {
			t.Fatalf("Fetch() = %v, want ErrNoH264", err)
		}
		v, err := offerOf(t, err).Run(context.Background())
		if err != nil || v.How != "re-encoded 480p 2500 kbps" || v.Format != "hevc" {
			t.Errorf("Run() = %+v, %v; want the HEVC file re-encoded at the most 480p gets", v, err)
		}
	})

	t.Run("renditions in another codec", func(t *testing.T) {
		// No whole file, and no H.264 rendition to copy: the best rendition is re-encoded with the
		// audio track as its sound.
		entry := func(id, vcodec, acodec string, tbr int) string {
			return fmt.Sprintf(`{"format_id":%q,"url":"https://cdn.test/%s.mp4","protocol":"https","vcodec":%q,"acodec":%q,"tbr":%d}`, id, id, vcodec, acodec, tbr)
		}
		info := `{"id":"x","duration":30,"formats":[` + entry("lo", "vp09.00.31.08", "none", 400) + "," + entry("hi", "vp09.00.31.08", "none", 900) + "," + entry("snd", "none", "mp4a.40.2", 128) + `]}`
		tools := &fakeTools{info: info, secs: "30.0\n", remuxed: []byte("re-encoded")}
		f := newTestFetcher(t, tools, true)
		f.http = nil
		_, err := f.Fetch(context.Background(), "https://video.example/v/1", 20<<20)
		if !errors.Is(err, ErrNoH264) {
			t.Fatalf("Fetch() = %v, want ErrNoH264", err)
		}
		v, err := offerOf(t, err).Run(context.Background())
		if err != nil || v.Format != "hi+snd" {
			t.Fatalf("Run() = %+v, %v; want the best rendition with the audio track", v, err)
		}
		args := strings.Join(tools.ran("ffmpeg")[0], " ")
		if !strings.Contains(args, "-i https://cdn.test/hi.mp4 -threads 1 -rw_timeout 20000000 -protocol_whitelist https,tls,tcp -tls_verify 1 -i https://cdn.test/snd.mp4 -map 0:v:0 -map 1:a:0 -vf") {
			t.Errorf("ffmpeg args lack the two inputs, mapped as picture and sound:\n%s", args)
		}

		// A TikTok link never gets that pairing: its audio track is the post's music.
		tools = &fakeTools{info: info}
		f = newTestFetcher(t, tools, true)
		_, err = f.Fetch(context.Background(), tiktokVideo, 20<<20)
		noOffer(t, err)
		if !errors.Is(err, ErrNoH264) {
			t.Errorf("Fetch() = %v, want ErrNoH264", err)
		}
	})

	t.Run("a file its own header says isn't H.264", func(t *testing.T) {
		// Facebook's shape with both whole files in other codecs: each was downloaded to find out,
		// and its size learnt that way. The re-encode reads hd again, from its address.
		srv, answer := serveFixture(t, "facebook_no_dash")
		srv.files["/hd.mp4"], srv.files["/sd.mp4"] = file("vp09", "hd"), file("av01", "sd")
		tools := &fakeTools{info: answer, secs: "5.9\n", remuxed: []byte("re-encoded")}
		f := newTestFetcher(t, tools, true)
		_, err := f.Fetch(context.Background(), facebookReel, 20<<20)
		if !errors.Is(err, ErrNoH264) {
			t.Fatalf("Fetch() = %v, want ErrNoH264", err)
		}
		v, err := offerOf(t, err).Run(context.Background())
		if err != nil || v.Format != "hd" || v.Name != "7000000000000000008.mp4" {
			t.Fatalf("Run() = %+v, %v; want hd re-encoded", v, err)
		}
		if ff := tools.ran("ffmpeg"); len(ff) != 1 || !slices.Contains(ff[0], srv.URL+"/hd.mp4") {
			t.Errorf("ffmpeg ran as %q, want hd as its source", ff)
		}
	})
}

func TestFetchNoOfferPastCaps(t *testing.T) {
	const mib = 1 << 20
	// answer is one H.264 file that yt-dlp says is size bytes, of a video secs long.
	answer := func(secs float64, size int64) string {
		return fmt.Sprintf(`{"id":"x","duration":%v,"formats":[{"format_id":"v","url":"https://cdn.test/v.mp4","protocol":"https","vcodec":"h264","acodec":"aac","width":720,"height":1280,"filesize":%d}]}`, secs, size)
	}
	fetch := func(t *testing.T, info string, limit int64, ffmpeg bool) (*fakeTools, error) {
		t.Helper()
		tools := &fakeTools{info: info}
		f := newTestFetcher(t, tools, ffmpeg)
		f.http = nil // yt-dlp gives every size here: any request would panic
		f.MaxBytes = 100 * mib
		_, err := f.Fetch(context.Background(), "https://video.example/v/1", limit)
		return tools, err
	}

	t.Run("TikTok's 367 s", func(t *testing.T) {
		tools := &fakeTools{info: fixture(t, "tiktok_long", fixtureCDN)}
		f := newTestFetcher(t, tools, true)
		f.http = nil
		_, err := f.Fetch(context.Background(), tiktokVideo, 20*mib)
		noOffer(t, err)
		if !errors.Is(err, ErrTooBig) || err.Error() != "the video doesn't fit the upload limit: 45773140 bytes, and it's too long to re-encode" {
			t.Errorf("Fetch() = %v, want ErrTooBig, and too long to re-encode", err)
		}
		noTools(t, tools)
	})
	t.Run("the longest video that's tried", func(t *testing.T) {
		// Whatever the limit: at 50 MiB there'd be bitrate to spare.
		_, err := fetch(t, answer(maxEncodeSecs, 60*mib), 50*mib, true)
		if offer := offerOf(t, err); offer.Seconds() != maxEncodeSecs {
			t.Errorf("Seconds() = %v, want %v", offer.Seconds(), maxEncodeSecs)
		}
		tools, err := fetch(t, answer(maxEncodeSecs+0.5, 60*mib), 50*mib, true)
		noOffer(t, err)
		if !errors.Is(err, ErrTooBig) || !strings.Contains(err.Error(), "too long to re-encode") {
			t.Errorf("Fetch() = %v for a video half a second past the cap, want ErrTooBig, and too long to re-encode", err)
		}
		noTools(t, tools)
	})
	t.Run("a source known to be over the size cap", func(t *testing.T) {
		_, err := fetch(t, answer(60, maxEncodeSource), 20*mib, true)
		offerOf(t, err)
		_, err = fetch(t, answer(60, maxEncodeSource+1), 20*mib, true)
		noOffer(t, err)
		if !errors.Is(err, ErrTooBig) || err.Error() != fmt.Sprintf("the video doesn't fit the upload limit: %d bytes", maxEncodeSource+1) {
			t.Errorf("Fetch() = %v, want the refusal for size as it was", err)
		}
	})
	t.Run("a picture over the longest side", func(t *testing.T) {
		_, err := fetch(t, strings.Replace(answer(60, 30*mib), `"height":1280`, `"height":1921`, 1), 20*mib, true)
		noOffer(t, err)
	})
	t.Run("the quality floor", func(t *testing.T) {
		// 20 MiB over yt-dlp's 441 s is planned for 442: 300 kbit/s, the least 360p is given. A
		// second more isn't worth watching, though the length cap would have to be lifted to see it.
		_, _, _, _, atFloor := encodePlan(442, 20*mib)
		_, _, _, _, under := encodePlan(443, 20*mib)
		if !atFloor || under {
			t.Fatalf("encodePlan at 442 and 443 s = %v, %v; want the floor between them", atFloor, under)
		}
		// Under the length cap, a smaller limit meets the floor: 5 MiB over 200 s.
		_, err := fetch(t, answer(200, 30*mib), 5*mib, true)
		noOffer(t, err)
		if !errors.Is(err, ErrTooBig) || err.Error() != "the video doesn't fit the upload limit: 31457280 bytes, and a re-encode to fit would be unwatchable" {
			t.Errorf("Fetch() = %v, want ErrTooBig, and unwatchable", err)
		}
		_, err = fetch(t, answer(100, 30*mib), 5*mib, true)
		offerOf(t, err)
	})
	t.Run("no ffmpeg", func(t *testing.T) {
		_, err := fetch(t, answer(60, 30*mib), 20*mib, false)
		noOffer(t, err)
		if !errors.Is(err, ErrTooBig) || err.Error() != "the video doesn't fit the upload limit: 31457280 bytes" {
			t.Errorf("Fetch() = %v, want the refusal for size as it was", err)
		}
	})
	t.Run("a post without a video", func(t *testing.T) {
		tools := &fakeTools{info: fixture(t, "tiktok_slideshow", fixtureCDN)}
		f := newTestFetcher(t, tools, true)
		_, err := f.Fetch(context.Background(), tiktokVideo, 20*mib)
		noOffer(t, err)
	})

	t.Run("a file dropped for its codec has its size", func(t *testing.T) {
		// A file that names no codec and no size, at 100 Mbit/s over 20 s: past the cap by that
		// estimate. It's downloaded to read its header, which says HEVC, and so its real size is
		// known: that counts, and a re-encode reads it.
		srv := newServer(t, map[string][]byte{"/v.mp4": mp4("hvc1")})
		info := `{"id":"x","duration":20,"formats":[{"format_id":"v","url":"` + srv.URL + `/v.mp4","protocol":"https","tbr":100000}]}`
		f := newTestFetcher(t, &fakeTools{info: info}, true)
		_, err := f.Fetch(context.Background(), "https://video.example/v/1", 1*mib)
		if !errors.Is(err, ErrNoH264) {
			t.Fatalf("Fetch() = %v, want ErrNoH264", err)
		}
		offerOf(t, err)
		if want := []string{"/v.mp4"}; !slices.Equal(srv.paths, want) {
			t.Errorf("requests for %v, want %v", srv.paths, want)
		}
	})

	t.Run("a chunked refusal records no size", func(t *testing.T) {
		// A file that names no size, at 100 Mbit/s over 20 s: 250 MB by that estimate, past the cap.
		// When its server says how big it really is, that counts and not the estimate. When the
		// download is cut off without a size, nobody learnt one and the estimate stands.
		const limit = 1 * mib
		srv := newServer(t, map[string][]byte{"/v.mp4": make([]byte, limit+1)})
		info := func(query string) string {
			return `{"id":"x","duration":20,"formats":[{"format_id":"v","url":"` + srv.URL + `/v.mp4` + query + `","protocol":"https","vcodec":"h264","acodec":"aac","tbr":100000}]}`
		}
		f := newTestFetcher(t, &fakeTools{info: info("")}, true)
		_, err := f.Fetch(context.Background(), "https://video.example/v/1", limit)
		var size *sizeError
		if !errors.As(err, &size) || size.n != limit+1 {
			t.Fatalf("Fetch() = %v, want the refusal with the server's size", err)
		}
		offerOf(t, err)

		f = newTestFetcher(t, &fakeTools{info: info("?chunked=1")}, true)
		_, err = f.Fetch(context.Background(), "https://video.example/v/1", limit)
		noOffer(t, err)
		if errors.As(err, &size) || err.Error() != "the video doesn't fit the upload limit: over 1048576 bytes" {
			t.Errorf("Fetch() = %v, want the refusal without a size, as it was", err)
		}
	})
}

func TestVideoFormat(t *testing.T) {
	// A video says which of yt-dlp's formats it was made from.
	t.Run("a whole file", func(t *testing.T) {
		srv := newServer(t, map[string][]byte{"/prog.mp4": []byte("the whole video")})
		f := newTestFetcher(t, &fakeTools{info: infoJSON(srv.URL, true)}, true)
		if v, err := f.Fetch(context.Background(), "https://www.instagram.com/reel/AbC_1-x/", 1<<20); err != nil || v.Format != "0" {
			t.Errorf("Fetch() = %+v, %v; want format 0", v, err)
		}
	})
	t.Run("the twin that had it", func(t *testing.T) {
		srv, answer := serveFixture(t, "tiktok_ladder")
		delete(srv.files, "/h264_540p_800567-0.mp4")
		f := newTestFetcher(t, &fakeTools{info: answer}, false)
		if v, err := f.Fetch(context.Background(), tiktokVideo, 20<<20); err != nil || v.Format != "h264_540p_800567-1" {
			t.Errorf("Fetch() = %+v, %v; want the twin's format", v, err)
		}
	})
	t.Run("a rendition and its audio track", func(t *testing.T) {
		limit := int64(2_000_000)
		srv := newServer(t, map[string][]byte{"/prog.mp4": make([]byte, limit+1)})
		f := newTestFetcher(t, &fakeTools{info: infoJSON(srv.URL, true), secs: "10.0\n", remuxed: []byte("remuxed")}, true)
		if v, err := f.Fetch(context.Background(), "https://www.instagram.com/reel/AbC_1-x/", limit); err != nil || v.Format != "dash-mid+dash-a" {
			t.Errorf("Fetch() = %+v, %v; want format dash-mid+dash-a", v, err)
		}
	})
	// A site names its formats: only what's safe in a log line is kept.
	for _, tt := range []struct {
		ids  []string
		want string
	}{
		{[]string{"hd"}, "hd"},
		{[]string{"1000000000000002v", "1000000000000001a"}, "1000000000000002v+1000000000000001a"},
		{[]string{"a b\n\"c\"", "x+y=z"}, "abc+xyz"},
		{[]string{"https://cdn.test/v.mp4?sig=s"}, "httpscdntestvmp4sigs"},
		{[]string{strings.Repeat("a", 60), "bcdefg"}, strings.Repeat("a", 60) + "+bcd"},
		{[]string{""}, ""},
	} {
		if got := formatName(tt.ids...); got != tt.want {
			t.Errorf("formatName(%q) = %q, want %q", tt.ids, got, tt.want)
		}
	}
}
