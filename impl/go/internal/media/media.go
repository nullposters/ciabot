// Package media fetches a post's video so the bot can upload it (spec section 8.8). yt-dlp finds
// the post's formats; the video is held in memory until it's posted and never kept.
//
// The usual case needs no ffmpeg: Instagram's progressive MP4 already has its audio and is already
// faststart, so it's streamed into memory as is. Only when that file is over the limit does the
// fetcher pick a smaller DASH rendition that fits and stream-copy it with the audio track into one
// MP4 (no re-encode). ffmpeg can't write a faststart MP4 to a pipe, so that remux goes through a
// temp file (in the service's private /tmp, which is RAM on a tmpfs host), deleted right away.
//
// A Fetcher doesn't limit how many fetches run at once: the caller does, since a video's memory is
// only freed once it's posted.
package media

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

var (
	// ErrNoVideo: the post has no video (a photo, say).
	ErrNoVideo = errors.New("the post has no video")
	// ErrTooBig: no version of the video fits the upload limit.
	ErrTooBig = errors.New("the video doesn't fit the upload limit")
)

// Off is the CIABOT_YTDLP value that switches uploads off.
const Off = "off"

// maxInfo caps yt-dlp's JSON answer. A post's is tens of KiB; a carousel's, a few hundred.
const maxInfo = 16 << 20

// stopGrace is how long a cancelled command gets to exit after SIGTERM before it's killed.
const stopGrace = 5 * time.Second

// Video is a fetched video, held in memory until it's posted.
type Video struct {
	// Name is the file name to upload it as, like "DgtXpWsukeY.mp4".
	Name string
	Data []byte
	// How says how it was made, for logs: "progressive" or "dash <size> <kbps> + audio".
	How string
}

// Runner runs a command and returns its stdout. exec in production; tests swap it.
type Runner func(ctx context.Context, name string, args ...string) ([]byte, error)

// Fetcher fetches videos. Create it with New; the zero value is not usable.
type Fetcher struct {
	ytdlp, ffmpeg, ffprobe string
	run                    Runner
	http                   *http.Client
	// MaxBytes caps the upload limit to bound memory (spec section 8.8, step 3, allows it).
	MaxBytes int64
	// TempDir is where the DASH remux writes its short-lived file; "" means os.TempDir().
	TempDir string
}

// Tools are the external programs the fetcher found.
type Tools struct {
	YtDlp, FFmpeg, FFprobe string
}

// FindTools looks for yt-dlp, ffmpeg and ffprobe next to the running binary, then on PATH.
// ytdlp, when not empty, is used as yt-dlp's path instead. ffmpeg and ffprobe are optional: without
// them, a video whose progressive file is too big isn't uploaded.
func FindTools(ytdlp string) (Tools, error) {
	var t Tools
	if ytdlp != "" {
		t.YtDlp = ytdlp
	} else if t.YtDlp = lookPath("yt-dlp"); t.YtDlp == "" {
		return Tools{}, errors.New("yt-dlp not found next to the binary or on PATH")
	}
	if ff, fp := lookPath("ffmpeg"), lookPath("ffprobe"); ff != "" && fp != "" {
		t.FFmpeg, t.FFprobe = ff, fp
	}
	return t, nil
}

func lookPath(name string) string {
	if exe, err := os.Executable(); err == nil {
		for _, n := range []string{name, name + ".exe"} {
			p := filepath.Join(filepath.Dir(exe), n)
			if st, err := os.Stat(p); err == nil && !st.IsDir() {
				return p
			}
		}
	}
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	return ""
}

// New returns a fetcher using the given tools.
func New(t Tools) *Fetcher {
	return &Fetcher{
		ytdlp: t.YtDlp, ffmpeg: t.FFmpeg, ffprobe: t.FFprobe,
		run:      execRunner,
		http:     &http.Client{Timeout: 2 * time.Minute, CheckRedirect: httpsRedirectsOnly},
		MaxBytes: 50 << 20,
	}
}

// httpsRedirectsOnly keeps a download that started on https from being redirected off it.
func httpsRedirectsOnly(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("too many redirects")
	}
	if via[0].URL.Scheme == "https" && req.URL.Scheme != "https" {
		return fmt.Errorf("redirected from https to %s", req.URL.Scheme)
	}
	return nil
}

func execRunner(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	stopGently(cmd)
	cmd.WaitDelay = stopGrace
	stdout := &cappedBuffer{max: maxInfo}
	var stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = stdout, &stderr
	err := cmd.Run()
	if ctx.Err() != nil {
		killGroup(cmd) // anything that ignored SIGTERM
	}
	if err == nil && stdout.over {
		err = fmt.Errorf("more than %d bytes of output", maxInfo)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w: %s", filepath.Base(name), err, lastLine(stderr.String()))
	}
	return stdout.Bytes(), nil
}

// cappedBuffer keeps the first max bytes written to it and drops the rest.
type cappedBuffer struct {
	bytes.Buffer
	max  int
	over bool
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if room := b.max - b.Len(); len(p) > room {
		b.over = true
		b.Buffer.Write(p[:max(room, 0)])
		return len(p), nil
	}
	return b.Buffer.Write(p)
}

// Version returns yt-dlp's version, to check at startup that it runs.
func (f *Fetcher) Version(ctx context.Context) (string, error) {
	out, err := f.run(ctx, f.ytdlp, "--version")
	return strings.TrimSpace(string(out)), err
}

// Fetch gets the video of the post at url, at most limit bytes (capped at MaxBytes). Errors never
// hold the video's CDN address (it's signed); they may hold url.
func (f *Fetcher) Fetch(ctx context.Context, url string, limit int64) (*Video, error) {
	if f.MaxBytes > 0 && limit > f.MaxBytes {
		limit = f.MaxBytes
	}
	info, err := f.resolve(ctx, url)
	if err != nil {
		return nil, err
	}
	name := fileName(info.ID)

	var progErr error
	prog := progressive(info.Formats)
	for _, p := range prog {
		data, err := f.download(ctx, p, limit)
		if err == nil {
			return &Video{Name: name, Data: data, How: "progressive"}, nil
		}
		progErr = err
		if !errors.Is(err, ErrTooBig) {
			break // a failed download won't go better with another copy of the same file
		}
	}

	video, audio := dash(info.Formats)
	switch {
	case len(video) == 0 && progErr != nil:
		return nil, progErr
	case len(video) == 0:
		return nil, ErrNoVideo
	case progErr != nil && !errors.Is(progErr, ErrTooBig):
		return nil, progErr
	case audio == nil && len(prog) > 0:
		// The full file may have sound that no separate track carries: no silent copies.
		return nil, fmt.Errorf("%w, and there's no separate audio track for a smaller version", progErr)
	case f.ffmpeg == "" || f.ffprobe == "":
		if progErr != nil {
			return nil, fmt.Errorf("%w, and there's no ffmpeg to make a smaller version", progErr)
		}
		return nil, errors.New("the video and audio come apart, and there's no ffmpeg to join them")
	}
	secs := info.Duration
	if secs <= 0 {
		if secs, err = f.duration(ctx, video[0]); err != nil {
			return nil, fmt.Errorf("read the duration: %w", err)
		}
	}
	rung, ok := pickRung(video, audio, secs, limit)
	if !ok {
		return nil, fmt.Errorf("%w: %.0f s is too long for %d MiB", ErrTooBig, secs, limit>>20)
	}
	data, err := f.remux(ctx, rung, audio, limit)
	if err != nil {
		return nil, err
	}
	how := fmt.Sprintf("dash %dx%d %.0f kbps", rung.Width, rung.Height, rung.TBR)
	if audio != nil {
		how += " + audio"
	}
	return &Video{Name: name, Data: data, How: how}, nil
}

// format is one entry of yt-dlp's formats.
type format struct {
	ID       string            `json:"format_id"`
	URL      string            `json:"url"`
	Protocol string            `json:"protocol"`
	Headers  map[string]string `json:"http_headers"`
	VCodec   *string           `json:"vcodec"`
	ACodec   *string           `json:"acodec"`
	Width    int               `json:"width"`
	Height   int               `json:"height"`
	TBR      float64           `json:"tbr"` // kbit/s
}

func (f format) hasVideo() bool { return f.VCodec == nil || *f.VCodec != "none" }
func (f format) hasAudio() bool { return f.ACodec == nil || *f.ACodec != "none" }
func (f format) known() bool    { return f.VCodec != nil && f.ACodec != nil }

// videoOnly: the format says it's a video stream without audio. Instagram's progressive files
// come with no video codec and acodec "none", though they hold the audio, so only a format that
// names both codecs is taken at its word.
func (f format) videoOnly() bool { return f.known() && f.hasVideo() && !f.hasAudio() }

func (f format) direct() bool {
	return (f.Protocol == "https" || f.Protocol == "http") &&
		(strings.HasPrefix(f.URL, "https://") || strings.HasPrefix(f.URL, "http://"))
}

type info struct {
	ID       string   `json:"id"`
	Duration float64  `json:"duration"`
	Formats  []format `json:"formats"`
	Entries  []info   `json:"entries"`
}

// resolve asks yt-dlp for the post's formats. A carousel comes back as a playlist: its first
// entry with a video is taken. Only sites yt-dlp knows are read (no generic extractor), and a
// playlist (a profile link, say) stops at 20 entries, a carousel's most.
func (f *Fetcher) resolve(ctx context.Context, url string) (*info, error) {
	out, err := f.run(ctx, f.ytdlp, "-J", "--no-warnings", "--no-progress", "--ignore-config",
		"--no-cache-dir", "--socket-timeout", "20", "--playlist-end", "20",
		"--use-extractors", "default,-generic", "--", url)
	if err != nil {
		return nil, err
	}
	return parseInfo(out)
}

func parseInfo(data []byte) (*info, error) {
	var in info
	if err := json.Unmarshal(data, &in); err != nil {
		return nil, fmt.Errorf("read yt-dlp's answer: %w", err)
	}
	if hasVideo(in.Formats) {
		return &in, nil
	}
	for i := range in.Entries {
		if hasVideo(in.Entries[i].Formats) {
			return &in.Entries[i], nil
		}
	}
	return nil, ErrNoVideo
}

func hasVideo(fs []format) bool {
	for _, f := range fs {
		if f.direct() && f.hasVideo() {
			return true
		}
	}
	return false
}

// progressive returns the single-file formats that hold the video with its audio, best first.
// Instagram's come with no size information, best first, so equal ones keep yt-dlp's order.
func progressive(fs []format) []format {
	var out []format
	for _, f := range fs {
		if !f.direct() || strings.HasPrefix(f.ID, "dash-") || !f.hasVideo() || f.videoOnly() {
			continue
		}
		out = append(out, f)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Height != out[j].Height {
			return out[i].Height > out[j].Height
		}
		return out[i].TBR > out[j].TBR
	})
	if len(out) > 3 {
		out = out[:3]
	}
	return out
}

// dash splits the video-only and audio-only formats: the video by bitrate, best first, and the best
// audio track (nil if there's none).
func dash(fs []format) ([]format, *format) {
	var video []format
	var audio *format
	for i, f := range fs {
		if !f.direct() || !f.known() {
			continue
		}
		switch {
		case f.hasVideo() && !f.hasAudio():
			video = append(video, f)
		case f.hasAudio() && !f.hasVideo():
			if audio == nil || f.TBR > audio.TBR {
				audio = &fs[i]
			}
		}
	}
	sort.SliceStable(video, func(i, j int) bool { return video[i].TBR > video[j].TBR })
	return video, audio
}

// pickRung returns the best video rendition whose estimated size, with the audio, fits limit.
// Renditions without a bitrate can't be estimated and are skipped. The estimate adds 5% for the
// container and bitrate swings; the remux's real size is checked too.
func pickRung(video []format, audio *format, secs float64, limit int64) (format, bool) {
	aKbps := 0.0
	if audio != nil {
		aKbps = audio.TBR
	}
	for _, v := range video {
		if v.TBR <= 0 {
			continue
		}
		if est := (v.TBR + aKbps) * 1000 / 8 * secs * 1.05; est <= float64(limit) {
			return v, true
		}
	}
	return format{}, false
}

// download streams a format into memory, refusing anything over limit.
func (f *Fetcher) download(ctx context.Context, fm format, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fm.URL, nil)
	if err != nil {
		return nil, errors.New("download: bad address")
	}
	for k, v := range fm.Headers {
		// Go decompresses on its own only if it asked for compression itself.
		if !strings.EqualFold(k, "Accept-Encoding") && !strings.EqualFold(k, "Host") {
			req.Header.Set(k, v)
		}
	}
	resp, err := f.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("download: %w", withoutURL(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download: %s", resp.Status)
	}
	if resp.ContentLength > limit {
		return nil, fmt.Errorf("%w: %d bytes", ErrTooBig, resp.ContentLength)
	}
	buf := bytes.NewBuffer(make([]byte, 0, max(resp.ContentLength, 0)))
	n, err := io.Copy(buf, io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("download: %w", withoutURL(err))
	}
	if n > limit {
		return nil, fmt.Errorf("%w: over %d bytes", ErrTooBig, limit)
	}
	return buf.Bytes(), nil
}

// withoutURL drops the request address from a *url.Error: the CDN's is signed.
func withoutURL(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return fmt.Errorf("%s: %w", ue.Op, ue.Err)
	}
	return err
}

// inputArgs are ffmpeg/ffprobe's options for one network input: https only, with yt-dlp's headers.
func inputArgs(fm format) []string {
	args := []string{"-protocol_whitelist", "https,tls,tcp"}
	if len(fm.Headers) > 0 {
		keys := make([]string, 0, len(fm.Headers))
		for k := range fm.Headers {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var b strings.Builder
		for _, k := range keys {
			b.WriteString(k + ": " + fm.Headers[k] + "\r\n")
		}
		args = append(args, "-headers", b.String())
	}
	return append(args, "-i", fm.URL)
}

func (f *Fetcher) duration(ctx context.Context, fm format) (float64, error) {
	args := append([]string{"-v", "error", "-show_entries", "format=duration", "-of", "csv=p=0"}, inputArgs(fm)...)
	out, err := f.run(ctx, f.ffprobe, args...)
	if err != nil {
		return 0, err
	}
	secs, err := strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
	if err != nil || secs <= 0 {
		return 0, fmt.Errorf("ffprobe gave %q", strings.TrimSpace(string(out)))
	}
	return secs, nil
}

// remux stream-copies a DASH video rendition and the audio track into one faststart MP4 of at most
// limit bytes. ffmpeg stops a little past limit (-fs) if the estimate was wrong, so the temp file
// stays bounded, and a file over limit is refused before it's read.
func (f *Fetcher) remux(ctx context.Context, video format, audio *format, limit int64) ([]byte, error) {
	tmp, err := os.CreateTemp(f.TempDir, "ciabot-video-*.mp4")
	if err != nil {
		return nil, err
	}
	name := tmp.Name()
	tmp.Close()
	defer os.Remove(name)

	args := []string{"-hide_banner", "-loglevel", "error", "-nostdin", "-y"}
	args = append(args, inputArgs(video)...)
	maps := []string{"-map", "0:v:0"}
	if audio != nil {
		args = append(args, inputArgs(*audio)...)
		maps = append(maps, "-map", "1:a:0")
	}
	args = append(args, maps...)
	args = append(args, "-c", "copy", "-movflags", "+faststart", "-fs", strconv.FormatInt(limit+1<<20, 10), "-f", "mp4", name)
	if _, err := f.run(ctx, f.ffmpeg, args...); err != nil {
		return nil, err
	}
	st, err := os.Stat(name)
	if err != nil {
		return nil, err
	}
	if st.Size() > limit {
		return nil, fmt.Errorf("%w: the remux came out at %d bytes", ErrTooBig, st.Size())
	}
	return os.ReadFile(name)
}

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9_-]+`)

func fileName(id string) string {
	id = unsafeName.ReplaceAllString(id, "")
	if id == "" || len(id) > 64 {
		id = "video"
	}
	return id + ".mp4"
}

var urlRe = regexp.MustCompile(`https?://\S+`)

// lastLine is the last line of a tool's error output, short, with addresses taken out: ffmpeg's
// errors quote the signed CDN address.
func lastLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		s = s[i+1:]
	}
	s = urlRe.ReplaceAllString(s, "<address>")
	if len(s) > 300 {
		s = s[:300]
	}
	return s
}
