package media

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"
)

// ffmpeg and ffprobe never ask for anything themselves: the bot does, the same way it downloads a
// video, and hands them the bytes.

// errNotVideo: what a video's address gave isn't an MP4 with a picture.
var errNotVideo = errors.New("the file isn't an MP4 video")

const (
	// sourceHead is how much of a source is looked at to find where its header is.
	sourceHead = 64 << 10
	// maxSpool is the biggest source that's put in a temp file, when ffmpeg can't read it as it comes.
	maxSpool = 50 << 20
	// sourceStall is how long a source may send nothing: one that stalls ends the job instead of
	// holding it for its whole budget.
	sourceStall = 20 * time.Second
)

// inputs are what ffmpeg or ffprobe reads for one job. Close them when it's done.
type inputs struct {
	// video and audio are the options for each, -i and the name last; audio is nil without one.
	video, audio []string
	// stream is the video when it goes to the tool's stdin as it arrives; nil when it's in a file.
	stream *stream
	files  []string
}

func (in *inputs) close() {
	if in.stream != nil {
		in.stream.Close()
	}
	for _, name := range in.files {
		os.Remove(name)
	}
}

// failed is why the video stopped arriving, nil if it didn't fail.
func (in *inputs) failed() error {
	if in.stream == nil {
		return nil
	}
	return in.stream.failed()
}

// stdin is the stream as a tool takes it; nil without one.
func (in *inputs) stdin() io.ReadCloser {
	if in.stream == nil {
		return nil
	}
	return in.stream
}

// inputArgs are the options for one input. The container is named, and nothing but the input itself
// is opened.
func inputArgs(protocol, name string) []string {
	return []string{"-protocol_whitelist", protocol, "-f", "mov", "-i", name}
}

// openInputs asks for a job's sources. The video is streamed when its header comes first, as it does
// on every site so far, and the audio track goes through a temp file: a tool has one stdin.
func (f *Fetcher) openInputs(ctx context.Context, video format, audio *format) (in *inputs, err error) {
	in = &inputs{}
	defer func() {
		if err != nil {
			in.close()
		}
	}()
	if audio != nil {
		name, err := f.spool(ctx, in, *audio)
		if err != nil {
			return in, err
		}
		in.audio = inputArgs("file", name)
	}
	st, err := f.openStream(ctx, video)
	if err != nil {
		return in, err
	}
	first, err := st.headerFirst()
	if err != nil {
		st.Close()
		return in, err
	}
	if first {
		in.stream, in.video = st, inputArgs("pipe", "pipe:0")
		return in, nil
	}
	// The header comes after the picture: ffmpeg has to be able to go back in the file.
	st.Close()
	name, err := f.spool(ctx, in, video)
	if err != nil {
		return in, err
	}
	in.video = inputArgs("file", name)
	return in, nil
}

// spool puts a format's file, at most maxSpool of it, in a temp file that in removes, and returns its
// name.
func (f *Fetcher) spool(ctx context.Context, in *inputs, fm format) (string, error) {
	st, err := f.openStream(ctx, fm)
	if err != nil {
		return "", err
	}
	defer st.Close()
	if st.length > maxSpool {
		return "", &sizeError{st.length}
	}
	if _, err := st.headerFirst(); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(f.TempDir, "ciabot-source-*.mp4")
	if err != nil {
		return "", err
	}
	defer tmp.Close()
	in.files = append(in.files, tmp.Name())
	n, err := io.Copy(tmp, io.LimitReader(st, maxSpool+1))
	if err != nil {
		return "", st.readError(err)
	}
	if n > maxSpool {
		return "", fmt.Errorf("%w: over %d bytes", ErrTooBig, maxSpool)
	}
	return tmp.Name(), nil
}

// headerFirst reports whether an MP4's header (moov) comes before its data, so that it can be read
// from start to end. head is the start of the file. ok is false when it isn't an MP4.
func headerFirst(head []byte) (first, ok bool) {
	for {
		if len(head) < 8 {
			return false, ok
		}
		size := uint64(binary.BigEndian.Uint32(head))
		switch string(head[4:8]) {
		case "moov":
			return true, true
		case "mdat", "moof":
			return false, true
		case "ftyp", "styp", "sidx", "free", "skip", "wide", "uuid":
			ok = true
		default:
			return false, false
		}
		if size == 1 && len(head) >= 16 {
			size = binary.BigEndian.Uint64(head[8:])
		}
		if size < 8 {
			return false, false
		}
		if size > uint64(len(head)) {
			return false, true
		}
		head = head[size:]
	}
}

// stream is a source on its way to a tool or a temp file. It ends when its server sends nothing for
// sourceStall, but not when the tool is slow to read.
type stream struct {
	r     *bufio.Reader
	body  io.ReadCloser
	stall time.Duration
	// length is the source's size as its server gives it, -1 if it doesn't.
	length int64

	mu     sync.Mutex
	err    error
	closed bool
}

func (f *Fetcher) openStream(ctx context.Context, fm format) (*stream, error) {
	client := *f.http
	client.Timeout = 0 // a job reads its source for as long as it takes; ctx ends it
	resp, err := f.get(ctx, &client, fm)
	if err != nil {
		return nil, err
	}
	stall := f.stall
	if stall <= 0 {
		stall = sourceStall
	}
	s := &stream{body: resp.Body, stall: stall, length: resp.ContentLength}
	s.r = bufio.NewReaderSize(readerFunc(s.fill), sourceHead)
	return s, nil
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

func (s *stream) fill(p []byte) (int, error) {
	t := time.AfterFunc(s.stall, func() { s.fail(errors.New("the source stalled")) })
	n, err := s.body.Read(p)
	t.Stop()
	if err != nil && err != io.EOF {
		s.fail(withoutURL(err))
	}
	return n, err
}

// fail records the first thing that went wrong, unless the tool was done with the stream by then,
// and ends the stream.
func (s *stream) fail(err error) {
	s.mu.Lock()
	if s.err == nil && !s.closed {
		s.err = err
	}
	s.mu.Unlock()
	s.body.Close()
}

func (s *stream) failed() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err == nil {
		return nil
	}
	return fmt.Errorf("read the source: %w", s.err)
}

// readError is what to say when reading s gave err: why it failed, when that's known.
func (s *stream) readError(err error) error {
	if failed := s.failed(); failed != nil {
		return failed
	}
	return fmt.Errorf("download: %w", withoutURL(err))
}

// headerFirst is headerFirst for the start of s, which stays to be read. The error is errNotVideo when
// s isn't an MP4.
func (s *stream) headerFirst() (bool, error) {
	head, err := s.r.Peek(sourceHead)
	if err != nil && err != io.EOF {
		return false, s.readError(err)
	}
	first, ok := headerFirst(head)
	if !ok {
		return false, errNotVideo
	}
	return first, nil
}

func (s *stream) Read(p []byte) (int, error) { return s.r.Read(p) }

func (s *stream) Close() error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	return s.body.Close()
}
