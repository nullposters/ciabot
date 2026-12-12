// Package media fetches a post's video so the bot can upload it (spec section 8.8). yt-dlp finds
// the post's formats; the video is held in memory until it's posted and never kept.
//
// The usual case needs no ffmpeg: Instagram's progressive MP4 already has its audio and is already
// faststart, so it's streamed into memory as is. Only when no such file is H.264 and under the limit
// does the fetcher pick a smaller DASH rendition that fits and stream-copy it with the audio track
// into one MP4. When there's none either, Fetch's error offers to re-encode the video to fit
// (reencode.go), which takes minutes: the caller runs it, under a time budget of its own. ffmpeg
// can't write a faststart MP4 to a pipe, so the remux and the re-encode go through a temp file (in
// the service's private /tmp, which is RAM on a tmpfs host), deleted right away.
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
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/nullposters/ciabot/impl/go/internal/config"
)

var (
	// ErrNoVideo: the post has no video (a photo, say).
	ErrNoVideo = errors.New("the post has no video")
	// ErrTooBig: no version of the video fits the upload limit.
	ErrTooBig = errors.New("the video doesn't fit the upload limit")
	// ErrNoH264: the video is there, but not as H.264, the one codec every Discord client plays.
	ErrNoH264 = errors.New("no version of the video is H.264")
)

// sizeError is ErrTooBig for a file whose size is known: yt-dlp or the file's server gave it.
type sizeError struct{ n int64 }

func (e *sizeError) Error() string { return fmt.Sprintf("%v: %d bytes", ErrTooBig, e.n) }
func (e *sizeError) Unwrap() error { return ErrTooBig }

// Off is the CIABOT_YTDLP value that switches uploads off.
const Off = "off"

// maxInfo caps yt-dlp's JSON answer. A post's is tens of KiB; a carousel's, a few hundred.
const maxInfo = 16 << 20

// maxStderr is how much of a tool's error output is kept, counted from its end: the error is its
// last line. ffmpeg can complain about every frame of a broken file, for as long as it decodes one.
const maxStderr = 64 << 10

// stopGrace is how long a cancelled command gets to exit after SIGTERM before it's killed.
const stopGrace = 5 * time.Second

// Video is a fetched video, held in memory until it's posted.
type Video struct {
	// Name is the file name to upload it as, like "DgtXpWsukeY.mp4".
	Name string
	Data []byte
	// How says how it was made, for logs: "progressive", "dash <size> <kbps> + audio" or
	// "re-encoded <height>p <kbps> kbps".
	How string
	// Format names what it was made from, for logs: the id of yt-dlp's format, or of the two that
	// were joined, like "hd" or "dash-mid+dash-a".
	Format string
}

// Runner runs a command and returns its stdout. exec in production; tests swap it.
type Runner func(ctx context.Context, name string, args ...string) ([]byte, error)

// Fetcher fetches videos. Create it with New; the zero value is not usable.
type Fetcher struct {
	ytdlp, ffmpeg, ffprobe string
	run                    Runner
	http                   *http.Client
	// redirects asks where a share link leads (location). A transport, not a client: nothing can
	// follow the redirect it's answered with.
	redirects http.RoundTripper
	// MaxBytes caps the upload limit to bound memory (spec section 8.8, step 3, allows it).
	MaxBytes int64
	// TempDir is where a remux or a re-encode writes its short-lived file; "" means os.TempDir().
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
		run:       execRunner,
		http:      &http.Client{Timeout: 2 * time.Minute, CheckRedirect: httpsRedirectsOnly},
		redirects: redirectTransport(),
		MaxBytes:  50 << 20,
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
	cmd.Env = toolEnv(os.Environ())
	stopGently(cmd)
	cmd.WaitDelay = stopGrace
	stdout := &cappedBuffer{max: maxInfo}
	stderr := &stderrTail{max: maxStderr}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	err := cmd.Run()
	if ctx.Err() != nil {
		killGroup(cmd) // anything that ignored SIGTERM
	}
	if err == nil && stdout.over {
		err = fmt.Errorf("more than %d bytes of output", maxInfo)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w: %s", filepath.Base(name), err, lastLine(stderr.text()))
	}
	return stdout.Bytes(), nil
}

// toolEnv is the bot's environment without its token. The tools read files from the internet and
// never need it; everything else stays, so PATH, temp, proxy and certificate settings still work.
func toolEnv(environ []string) []string {
	out := make([]string, 0, len(environ))
	for _, kv := range environ {
		// Windows doesn't tell names apart by case.
		if name, _, _ := strings.Cut(kv, "="); !strings.EqualFold(name, config.EnvToken) {
			out = append(out, kv)
		}
	}
	return out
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

// stderrTail keeps the end of what a tool writes to stderr, the last max bytes of it, in a few
// times that much memory.
type stderrTail struct {
	buf []byte
	max int
	// mid: the start of the output is gone, and what's left starts inside a line. cookie: what's gone
	// mentioned cookies.
	mid, cookie bool
}

func (b *stderrTail) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		part := p[:min(len(p), b.max)]
		b.buf, p = append(b.buf, part...), p[len(part):]
		if len(b.buf) > 2*b.max {
			b.drop(len(b.buf) - b.max)
		}
	}
	return n, nil
}

// drop takes the first n bytes off, and notes whether they mentioned cookies: a mention that starts
// in them may end past them.
func (b *stderrTail) drop(n int) {
	if n == 0 {
		return
	}
	b.cookie = b.cookie || cookieRe.Match(b.buf[:min(n+len("cookie")-1, len(b.buf))])
	b.mid = b.buf[n-1] != '\n'
	b.buf = b.buf[:copy(b.buf, b.buf[n:])]
}

// text is the end of the output for lastLine, from the start of a line: an address cut in half
// wouldn't be recognized as one. It is empty when what's gone mentioned cookies. lastLine ends the
// output at the first mention, and after ffmpeg's come the cookies themselves, one to a line.
func (b *stderrTail) text() string {
	if len(b.buf) > b.max {
		b.drop(len(b.buf) - b.max)
	}
	if b.mid {
		rest := len(b.buf)
		if i := bytes.IndexByte(b.buf, '\n'); i >= 0 {
			rest = i + 1
		}
		b.drop(rest)
	}
	if b.cookie {
		return ""
	}
	return string(b.buf)
}

// Version returns yt-dlp's version, to check at startup that it runs.
func (f *Fetcher) Version(ctx context.Context) (string, error) {
	out, err := f.run(ctx, f.ytdlp, "--version")
	return strings.TrimSpace(string(out)), err
}

// Fetch gets the video of the post at url, at most limit bytes (capped at MaxBytes). The video is
// H.264 as far as yt-dlp says, or its own header where yt-dlp names no codec, with its own sound.
// When no version can be posted as it is and one made to measure could, the error is a Reencoder.
// Errors never hold the video's CDN address (it's signed) or its cookies; they may hold url.
func (f *Fetcher) Fetch(ctx context.Context, url string, limit int64) (*Video, error) {
	if f.MaxBytes > 0 && limit > f.MaxBytes {
		limit = f.MaxBytes
	}
	target, s, err := f.prepare(ctx, url)
	if err != nil {
		return nil, err
	}
	info, err := f.resolve(ctx, target, s.extractors)
	if err != nil {
		return nil, err
	}
	name := fileName(info.ID)

	files, tooBig, refused := candidates(info.Formats, limit)
	var sizeErr error // the last refusal for size
	if tooBig > 0 {
		sizeErr = &sizeError{tooBig}
	}
	// What the files that were asked for turned out to weigh, by format: a re-encode's source is
	// chosen with it.
	sizes := map[string]int64{}
	for _, c := range files {
		got := c.format
		data, err := f.download(ctx, got, limit)
		if err != nil && !errors.Is(err, ErrTooBig) && c.twin != nil && ctx.Err() == nil {
			got = *c.twin
			data, err = f.download(ctx, got, limit) // the same file on another host
		}
		if err == nil {
			if c.vcodec() == "" {
				// yt-dlp named no codec, so the file's own header says. One that can't be read is
				// taken to be H.264, as every such file was before.
				if codec, ok := videoCodec(data); ok && !isH264(codec) {
					refused = true
					sizes[got.ID] = int64(len(data))
					continue
				}
			}
			return &Video{Name: name, Data: data, How: "progressive", Format: formatName(got.ID)}, nil
		}
		if !errors.Is(err, ErrTooBig) {
			return nil, err // a failed download won't go better with another version
		}
		var size *sizeError
		if errors.As(err, &size) {
			sizes[got.ID] = size.n
		}
		sizeErr = err
	}

	video, audio, otherCodec := dash(info.Formats)
	if s.noPairing {
		video, audio = nil, nil // the site's audio track isn't the video's own sound
	}
	// Why no file went out as it is.
	cause := ErrNoVideo
	switch {
	case sizeErr != nil:
		cause = sizeErr
	case refused || otherCodec:
		cause = ErrNoH264
	}
	// The video's length once it's known, and whether ffprobe measured it or yt-dlp said so.
	secs, measured := 0.0, false
	switch {
	case len(video) == 0:
	case audio == nil && slices.ContainsFunc(info.Formats, single):
		// The full file may have sound that no separate track carries: no silent copies.
		cause = fmt.Errorf("%w, and there's no separate audio track for a smaller version", cause)
	case f.ffmpeg == "" || f.ffprobe == "":
		if sizeErr != nil {
			return nil, fmt.Errorf("%w, and there's no ffmpeg to make a smaller version", cause)
		}
		return nil, errors.New("the video and audio come apart, and there's no ffmpeg to join them")
	default:
		if secs = info.Duration; secs <= 0 {
			if secs, err = f.duration(ctx, video[0]); err != nil {
				return nil, fmt.Errorf("read the duration: %w", err)
			}
			measured = true
		}
		rung, ok := pickRung(video, audio, secs, limit)
		if !ok {
			cause = fmt.Errorf("%w: %.0f s is too long for %d MiB", ErrTooBig, secs, limit>>20)
			break
		}
		data, err := f.remux(ctx, rung, audio, limit)
		if err == nil {
			v := &Video{Name: name, Data: data, How: fmt.Sprintf("dash %dx%d %.0f kbps", rung.Width, rung.Height, rung.TBR), Format: formatName(rung.ID)}
			if audio != nil {
				v.How += " + audio"
				v.Format = formatName(rung.ID, audio.ID)
			}
			return v, nil
		}
		if !errors.Is(err, ErrTooBig) {
			return nil, err
		}
		cause = err
	}
	// Nothing can be posted as it is: what's left is making a version to measure.
	return nil, f.offer(cause, info, s, sizes, secs, measured, limit)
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
	// Cookies are the cookies the format's address wants back, as parseCookies reads them. Like the
	// address, they never go into a log or an error.
	Cookies string `json:"cookies"`
	// Note is yt-dlp's remark on the format: TikTok's copy with its logo burnt in is "watermarked".
	Note string `json:"format_note"`
	// Filesize is the file's size in bytes when the site tells it; a float so an odd answer still
	// parses. Read it through size.
	Filesize float64 `json:"filesize"`
	// Quality is yt-dlp's own ranking of the site's formats, higher is better; nil if it gave none.
	// Facebook's whole files have nothing else to tell them apart: "sd" is -3 and "hd" -2.
	Quality *float64 `json:"quality"`
}

// size is the file's size in bytes as yt-dlp gave it, 0 if it gave none.
func (f format) size() int64 {
	switch {
	case f.Filesize >= 1<<62:
		return 1 << 62
	case f.Filesize >= 1:
		return int64(f.Filesize)
	}
	return 0
}

// watermarked: the copy has the site's logo burnt in.
func (f format) watermarked() bool {
	return strings.Contains(strings.ToLower(f.Note), "watermark")
}

func (f format) hasVideo() bool { return f.VCodec == nil || *f.VCodec != "none" }
func (f format) hasAudio() bool { return f.ACodec == nil || *f.ACodec != "none" }
func (f format) known() bool    { return f.VCodec != nil && f.ACodec != nil }

// videoOnly: the format says it's a video stream without audio. Instagram's progressive files
// come with no video codec and acodec "none", though they hold the audio, so only a format that
// names both codecs is taken at its word.
func (f format) videoOnly() bool { return f.known() && f.hasVideo() && !f.hasAudio() }

// direct: the format is a file at an http(s) address. An address with white space or a control byte
// in it isn't one: Go's request would send it mended, and a tool's error would quote it with only its
// start recognized as an address (lastLine).
func (f format) direct() bool {
	return (f.Protocol == "https" || f.Protocol == "http") &&
		(strings.HasPrefix(f.URL, "https://") || strings.HasPrefix(f.URL, "http://")) &&
		!strings.ContainsFunc(f.URL, func(r rune) bool { return r <= ' ' || r == 0x7f })
}

// vcodec is the video codec yt-dlp names for the format, in lower case: "none" for a format without
// a picture, and "" when it names none (no value, an empty one or "unknown"). The file's own header
// has to say then.
func (f format) vcodec() string {
	if f.VCodec == nil {
		return ""
	}
	c := strings.ToLower(strings.TrimSpace(*f.VCodec))
	if c == "unknown" {
		return ""
	}
	return c
}

type info struct {
	ID       string   `json:"id"`
	Duration float64  `json:"duration"`
	Formats  []format `json:"formats"`
	Entries  []info   `json:"entries"`
	// IsLive and LiveStatus ("is_live") mark a stream that's on air.
	IsLive     bool   `json:"is_live"`
	LiveStatus string `json:"live_status"`
}

// live: the post is a stream on air.
func (in *info) live() bool { return in.IsLive || in.LiveStatus == "is_live" }

// resolve asks yt-dlp for the formats of the post at target. A carousel comes back as a playlist:
// its first entry with a video is taken. Only the extractors named may read the link (never the
// generic one), and a playlist (a profile link, say) stops at 20 entries, a carousel's most.
func (f *Fetcher) resolve(ctx context.Context, target, extractors string) (*info, error) {
	out, err := f.run(ctx, f.ytdlp, "-J", "--no-warnings", "--no-progress", "--ignore-config",
		"--no-cache-dir", "--socket-timeout", "20", "--playlist-end", "20",
		"--use-extractors", extractors, "--", target)
	if err != nil {
		return nil, err
	}
	return parseInfo(out)
}

// rawInfo is info the way parseInfo reads it from yt-dlp's answer. What the bot can do without (a
// format's cookies, note, size and ranking, and whether the post is on air) is read apart from the
// rest, each value for itself: one of another type than expected counts as not given, and doesn't
// cost the whole answer. Sites hand yt-dlp some of these as they have them, and it passes them on.
type rawInfo struct {
	info
	Formats    []rawFormat     `json:"formats"`
	Entries    []rawInfo       `json:"entries"`
	IsLive     json.RawMessage `json:"is_live"`
	LiveStatus json.RawMessage `json:"live_status"`
}

type rawFormat struct {
	format
	Cookies  json.RawMessage `json:"cookies"`
	Note     json.RawMessage `json:"format_note"`
	Filesize json.RawMessage `json:"filesize"`
	Quality  json.RawMessage `json:"quality"`
}

// optional reads raw into v. v stays as it is when raw isn't there or isn't a T.
func optional[T any](raw json.RawMessage, v *T) {
	var got T
	if len(raw) > 0 && json.Unmarshal(raw, &got) == nil {
		*v = got
	}
}

// plain is r as the rest of the package uses it.
func (r rawInfo) plain() info {
	in := r.info
	optional(r.IsLive, &in.IsLive)
	optional(r.LiveStatus, &in.LiveStatus)
	if r.Formats != nil {
		in.Formats = make([]format, len(r.Formats))
	}
	for i, f := range r.Formats {
		fm := f.format
		optional(f.Cookies, &fm.Cookies)
		optional(f.Note, &fm.Note)
		optional(f.Filesize, &fm.Filesize)
		optional(f.Quality, &fm.Quality)
		in.Formats[i] = fm
	}
	if r.Entries != nil {
		in.Entries = make([]info, len(r.Entries))
	}
	for i, e := range r.Entries {
		in.Entries[i] = e.plain()
	}
	return in
}

func parseInfo(data []byte) (*info, error) {
	var raw rawInfo
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("read yt-dlp's answer: %w", err)
	}
	in := raw.plain()
	post := &in
	if !hasVideo(in.Formats) {
		i := slices.IndexFunc(in.Entries, func(e info) bool { return hasVideo(e.Formats) })
		if i < 0 {
			return nil, ErrNoVideo
		}
		post = &in.Entries[i]
	}
	if post.live() {
		// A stream on air has direct formats too, and they never end.
		return nil, ErrNoVideo
	}
	return post, nil
}

func hasVideo(fs []format) bool {
	for _, f := range fs {
		if f.direct() && f.hasVideo() {
			return true
		}
	}
	return false
}

// isH264 reports whether a codec name, yt-dlp's or an MP4's own, is H.264. yt-dlp passes on what the
// site calls it: "avc1.64001f", "h264", "H.264", "x264". No other codec's name starts with "avc" or
// has "264" in it.
func isH264(codec string) bool {
	c := strings.ToLower(strings.TrimSpace(codec))
	return strings.HasPrefix(c, "avc") || strings.Contains(c, "264")
}

// single: the format is one file that holds the video with its sound.
func single(f format) bool {
	return f.direct() && !strings.HasPrefix(f.ID, "dash-") && f.hasVideo() && !f.videoOnly()
}

// playable: the format isn't a watermarked copy and names no codec but H.264. A format that names
// none (Instagram's) is taken to be H.264 until its file is there to say.
func playable(f format) bool {
	c := f.vcodec()
	return !f.watermarked() && (c == "" || isH264(c))
}

// progressive returns the single-file formats worth posting, best first: the taller, then the
// higher bitrate, then the one yt-dlp ranks higher when it ranks both (Facebook lists "sd" before
// "hd" and gives neither a height or a bitrate). Instagram's come with nothing to compare, best
// first, so equal ones keep yt-dlp's order.
func progressive(fs []format) []format {
	var out []format
	for _, f := range fs {
		if single(f) && playable(f) {
			out = append(out, f)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return better(out[i], out[j]) })
	return out
}

// better: a goes before b in progressive's order.
func better(a, b format) bool {
	switch {
	case a.Height != b.Height:
		return a.Height > b.Height
	case a.TBR != b.TBR:
		return a.TBR > b.TBR
	case a.Quality != nil && b.Quality != nil:
		return *a.Quality > *b.Quality
	}
	return false
}

// candidate is a file to try. twin is the same file on another host, to try when the first fails;
// nil if yt-dlp listed none.
type candidate struct {
	format
	twin *format
}

// maxCandidates is how many different files are tried for one video.
const maxCandidates = 3

// candidates returns the files to try, best first. A format yt-dlp says is over limit is left out
// without a request: tooBig is the smallest such size, 0 if there's none. Formats with a size that
// agree on it, on the picture's size and on the bitrate are one file on several hosts (TikTok
// lists each twice), so they count once and don't use up the tries. refused says a single file
// was left out for its codec or its watermark.
func candidates(fs []format, limit int64) (c []candidate, tooBig int64, refused bool) {
	type file struct {
		size          int64
		width, height int
		tbr           float64
	}
	seen := map[file]int{} // a file's place in c
	for _, f := range progressive(fs) {
		size := f.size()
		if size > limit {
			if tooBig == 0 || size < tooBig {
				tooBig = size
			}
			continue
		}
		if size > 0 {
			key := file{size, f.Width, f.Height, f.TBR}
			if i, ok := seen[key]; ok {
				if c[i].twin == nil {
					c[i].twin = &f
				}
				continue
			}
			seen[key] = len(c)
		}
		c = append(c, candidate{format: f})
	}
	if len(c) > maxCandidates {
		c = c[:maxCandidates]
	}
	refused = slices.ContainsFunc(fs, func(f format) bool { return single(f) && !playable(f) })
	return c, tooBig, refused
}

// dash splits the video-only and audio-only formats: the H.264 video by bitrate, best first, and the
// best audio track (nil if there's none). refused says a video rendition was left out for its
// codec.
func dash(fs []format) (video []format, audio *format, refused bool) {
	for i, f := range fs {
		if !f.direct() || !f.known() {
			continue
		}
		switch {
		case f.hasVideo() && !f.hasAudio():
			if !isH264(*f.VCodec) {
				refused = true
				continue
			}
			video = append(video, f)
		case f.hasAudio() && !f.hasVideo():
			if audio == nil || f.TBR > audio.TBR {
				audio = &fs[i]
			}
		}
	}
	sort.SliceStable(video, func(i, j int) bool { return video[i].TBR > video[j].TBR })
	return video, audio, refused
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

// download streams a format into memory, refusing anything over limit. yt-dlp's headers and
// cookies for the format go with the request; Go drops the cookies if it's redirected to another
// domain.
func (f *Fetcher) download(ctx context.Context, fm format, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fm.URL, nil)
	if err != nil {
		return nil, errors.New("download: bad address")
	}
	for k, v := range fm.Headers {
		// Go decompresses on its own only if it asked for compression itself. The cookies come from
		// the format's own field, scoped to its address, never from a header.
		if !strings.EqualFold(k, "Accept-Encoding") && !strings.EqualFold(k, "Host") && !strings.EqualFold(k, "Cookie") {
			req.Header.Set(k, v)
		}
	}
	if c := cookieHeader(parseCookies(fm.Cookies)); c != "" {
		req.Header.Set("Cookie", c)
	}
	resp, err := f.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("download: %w", withoutURL(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		// The number and its usual name, not the server's own words for it: those can be anything,
		// an address included, and as long as it likes.
		return nil, fmt.Errorf("download: %s", strings.TrimSpace(strconv.Itoa(resp.StatusCode)+" "+http.StatusText(resp.StatusCode)))
	}
	if resp.ContentLength > limit {
		return nil, &sizeError{resp.ContentLength}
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

// withoutURL takes the addresses out of a failed request's error: the CDN's is signed. A
// *url.Error names the request's own, and the error inside can quote another (a redirect whose
// Location doesn't parse comes with it in quotes). So only a cancel or a deadline is kept as it is,
// for callers to recognize; anything else becomes plain text with its quoted parts and its
// addresses blanked.
func withoutURL(err error) error {
	op := ""
	var ue *url.Error
	if errors.As(err, &ue) {
		op, err = ue.Op+": ", ue.Err
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%s%w", op, err)
	}
	return errors.New(op + urlRe.ReplaceAllString(blankQuoted(err.Error()), "<address>"))
}

// blankQuoted replaces every double-quoted part of s, as %q writes them, with "…". A quote that
// never closes takes the rest of s with it.
func blankQuoted(s string) string {
	var b strings.Builder
	for {
		open := strings.IndexByte(s, '"')
		if open < 0 {
			b.WriteString(s)
			return b.String()
		}
		b.WriteString(s[:open] + `"…`)
		end := open + 1
		for end < len(s) && s[end] != '"' {
			if s[end] == '\\' {
				end++ // an escaped character, a quote included
			}
			end++
		}
		if end >= len(s) {
			return b.String()
		}
		b.WriteByte('"')
		s = s[end+1:]
	}
}

// inputArgs are ffmpeg/ffprobe's options for one network input: https only, the server's certificate
// checked, with yt-dlp's headers and cookies. Before version 8 the tools don't check the certificate
// unless told to (-tls_verify), and would hand the signed address and the cookies to whoever answers.
// The cookies go in -cookies, never as a Cookie line in -headers: the tools send all of -headers
// again wherever a redirect leads, and a cookie only to its own domain and path. A header with a
// line break in it would add one of its own, so it's left out.
func inputArgs(fm format) []string {
	args := []string{"-protocol_whitelist", "https,tls,tcp", "-tls_verify", "1"}
	keys := make([]string, 0, len(fm.Headers))
	for k, v := range fm.Headers {
		if !strings.EqualFold(k, "Cookie") && !strings.ContainsAny(k+v, "\r\n") {
			keys = append(keys, k)
		}
	}
	if len(keys) > 0 {
		sort.Strings(keys)
		var b strings.Builder
		for _, k := range keys {
			b.WriteString(k + ": " + fm.Headers[k] + "\r\n")
		}
		args = append(args, "-headers", b.String())
	}
	host := ""
	if u, err := url.Parse(fm.URL); err == nil {
		host = strings.ToLower(u.Hostname())
	}
	if c := ffmpegCookies(parseCookies(fm.Cookies), host); c != "" {
		args = append(args, "-cookies", c)
	}
	return append(args, "-i", fm.URL)
}

func (f *Fetcher) duration(ctx context.Context, fm format) (float64, error) {
	return f.probeDuration(ctx, inputArgs(fm)...)
}

// probeDuration asks ffprobe how many seconds an input lasts. input is its options, -i and the
// input itself last.
func (f *Fetcher) probeDuration(ctx context.Context, input ...string) (float64, error) {
	return f.probeSeconds(ctx, append([]string{"-v", "error", "-show_entries", "format=duration", "-of", "csv=p=0"}, input...)...)
}

// streamDuration asks ffprobe how many seconds one stream of the file at name lasts: "v:0" is its
// picture, "a:0" its sound.
func (f *Fetcher) streamDuration(ctx context.Context, stream, name string) (float64, error) {
	return f.probeSeconds(ctx, "-v", "error", "-select_streams", stream, "-show_entries", "stream=duration", "-of", "csv=p=0", "-i", name)
}

// probeSeconds runs ffprobe with args, which ask it for one length in seconds.
func (f *Fetcher) probeSeconds(ctx context.Context, args ...string) (float64, error) {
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
	return f.tempFile(func(name string) ([]byte, error) {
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
	})
}

// tempFile gives fn the name of a new, empty file for ffmpeg to write a video to, and returns what
// fn returns. The file is removed when fn is done, whatever happened.
func (f *Fetcher) tempFile(fn func(name string) ([]byte, error)) ([]byte, error) {
	tmp, err := os.CreateTemp(f.TempDir, "ciabot-video-*.mp4")
	if err != nil {
		return nil, err
	}
	name := tmp.Name()
	tmp.Close()
	defer os.Remove(name)
	return fn(name)
}

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9_-]+`)

// formatName is a Video's Format for the formats with the given ids. A site chooses its formats'
// ids, so only letters, digits, "_" and "-" are kept of each, and 64 characters of the whole.
func formatName(ids ...string) string {
	for i, id := range ids {
		ids[i] = unsafeName.ReplaceAllString(id, "")
	}
	name := strings.Join(ids, "+")
	if len(name) > 64 {
		name = name[:64]
	}
	return name
}

func fileName(id string) string {
	id = unsafeName.ReplaceAllString(id, "")
	if id == "" || len(id) > 64 {
		id = "video"
	}
	return id + ".mp4"
}

var (
	urlRe    = regexp.MustCompile(`https?://\S+`)
	cookieRe = regexp.MustCompile(`(?i)cookie`)
)

// lastLine is the last line of a tool's error output, short, with addresses taken out: ffmpeg's
// errors quote the signed CDN address. The output also ends at the first mention of cookies, since
// ffmpeg's "Error setting option cookies to value ..." goes on to quote them, one to a line.
func lastLine(s string) string {
	if loc := cookieRe.FindStringIndex(s); loc != nil {
		s = s[:loc[0]]
	}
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
