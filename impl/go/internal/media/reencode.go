package media

import (
	"context"
	"fmt"
	"math"
	"os"
	"slices"
	"sort"
	"strconv"
	"time"
)

// EncodeBudget is how long one re-encode may take: the context given to a Reencoder's Run should
// end by then. It is longer than a fetch gets, since ffmpeg has to decode and encode the whole
// video.
const EncodeBudget = 3 * time.Minute

const (
	// minEncodeSpeed is the slowest encode that's planned for, in seconds of video per second. It
	// has to be at most half of what the machine that runs the bot does on the worst job allowed (a
	// 1080x1920 HEVC source of maxEncodeSecs, to 480p), so that job ends in half the budget.
	minEncodeSpeed = 1.5
	// maxEncodeSecs is the longest video that's re-encoded: what an encode at minEncodeSpeed gets
	// through in EncodeBudget. The README names it, as 4 and a half minutes.
	maxEncodeSecs = float64(EncodeBudget/time.Second) * minEncodeSpeed
	// maxEncodeSource is the biggest file a re-encode reads, when its size is known.
	maxEncodeSource = 150 << 20
	// maxEncodeSide is the longest side of a source's picture, when it's known: decoding a bigger
	// one about doubles ffmpeg's memory.
	maxEncodeSide = 1920
	// maxEncodeKbps caps the video's bitrate: a short video has room for more than 480p shows.
	maxEncodeKbps = 2500
	// encodeIOTimeout is ffmpeg's and ffprobe's -rw_timeout for a source: one that stalls ends the
	// encode instead of holding it for the whole budget.
	encodeIOTimeout = 20 * time.Second
)

// Reencoder is an error from Fetch that offers to re-encode the video to fit: no version of it can
// be posted as it is, and one made to measure could be. errors.Is still finds why (ErrTooBig,
// ErrNoH264), so a caller that doesn't take the offer has its error like any other.
type Reencoder interface {
	error
	// Run makes the version and returns it. It takes minutes, not seconds: give it a context of its
	// own, that ends after EncodeBudget.
	Run(ctx context.Context) (*Video, error)
	// Seconds is the video's length, for logs; 0 as long as nobody has said (Run asks then).
	Seconds() float64
}

// reencode is the offer Fetch makes. What the encode reads (the formats, with their signed addresses
// and their cookies) is only reachable through run, so nothing that prints the offer can print it.
type reencode struct {
	cause error
	secs  float64
	run   func(context.Context) (*Video, error)
}

func (r *reencode) Error() string                           { return r.cause.Error() + " (a re-encode may fit)" }
func (r *reencode) Unwrap() error                           { return r.cause }
func (r *reencode) GoString() string                        { return r.Error() }
func (r *reencode) Run(ctx context.Context) (*Video, error) { return r.run(ctx) }
func (r *reencode) Seconds() float64                        { return r.secs }

// target is what a re-encode aims for: the bitrates of the picture and the sound in kbit/s, and the
// box the picture is scaled into, long side by short side.
type target struct{ v, a, long, short int }

// encodePlan sizes a re-encode of secs seconds to come out under limit bytes: the video's and the
// audio's bitrate in kbit/s and the picture's box. What limit leaves after the MP4's tables (they
// measured about 1100 bytes a second) goes to 480p with 96 kbit/s of sound if that leaves the
// picture 500 kbit/s, else to 360p with 64 if it leaves 300; under that it isn't worth watching,
// and ok is false. 2% stays spare for the encoder's overshoot.
func encodePlan(secs float64, limit int64) (v, a, long, short int, ok bool) {
	if secs <= 0 {
		return 0, 0, 0, 0, false
	}
	total := (float64(limit) - 1100*secs) * 8 / (1000 * secs)
	if v = int(math.Floor((total - 96) * 0.98)); v >= 500 {
		return min(v, maxEncodeKbps), 96, 854, 480, true
	}
	if v = int(math.Floor((total - 64) * 0.98)); v >= 300 {
		return v, 64, 640, 360, true
	}
	return 0, 0, 0, 0, false
}

// encodeTarget is encodePlan for a video Fetch couldn't post for cause, or cause with what rules a
// re-encode out. measured says ffprobe read secs off the file. yt-dlp's can be whole seconds
// (TikTok's are), and a video up to a second longer than planned for overshoots the little room
// the plan leaves, so one more second is planned for then.
func encodeTarget(cause error, secs float64, measured bool, limit int64) (target, error) {
	if secs > maxEncodeSecs {
		return target{}, fmt.Errorf("%w, and it's too long to re-encode", cause)
	}
	if !measured {
		secs++
	}
	v, a, long, short, ok := encodePlan(secs, limit)
	if !ok {
		return target{}, fmt.Errorf("%w, and a re-encode to fit would be unwatchable", cause)
	}
	return target{v, a, long, short}, nil
}

// encodeSource picks what a re-encode reads: a whole file, in any codec, since it's decoded anyway.
// Not the watermarked copy, not a file known to be over maxEncodeSource, not a picture known to be
// over maxEncodeSide. A file's size is yt-dlp's, else what sizes has for its id (Fetch learnt it
// asking for the file), else its bitrate times secs, the video's length if it's known (0 if not). A
// size nobody knows is let through: the length cap, the time budget and the I/O timeout bound what
// is read. H.264 and unnamed codecs go first, being the cheapest to decode, then progressive's order.
//
// Only when the answer has no whole file at all is the source a video rendition with the audio
// track to join it to (nil if there's none), the pairing a smaller version trusts too; never for a
// site whose tracks aren't joined.
func encodeSource(fs []format, s site, sizes map[string]int64, secs float64) (video format, audio *format, ok bool) {
	usable := func(f format) bool {
		if f.watermarked() || f.Width > maxEncodeSide || f.Height > maxEncodeSide {
			return false
		}
		size := float64(f.size())
		if size == 0 {
			size = float64(sizes[f.ID])
		}
		if size == 0 && f.TBR > 0 && secs > 0 {
			size = f.TBR * 125 * secs
		}
		return size <= maxEncodeSource
	}
	easy := func(f format) bool { c := f.vcodec(); return c == "" || isH264(c) }
	best := func(kind func(format) bool) (format, bool) {
		var out []format
		for _, f := range fs {
			if kind(f) && usable(f) {
				out = append(out, f)
			}
		}
		if len(out) == 0 {
			return format{}, false
		}
		sort.SliceStable(out, func(i, j int) bool {
			if a, b := easy(out[i]), easy(out[j]); a != b {
				return a
			}
			return better(out[i], out[j])
		})
		return out[0], true
	}
	if slices.ContainsFunc(fs, single) {
		video, ok = best(single)
		return video, nil, ok
	}
	if s.noPairing {
		return format{}, nil, false
	}
	if video, ok = best(func(f format) bool { return f.direct() && f.videoOnly() }); !ok {
		return format{}, nil, false
	}
	_, audio, _ = dash(fs)
	return video, audio, true
}

// offer is where Fetch ends when nothing could be posted as it is, for cause: it returns the offer
// to re-encode the video, or cause, with what rules a re-encode out when something does. secs is the
// video's length if a smaller version already needed it (measured: ffprobe read it), else 0.
func (f *Fetcher) offer(cause error, in *info, s site, sizes map[string]int64, secs float64, measured bool, limit int64) error {
	if f.ffmpeg == "" || f.ffprobe == "" {
		return cause
	}
	if secs <= 0 {
		secs, measured = in.Duration, false
	}
	video, audio, ok := encodeSource(in.Formats, s, sizes, secs)
	if !ok {
		return cause
	}
	name := fileName(in.ID)
	if secs <= 0 {
		// Nobody has said how long the video is. Run asks ffprobe before anything else, and may
		// still find that it's too long, or that what fits isn't worth watching.
		r := &reencode{cause: cause}
		r.run = func(ctx context.Context) (*Video, error) {
			secs, err := f.probeDuration(ctx, sourceArgs(video)...)
			if err != nil {
				return nil, stopped(ctx, fmt.Errorf("re-encode: read the duration: %w", err))
			}
			r.secs = secs
			to, err := encodeTarget(cause, secs, true, limit)
			if err != nil {
				return nil, err
			}
			return f.encode(ctx, video, audio, secs, to, name, limit)
		}
		return r
	}
	to, err := encodeTarget(cause, secs, measured, limit)
	if err != nil {
		return err
	}
	return &reencode{cause: cause, secs: secs, run: func(ctx context.Context) (*Video, error) {
		return f.encode(ctx, video, audio, secs, to, name, limit)
	}}
}

// stopped is err, or the context's own error once ctx is done: what a tool says as it's stopped
// doesn't tell a caller that its time ran out, or that the bot is shutting down.
func stopped(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return fmt.Errorf("re-encode: %w", ctx.Err())
	}
	return err
}

// sourceArgs are inputArgs for a source that Run reads, for ffmpeg and for ffprobe: with the I/O
// timeout, since Run has minutes where a fetch has one, and a source that stalls would take them all.
func sourceArgs(fm format) []string {
	return append([]string{"-rw_timeout", strconv.FormatInt(encodeIOTimeout.Microseconds(), 10)}, inputArgs(fm)...)
}

// encodeArgs are ffmpeg's arguments to re-encode video, with the sound of audio when that's a
// separate track, into an H.264/AAC faststart MP4 at out. ffmpeg reads the source from its address,
// so nothing of it is kept in memory or on disk, with one thread to decode and one to encode: the
// defaults, a thread for every core, cost several times the memory. The picture is scaled into the
// target's box whichever way up it is, never enlarged, with even sides and square pixels. -fs stops
// ffmpeg at limit; what it leaves then is a cut video a little over limit, which encode refuses.
func encodeArgs(video format, audio *format, to target, limit int64, out string) []string {
	input := func(fm format) []string { return append([]string{"-threads", "1"}, sourceArgs(fm)...) }
	args := []string{"-hide_banner", "-loglevel", "error", "-nostdin", "-y"}
	args = append(args, input(video)...)
	switch {
	case audio != nil:
		args = append(args, input(*audio)...)
		args = append(args, "-map", "0:v:0", "-map", "1:a:0")
	case video.videoOnly():
		args = append(args, "-map", "0:v:0") // a rendition without sound, and no track to give it one
	default:
		args = append(args, "-map", "0:v:0", "-map", "0:a:0?") // a silent video has no audio to map
	}
	scale := fmt.Sprintf("scale=w='min(iw,if(gte(iw,ih),%d,%d))':h='min(ih,if(gte(iw,ih),%d,%d))'"+
		":force_original_aspect_ratio=decrease:force_divisible_by=2:flags=bicubic,setsar=1,format=yuv420p",
		to.long, to.short, to.short, to.long)
	kbps := func(n int) string { return strconv.Itoa(n) + "k" }
	return append(args,
		"-vf", scale, "-filter_threads", "1", "-fpsmax", "30",
		"-c:v", "libx264", "-preset", "veryfast", "-tune", "zerolatency", "-threads", "1",
		"-b:v", kbps(to.v), "-maxrate", kbps(to.v), "-bufsize", kbps(2*to.v),
		"-c:a", "aac", "-b:a", kbps(to.a), "-ac", "2", "-map_metadata", "-1", "-sn", "-dn",
		"-movflags", "+faststart", "-fs", strconv.FormatInt(limit, 10), "-f", "mp4", out)
}

// encode re-encodes video (with audio, when that's a separate track), secs long, to fit limit, and
// returns the result. A file that comes out over limit, or shorter than the video, is never
// returned: ffmpeg ends well either way when -fs stops it or a source ends early or stalls. Made
// from one file, the result ends where that file did, picture and sound alike, and its own length
// shows it. Made from two, it's as long as the longer of them, so its picture and its sound are
// each measured. Once ctx is done, the error is the context's.
func (f *Fetcher) encode(ctx context.Context, video format, audio *format, secs float64, to target, name string, limit int64) (*Video, error) {
	data, err := f.tempFile(func(out string) ([]byte, error) {
		if _, err := f.run(ctx, f.ffmpeg, encodeArgs(video, audio, to, limit, out)...); err != nil {
			return nil, stopped(ctx, err)
		}
		st, err := os.Stat(out)
		if err != nil {
			return nil, err
		}
		if st.Size() > limit {
			return nil, fmt.Errorf("%w: the re-encode came out at %d bytes", ErrTooBig, st.Size())
		}
		parts := []struct{ what, stream string }{{}}
		if audio != nil {
			parts = []struct{ what, stream string }{{"its picture is ", "v:0"}, {"its sound is ", "a:0"}}
		}
		for _, p := range parts {
			var got float64
			if p.stream == "" {
				got, err = f.probeDuration(ctx, "-i", out)
			} else {
				got, err = f.streamDuration(ctx, p.stream, out)
			}
			if err != nil {
				return nil, stopped(ctx, fmt.Errorf("re-encode: read what came out: %w", err))
			}
			if got < secs-max(2, 0.02*secs) {
				return nil, fmt.Errorf("the re-encode came out cut short: %s%.1f s of %.1f", p.what, got, secs)
			}
		}
		return os.ReadFile(out)
	})
	if err != nil {
		return nil, err
	}
	v := &Video{Name: name, Data: data, How: fmt.Sprintf("re-encoded %dp %d kbps", to.short, to.v), Format: formatName(video.ID)}
	if audio != nil {
		v.Format = formatName(video.ID, audio.ID)
	}
	return v, nil
}
