package main

import (
	"bytes"
	"context"
	"errors"
	"regexp"
	"testing"
	"time"

	"github.com/nullposters/ciabot/impl/go/internal/media"
)

// fakeFetcher answers Fetch with a video or an error, and records what it was asked.
type fakeFetcher struct {
	video *media.Video
	err   error
	link  string
	limit int64
	left  time.Duration // how long the fetch was given
}

func (f *fakeFetcher) Fetch(ctx context.Context, link string, limit int64) (*media.Video, error) {
	f.link, f.limit = link, limit
	if deadline, ok := ctx.Deadline(); ok {
		f.left = time.Until(deadline)
	}
	return f.video, f.err
}

// fakeOffer is a fetch's error that offers a re-encode, as the media fetcher's does.
type fakeOffer struct {
	cause error
	run   func(ctx context.Context) (*media.Video, error)
}

func (o *fakeOffer) Error() string                                 { return o.cause.Error() + " (a re-encode may fit)" }
func (o *fakeOffer) Unwrap() error                                 { return o.cause }
func (o *fakeOffer) Run(ctx context.Context) (*media.Video, error) { return o.run(ctx) }
func (o *fakeOffer) Seconds() float64                              { return 111 }

// took stands for the time a run took, which differs from run to run.
var took = regexp.MustCompile(`[0-9.]+(ns|µs|ms|s)\b`)

func TestVideoReportsHow(t *testing.T) {
	const link = "https://www.tiktok.com/@someone/video/7000000000000000001"
	tests := []struct {
		name  string
		fetch fakeFetcher
		want  string
		code  int
	}{
		{"a whole file", fakeFetcher{video: &media.Video{Name: "7000000000000000001.mp4", Data: make([]byte, 3<<19), How: "progressive", Format: "h264_540p_800567-0"}},
			"ok: 7000000000000000001.mp4, 1.50 MiB, progressive, format h264_540p_800567-0, <time>\n", 0},
		{"a smaller version", fakeFetcher{video: &media.Video{Name: "AbC.mp4", Data: make([]byte, 1<<20), How: "dash 720x1280 1000 kbps + audio", Format: "dash-mid+dash-a"}},
			"ok: AbC.mp4, 1.00 MiB, dash 720x1280 1000 kbps + audio, format dash-mid+dash-a, <time>\n", 0},
		{"no video", fakeFetcher{err: media.ErrNoVideo}, "no video after <time>: the post has no video\n", 1},
		{"too big, and nothing to make of it", fakeFetcher{err: media.ErrTooBig}, "no video after <time>: the video doesn't fit the upload limit\n", 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			code := fetchVideo(context.Background(), &out, &tt.fetch, link, 20<<20)
			if got := took.ReplaceAllString(out.String(), "<time>"); got != tt.want || code != tt.code {
				t.Errorf("fetchVideo wrote %q and returned %d, want %q and %d", got, code, tt.want, tt.code)
			}
			if tt.fetch.link != link || tt.fetch.limit != 20<<20 {
				t.Errorf("fetched %q at %d bytes, want the link at 20 MiB", tt.fetch.link, tt.fetch.limit)
			}
			if tt.fetch.left <= 0 || tt.fetch.left > videoFetchTimeout {
				t.Errorf("the fetch was given %v, want %v at most", tt.fetch.left, videoFetchTimeout)
			}
		})
	}
}

func TestVideoRunsReencode(t *testing.T) {
	// A fetch that ends in an offer to re-encode: the command takes it, as the bot does, and gives it
	// the same budget.
	const link = "https://www.tiktok.com/@someone/video/7000000000000000003"
	cause := errors.New("the video doesn't fit the upload limit: 14688135 bytes")
	var left time.Duration
	offer := &fakeOffer{cause: cause, run: func(ctx context.Context) (*media.Video, error) {
		if deadline, ok := ctx.Deadline(); ok {
			left = time.Until(deadline)
		}
		return &media.Video{Name: "7000000000000000003.mp4", Data: make([]byte, 7<<20), How: "re-encoded 360p 515 kbps", Format: "h264_720p_1055599-0"}, nil
	}}
	var out bytes.Buffer
	code := fetchVideo(context.Background(), &out, &fakeFetcher{err: offer}, link, 8<<20)
	want := "re-encoding: the video doesn't fit the upload limit: 14688135 bytes\n" +
		"ok: 7000000000000000003.mp4, 7.00 MiB, re-encoded 360p 515 kbps, format h264_720p_1055599-0, <time>\n"
	if got := took.ReplaceAllString(out.String(), "<time>"); got != want || code != 0 {
		t.Errorf("fetchVideo wrote %q and returned %d, want %q and 0", got, code, want)
	}
	if left <= videoFetchTimeout || left > media.EncodeBudget {
		t.Errorf("the re-encode was given %v, want media.EncodeBudget (%v), not what the fetch gets", left, media.EncodeBudget)
	}

	// A re-encode that fails is no video, with its own error.
	offer.run = func(context.Context) (*media.Video, error) {
		return nil, errors.New("the re-encode came out cut short: 64.2 s of 111.0")
	}
	out.Reset()
	code = fetchVideo(context.Background(), &out, &fakeFetcher{err: offer}, link, 8<<20)
	want = "re-encoding: the video doesn't fit the upload limit: 14688135 bytes\n" +
		"no video after <time>: the re-encode came out cut short: 64.2 s of 111.0\n"
	if got := took.ReplaceAllString(out.String(), "<time>"); got != want || code != 1 {
		t.Errorf("fetchVideo wrote %q and returned %d, want %q and 1", got, code, want)
	}

	// Stopping the command stops the re-encode: its context comes from the command's.
	ctx, cancel := context.WithCancel(context.Background())
	offer.run = func(ectx context.Context) (*media.Video, error) {
		cancel()
		select {
		case <-ectx.Done():
			return nil, ectx.Err()
		case <-time.After(10 * time.Second):
			t.Error("the re-encode's context didn't end with the command's")
			return nil, errors.New("the re-encode was never stopped")
		}
	}
	out.Reset()
	if code := fetchVideo(ctx, &out, &fakeFetcher{err: offer}, link, 8<<20); code != 1 {
		t.Errorf("fetchVideo returned %d and wrote %q for a re-encode that was stopped, want 1", code, out.String())
	}
}
