package media

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestLowOnMemory(t *testing.T) {
	for _, tt := range []struct {
		used, limit int64
		want        bool
	}{
		{849, 1000, false},
		{850, 1000, true},
		{1000, 1000, true},
		{0, 1000, false},
		{870 << 20, 1 << 30, false}, // 84.96%
		{871 << 20, 1 << 30, true},  // 85.06%
		{5, 0, false},               // no limit
	} {
		if got := lowOnMemory(tt.used, tt.limit); got != tt.want {
			t.Errorf("lowOnMemory(%d, %d) = %v, want %v", tt.used, tt.limit, got, tt.want)
		}
	}
}

// cgroupFiles reads files from a map, as os.ReadFile would.
func cgroupFiles(files map[string]string) func(string) ([]byte, error) {
	return func(name string) ([]byte, error) {
		if s, ok := files[name]; ok {
			return []byte(s), nil
		}
		return nil, fs.ErrNotExist
	}
}

func TestCgroupLimit(t *testing.T) {
	read := cgroupFiles(map[string]string{
		"/sys/fs/cgroup/side.slice/side-ciabot.service/memory.max": "268435456\n",
		"/sys/fs/cgroup/side.slice/memory.max":                     "max\n",
		"/sys/fs/cgroup/tight.slice/memory.max":                    "1048576\n",
		"/sys/fs/cgroup/tight.slice/x.service/memory.max":          "268435456\n",
	})
	for _, tt := range []struct {
		name, self, dir string
		limit           int64
	}{
		{"the service's own limit", "0::/side.slice/side-ciabot.service\n", "/side.slice/side-ciabot.service", 256 << 20},
		{"a parent's lower limit wins", "0::/tight.slice/x.service\n", "/tight.slice", 1 << 20},
		{"no cgroup v2", "12:memory:/foo\n", "", 0},
		{"empty", "", "", 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if dir, limit := CgroupLimit(tt.self, read); dir != tt.dir || limit != tt.limit {
				t.Errorf("CgroupLimit(%q) = %q, %d; want %q, %d", tt.self, dir, limit, tt.dir, tt.limit)
			}
		})
	}
	// In a container, the cgroup's root is the container's own.
	container := cgroupFiles(map[string]string{"/sys/fs/cgroup/memory.max": "4096\n"})
	if dir, limit := CgroupLimit("0::/\n", container); dir != "/" || limit != 4096 {
		t.Errorf("in a container: CgroupLimit() = %q, %d; want \"/\", 4096", dir, limit)
	}
}

func TestCgroupMemoryLeavesOutCacheTheKernelCanTakeBack(t *testing.T) {
	// 600 MiB in use: 100 MiB of file cache nobody uses (inactive_file), which the kernel takes back
	// by itself, and 200 MiB of files in a tmpfs (shmem), which it can't. Only the first is left out.
	stat := "anon 314572800\nfile 314572800\nshmem 209715200\nactive_file 0\ninactive_file 104857600\n"
	read := cgroupFiles(map[string]string{
		"/sys/fs/cgroup/s.service/memory.current": "629145600\n",
		"/sys/fs/cgroup/s.service/memory.stat":    stat,
	})
	got, err := cgroupMemory("/s.service", read)
	if err != nil || got != 500<<20 {
		t.Errorf("cgroupMemory() = %d, %v; want %d", got, err, 500<<20)
	}

	for name, files := range map[string]map[string]string{
		"no memory.current":   {"/sys/fs/cgroup/s.service/memory.stat": stat},
		"no memory.stat":      {"/sys/fs/cgroup/s.service/memory.current": "1\n"},
		"no inactive_file":    {"/sys/fs/cgroup/s.service/memory.current": "1\n", "/sys/fs/cgroup/s.service/memory.stat": "anon 1\n"},
		"not a number":        {"/sys/fs/cgroup/s.service/memory.current": "lots\n", "/sys/fs/cgroup/s.service/memory.stat": stat},
		"a bad inactive_file": {"/sys/fs/cgroup/s.service/memory.current": "1\n", "/sys/fs/cgroup/s.service/memory.stat": "inactive_file x\n"},
	} {
		if got, err := cgroupMemory("/s.service", cgroupFiles(files)); err == nil {
			t.Errorf("%s: cgroupMemory() = %d, want an error", name, got)
		}
	}
}

func TestCgroupReader(t *testing.T) {
	files := map[string]string{
		"/sys/fs/cgroup/s.service/memory.max":     "1000\n",
		"/sys/fs/cgroup/s.service/memory.current": "900\n",
		"/sys/fs/cgroup/s.service/memory.stat":    "inactive_file 100\n",
	}
	read, err := cgroupReader("0::/s.service\n", cgroupFiles(files))
	if err != nil {
		t.Fatalf("cgroupReader() = %v", err)
	}
	if used, limit, err := read(); used != 800 || limit != 1000 || err != nil {
		t.Errorf("read() = %d, %d, %v; want 800, 1000", used, limit, err)
	}
	// The limit is read each time: it can be raised while the bot runs.
	files["/sys/fs/cgroup/s.service/memory.max"] = "2000\n"
	if used, limit, err := read(); used != 800 || limit != 2000 || err != nil {
		t.Errorf("after raising the limit: read() = %d, %d, %v; want 800, 2000", used, limit, err)
	}

	for _, tt := range []struct{ name, self, why string }{
		{"no cgroup v2", "12:memory:/s.service\n", "no cgroup v2"},
		{"no limit", "0::/user.slice\n", "no memory limit"},
	} {
		if _, err := cgroupReader(tt.self, cgroupFiles(files)); err == nil || !strings.Contains(err.Error(), tt.why) {
			t.Errorf("%s: cgroupReader() = %v, want %q", tt.name, err, tt.why)
		}
	}
}

// fakeMemory is a memoryReader whose answer the test sets, and which counts how often it's read.
type fakeMemory struct {
	used, limit atomic.Int64
	reads       atomic.Int64
}

func (m *fakeMemory) read() (int64, int64, error) {
	m.reads.Add(1)
	return m.used.Load(), m.limit.Load(), nil
}

func newFakeMemory(used, limit int64) *fakeMemory {
	m := &fakeMemory{}
	m.used.Store(used)
	m.limit.Store(limit)
	return m
}

func TestMemoryGuardOnlyChecksWhileAToolRuns(t *testing.T) {
	mem := newFakeMemory(100, 1000)
	f := New(Tools{YtDlp: "yt-dlp"})
	f.run = func(ctx context.Context, _ tool, _ ...string) ([]byte, error) {
		time.Sleep(120 * time.Millisecond)
		return []byte("2026.12.12"), nil
	}
	f.watchMemory(mem.read, 10*time.Millisecond)

	time.Sleep(50 * time.Millisecond)
	if n := mem.reads.Load(); n != 0 {
		t.Fatalf("memory read %d times before any tool ran", n)
	}
	if v, err := f.Version(context.Background()); v != "2026.12.12" || err != nil {
		t.Fatalf("Version() = %q, %v", v, err)
	}
	during := mem.reads.Load()
	if during < 3 {
		t.Errorf("memory read %d times in 120 ms at every 10 ms", during)
	}
	time.Sleep(50 * time.Millisecond)
	if after := mem.reads.Load(); after > during+1 { // one check may be under way as the tool ends
		t.Errorf("memory read %d times after the tool ended", after-during)
	}
}

func TestMemoryGuardStopsEveryRunningTool(t *testing.T) {
	mem := newFakeMemory(100, 1000)
	var started sync.WaitGroup
	started.Add(2)
	f := New(Tools{YtDlp: "yt-dlp"})
	f.run = func(ctx context.Context, _ tool, _ ...string) ([]byte, error) {
		started.Done()
		select {
		case <-ctx.Done():
			return nil, errors.New("yt-dlp: signal: terminated: ")
		case <-time.After(10 * time.Second):
			return nil, errors.New("yt-dlp was never stopped")
		}
	}
	f.watchMemory(mem.read, 5*time.Millisecond)

	errs := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := f.Version(context.Background())
			errs <- err
		}()
	}
	started.Wait()
	time.Sleep(30 * time.Millisecond) // a few checks under the limit stop nothing
	mem.used.Store(850)
	for range 2 {
		err := <-errs
		var low *MemoryError
		if !errors.As(err, &low) || !errors.Is(err, ErrLowMemory) {
			t.Fatalf("Version() = %v, want a *MemoryError", err)
		}
		if want := (MemoryError{Tool: "yt-dlp", Used: 850, Limit: 1000}); *low != want {
			t.Errorf("Version() = %+v, want %+v", *low, want)
		}
	}
}

func TestMemoryGuardKeepsWhatAToolFinished(t *testing.T) {
	// A tool that was done when the check found the memory low keeps its answer.
	mem := newFakeMemory(900, 1000)
	f := New(Tools{YtDlp: "yt-dlp"})
	f.run = func(ctx context.Context, _ tool, _ ...string) ([]byte, error) {
		<-ctx.Done()
		return []byte("2026.12.12"), nil
	}
	f.watchMemory(mem.read, 5*time.Millisecond)
	if v, err := f.Version(context.Background()); v != "2026.12.12" || err != nil {
		t.Errorf("Version() = %q, %v; want the version", v, err)
	}
}

func TestMemoryGuardLeavesOtherFailuresAlone(t *testing.T) {
	mem := newFakeMemory(100, 1000)
	f := New(Tools{YtDlp: "yt-dlp"})
	boom := errors.New("yt-dlp: exit status 1: ERROR: login required")
	f.run = func(context.Context, tool, ...string) ([]byte, error) { return nil, boom }
	f.watchMemory(mem.read, 5*time.Millisecond)
	if _, err := f.Version(context.Background()); err != boom {
		t.Errorf("Version() = %v, want %v", err, boom)
	}
	// Nor does it take over a cancel that wasn't its own.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	f.run = func(ctx context.Context, _ tool, _ ...string) ([]byte, error) { return nil, ctx.Err() }
	f.watchMemory(mem.read, 5*time.Millisecond)
	if _, err := f.Version(ctx); !errors.Is(err, context.Canceled) || errors.Is(err, ErrLowMemory) {
		t.Errorf("cancelled: Version() = %v, want context.Canceled", err)
	}
}

func TestMemoryGuardStopsAReencodeMidway(t *testing.T) {
	// ffmpeg has written half the video when the service runs low on memory: it's stopped, ffprobe
	// never runs, the temp file is gone, and the error says why.
	mem := newFakeMemory(100, 1000)
	wrote := make(chan struct{})
	tools := &fakeTools{ffmpegFn: func(ctx context.Context, args []string) error {
		if err := os.WriteFile(args[len(args)-1], []byte("half"), 0o600); err != nil {
			return err
		}
		close(wrote)
		select {
		case <-ctx.Done():
			return errors.New("ffmpeg: signal: terminated: ")
		case <-time.After(10 * time.Second):
			return errors.New("ffmpeg was never stopped")
		}
	}}
	f, offer := tiktokOffer(t, tools)
	f.watchMemory(mem.read, 5*time.Millisecond)
	go func() {
		<-wrote
		mem.used.Store(950)
	}()
	v, err := offer.Run(context.Background())
	var low *MemoryError
	if v != nil || !errors.As(err, &low) || low.Tool != "ffmpeg" || low.Used != 950 || low.Limit != 1000 {
		t.Errorf("Run() = %v, %v; want ffmpeg stopped at 950 of 1000 bytes", v, err)
	}
	if len(tools.ran("ffprobe")) != 0 {
		t.Error("ffprobe ran after ffmpeg was stopped")
	}
	if left := tempFiles(t, f); len(left) != 0 {
		t.Errorf("temp files left behind: %v", left)
	}
}

func TestFetchTriesNoOtherPageAfterLowMemory(t *testing.T) {
	// A Twitter post whose first attachment isn't a video has yt-dlp try the next; not once it was
	// stopped for memory, whatever it said as it went.
	tools := &fakeTools{ytErr: fmt.Errorf("%w: ERROR: Media #1 is not a video", &MemoryError{Tool: "yt-dlp", Used: 900, Limit: 1000})}
	f := newTestFetcher(t, tools, false)
	_, err := f.Fetch(context.Background(), "https://x.com/someone/status/123", 20<<20)
	if !errors.Is(err, ErrLowMemory) {
		t.Errorf("Fetch() = %v, want ErrLowMemory", err)
	}
	if n := len(tools.ran("yt-dlp")); n != 1 {
		t.Errorf("yt-dlp ran %d times, want once", n)
	}
}

func TestOwnMemoryError(t *testing.T) {
	ffmpeg := ffmpegTool("/usr/bin/ffmpeg", nil)
	exit := errors.New("exit status 1")
	for _, tt := range []struct {
		name, stderr string
		low          bool
	}{
		{"ffmpeg's ENOMEM", "[h264 @ 0x1] Error allocating frame: Cannot allocate memory\nConversion failed!\n", true},
		{"Python's MemoryError", "Traceback (most recent call last):\n  ...\nMemoryError\n", true},
		{"out of memory", "x264 [error]: malloc of size 1234 failed: out of memory\n", true},
		{"Windows", "Not enough memory resources are available to process this command.\n", true},
		{"some other failure", "ERROR: [Instagram] x: login required\n", false},
		{"nothing said", "", false},
	} {
		err := ownMemoryError(ffmpeg, exit, tt.stderr)
		var low *MemoryError
		if got := errors.As(err, &low); got != tt.low {
			t.Errorf("%s: ownMemoryError() = %v, want low %v", tt.name, err, tt.low)
			continue
		}
		if tt.low && (low.Tool != "ffmpeg" || low.ToolLimit != ffmpegMemory || low.Limit != 0 || !errors.Is(err, ErrLowMemory)) {
			t.Errorf("%s: ownMemoryError() = %+v, want ffmpeg's own limit", tt.name, *low)
		}
	}
}

func TestOwnMemoryErrorHasNoAddress(t *testing.T) {
	err := ownMemoryError(ytdlpTool("yt-dlp"), errors.New("exit status 1"), "fetching https://cdn.example/v?sig=secret\nMemoryError\n")
	if err == nil || strings.Contains(err.Error(), "secret") {
		t.Errorf("ownMemoryError() = %v, want it without the address", err)
	}
}

func TestKilledOutrightIsNotEveryExit(t *testing.T) {
	if killedOutright(errors.New("exit status 1")) || killedOutright(nil) || killedOutright(&exec.ExitError{}) {
		t.Error("killedOutright() = true for an error that isn't SIGKILL")
	}
}

func TestWatchMemoryOffElsewhere(t *testing.T) {
	// Without a limit to read (this host, unless it's Linux with one), WatchMemory says why.
	if _, err := serviceMemory(); err == nil {
		t.Skip("this host has a memory limit to watch")
	}
	if limit, err := New(Tools{YtDlp: "yt-dlp"}).WatchMemory(); err == nil || limit != 0 {
		t.Errorf("WatchMemory() = %d, %v; want why the check is off", limit, err)
	}
}
