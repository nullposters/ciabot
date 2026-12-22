package media

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestWithFFmpeg(t *testing.T) {
	// The arguments and limits with the real programs: a smaller version, and re-encodes from each kind
	// of source.
	ffmpeg, err := exec.LookPath("ffmpeg")
	ffprobe, err2 := exec.LookPath("ffprobe")
	if err := errors.Join(err, err2); err != nil {
		t.Skip("needs ffmpeg and ffprobe: ", err)
	}
	dir := t.TempDir()
	files := map[string][]byte{}
	for name, args := range map[string]string{
		"whole.mp4": "-map 0:v -map 1:a -b:v 6000k -movflags +faststart",
		"last.mp4":  "-map 0:v -map 1:a -b:v 6000k",
		"rung.mp4":  "-map 0:v -b:v 400k -movflags +frag_keyframe+empty_moov+default_base_moof",
		"sound.mp4": "-map 1:a -movflags +frag_keyframe+empty_moov+default_base_moof",
	} {
		out := filepath.Join(dir, name)
		cmd := append(strings.Fields("-loglevel error -f lavfi -i testsrc2=size=720x1280:rate=30:duration=8 -f lavfi -i sine=duration=8 -c:v libx264 -preset ultrafast -minrate 6000k -maxrate 6000k -bufsize 6000k -pix_fmt yuv420p -c:a aac"), strings.Fields(args)...)
		if msg, err := exec.Command(ffmpeg, append(cmd, out)...).CombinedOutput(); err != nil {
			t.Skipf("ffmpeg can't make the test's videos: %v\n%s", err, msg)
		}
		data, err := os.ReadFile(out)
		if err != nil {
			t.Fatal(err)
		}
		files["/"+name] = data
	}
	srv := newServer(t, files)
	entry := func(name, vcodec, acodec string, tbr int) string {
		return fmt.Sprintf(`{"format_id":%q,"url":"%s/%s.mp4","protocol":"https","vcodec":%q,"acodec":%q,"tbr":%d}`, name, srv.URL, name, vcodec, acodec, tbr)
	}
	pair := "," + entry("rung", "avc1", "none", 400) + "," + entry("sound", "none", "mp4a", 70)
	for _, tt := range []struct{ name, formats, how string }{
		{"a smaller version", entry("whole", "avc1", "mp4a", 6000) + pair, "dash "},
		{"a re-encode", entry("whole", "avc1", "mp4a", 6000), "re-encoded "},
		{"a re-encode of a source with its header last", entry("last", "avc1", "mp4a", 6000), "re-encoded "},
		{"a re-encode of two tracks", strings.Replace(pair[1:], "avc1", "vp9", 1), "re-encoded "}, // by its name
	} {
		t.Run(tt.name, func(t *testing.T) {
			const limit = 4 << 20
			tools := &fakeTools{info: `{"id":"x","formats":[` + tt.formats + `]}`}
			f := newTestFetcher(t, tools, true)
			f.ffmpeg, f.ffprobe = ffmpeg, ffprobe
			f.run = func(ctx context.Context, tl tool, args ...string) ([]byte, error) {
				if tl.path == "yt-dlp" {
					return tools.run(ctx, tl, args...)
				}
				return execRunner(ctx, tl, args...)
			}
			v, err := f.Fetch(context.Background(), "https://www.instagram.com/reel/x/", limit)
			var offer Reencoder
			if errors.As(err, &offer) {
				v, err = offer.Run(context.Background())
			}
			if err != nil {
				t.Fatal(err)
			}
			if codec, ok := videoCodec(v.Data); !ok || !isH264(codec) || !strings.HasPrefix(v.How, tt.how) || len(v.Data) > limit || len(v.Data) < limit/20 {
				t.Errorf("video = %d bytes of %q, %q; want H.264, %s", len(v.Data), codec, v.How, tt.how)
			}
			if first, ok := headerFirst(v.Data); !first || !ok {
				t.Error("the video's header doesn't come first")
			}
			if left := tempFiles(t, f); len(left) != 0 {
				t.Errorf("temp files left behind: %v", left)
			}
		})
	}
}
