package media

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ErrLowMemory: the video's tools were stopped, or failed, because the bot was running low on memory.
var ErrLowMemory = errors.New("the bot was running low on memory")

// MemoryError is ErrLowMemory for one tool. Either the bot stopped it, with the service's memory
// near its limit (Used and Limit), or it failed on its own for want of memory (ToolLimit, what it may
// hold; Used and Limit are 0 then).
type MemoryError struct {
	Tool        string
	Used, Limit int64
	ToolLimit   int64
	err         error // what the tool said, if it failed on its own
}

func (e *MemoryError) Error() string {
	if e.Limit > 0 {
		return fmt.Sprintf("%s stopped: %v (%d of %d bytes)", e.Tool, ErrLowMemory, e.Used, e.Limit)
	}
	return fmt.Sprintf("%s ran out of memory (it may hold %d bytes): %v", e.Tool, e.ToolLimit, e.err)
}

func (e *MemoryError) Unwrap() error { return ErrLowMemory }

// memoryShare is how much of the service's memory limit the tools may bring it to: past it, they're
// stopped. What's left is room for a spike between two checks, and for the bot itself.
const memoryShare = 0.85

// memoryEvery is how often the service's memory is checked while a tool runs.
const memoryEvery = 100 * time.Millisecond

// lowOnMemory reports whether used is past the share of limit the tools may bring the service to.
func lowOnMemory(used, limit int64) bool {
	return limit > 0 && float64(used) >= memoryShare*float64(limit)
}

// memoryReader returns the service's memory in use and its limit, in bytes.
type memoryReader func() (used, limit int64, err error)

// memoryGuard stops every running tool once the service runs low on memory. It only checks while a
// tool runs.
type memoryGuard struct {
	read  memoryReader
	every time.Duration

	mu   sync.Mutex
	runs map[*toolRun]struct{} // the running tools, to stop
	quit chan struct{}         // closed to end the checks; nil while none run
}

// toolRun is one running tool: cancel stops it.
type toolRun struct{ cancel context.CancelCauseFunc }

// WatchMemory makes the fetcher stop its tools when the service runs low on memory: past 85% of its
// cgroup v2 memory limit, counting what the kernel can't take back by itself. Their error is then
// ErrLowMemory. It returns why it can't, and leaves the fetcher as it was: not Linux, no cgroup v2,
// or no memory limit.
func (f *Fetcher) WatchMemory() (limit int64, err error) {
	read, err := serviceMemory()
	if err != nil {
		return 0, err
	}
	_, limit, err = read()
	if err != nil {
		return 0, err
	}
	f.watchMemory(read, memoryEvery)
	return limit, nil
}

func (f *Fetcher) watchMemory(read memoryReader, every time.Duration) {
	g := &memoryGuard{read: read, every: every, runs: map[*toolRun]struct{}{}}
	f.run = g.wrap(f.run)
}

// wrap runs each tool under the guard. A tool it stopped fails with its *MemoryError.
func (g *memoryGuard) wrap(run Runner) Runner {
	return func(ctx context.Context, t tool, args ...string) ([]byte, error) {
		ctx, cancel := context.WithCancelCause(ctx)
		defer cancel(nil)
		done := g.watch(&toolRun{cancel})
		out, err := run(ctx, t, args...)
		done()
		var low *MemoryError
		if err != nil && errors.As(context.Cause(ctx), &low) {
			stopped := *low
			stopped.Tool = filepath.Base(t.path)
			return nil, &stopped
		}
		return out, err
	}
}

// watch adds a running tool, and starts the checks if it's the first. done takes it off again.
func (g *memoryGuard) watch(r *toolRun) (done func()) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.runs[r] = struct{}{}
	if g.quit == nil {
		g.quit = make(chan struct{})
		go g.check(g.quit)
	}
	return func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		delete(g.runs, r)
		if len(g.runs) == 0 && g.quit != nil {
			close(g.quit)
			g.quit = nil
		}
	}
}

// check reads the service's memory every g.every until quit is closed, and stops every running tool
// when it's low. A failed read skips that check.
func (g *memoryGuard) check(quit chan struct{}) {
	tick := time.NewTicker(g.every)
	defer tick.Stop()
	for {
		select {
		case <-quit:
			return
		case <-tick.C:
		}
		used, limit, err := g.read()
		if err != nil || !lowOnMemory(used, limit) {
			continue
		}
		g.mu.Lock()
		if g.quit != quit {
			// The tools this read was for are done, and the ones running now have checks of their own.
			g.mu.Unlock()
			return
		}
		// Cancelling only marks the tool's context: what stops it runs elsewhere, without g.mu.
		for r := range g.runs {
			r.cancel(&MemoryError{Used: used, Limit: limit})
			delete(g.runs, r) // stopped once
		}
		g.mu.Unlock()
	}
}

// outOfMemoryRe finds a tool's own words for running out of memory: C's for ENOMEM (ffmpeg's),
// Python's MemoryError (yt-dlp's), GNU's "memory exhausted", Windows' "not enough memory" and the
// usual "out of memory" (Go's, among others).
var outOfMemoryRe = regexp.MustCompile(`(?i)cannot allocate memory|\bMemoryError\b|out of memory|not enough memory|memory exhausted`)

// ownMemoryError is err as a *MemoryError when the tool failed for want of memory, by what it said
// last (stderr) or because something killed it outright that wasn't the bot: the kernel, when the
// service runs out of memory, kills the tool first. Otherwise it's nil.
func ownMemoryError(t tool, err error, stderr string) error {
	if !outOfMemoryRe.MatchString(stderr) && !killedOutright(err) {
		return nil
	}
	return &MemoryError{Tool: filepath.Base(t.path), ToolLimit: t.memory, err: fmt.Errorf("%w: %s", err, lastLine(stderr))}
}

// cgroupRoot is where the cgroup v2 hierarchy is mounted.
const cgroupRoot = "/sys/fs/cgroup"

// CgroupLimit returns the lowest memory.max on the way from this process's cgroup (v2, as
// /proc/self/cgroup gives it) up to the root, and the cgroup it's set on. limit is 0 if none is set.
func CgroupLimit(procSelfCgroup string, read func(string) ([]byte, error)) (dir string, limit int64) {
	var at string
	for _, line := range strings.Split(procSelfCgroup, "\n") {
		if p, ok := strings.CutPrefix(strings.TrimSpace(line), "0::"); ok {
			at = p
		}
	}
	if !strings.HasPrefix(at, "/") {
		return "", 0
	}
	at = path.Clean(at)
	for {
		raw, err := read(path.Join(cgroupRoot, at, "memory.max"))
		if err == nil {
			// "max" means no limit, and doesn't parse.
			if n, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64); err == nil && n > 0 && (limit == 0 || n < limit) {
				dir, limit = at, n
			}
		}
		if at == "/" {
			return dir, limit
		}
		at = path.Dir(at)
	}
}

// cgroupMemory reads what the cgroup at dir uses, as its memory limit sees it: memory.current
// without the file cache the kernel can take back by itself (memory.stat's inactive_file). Files in a
// tmpfs, the tools' temp files among them, can't be taken back and stay counted.
func cgroupMemory(dir string, read func(string) ([]byte, error)) (int64, error) {
	raw, err := read(path.Join(cgroupRoot, dir, "memory.current"))
	if err != nil {
		return 0, err
	}
	current, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("memory.current: %w", err)
	}
	raw, err = read(path.Join(cgroupRoot, dir, "memory.stat"))
	if err != nil {
		return 0, err
	}
	s := bufio.NewScanner(strings.NewReader(string(raw)))
	for s.Scan() {
		if v, ok := strings.CutPrefix(s.Text(), "inactive_file "); ok {
			inactive, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			if err != nil {
				return 0, fmt.Errorf("memory.stat: %w", err)
			}
			return max(current-inactive, 0), nil
		}
	}
	return 0, errors.New("memory.stat has no inactive_file")
}

// cgroupReader is the memoryReader for this process's cgroup, given /proc/self/cgroup, or why there
// is none. The limit is read again each time: it can be changed while the bot runs.
func cgroupReader(procSelfCgroup string, read func(string) ([]byte, error)) (memoryReader, error) {
	if !strings.Contains("\n"+procSelfCgroup, "\n0::/") {
		return nil, errors.New("no cgroup v2")
	}
	if _, limit := CgroupLimit(procSelfCgroup, read); limit <= 0 {
		return nil, errors.New("no memory limit on the service")
	}
	return func() (int64, int64, error) {
		dir, limit := CgroupLimit(procSelfCgroup, read)
		if limit <= 0 {
			return 0, 0, nil
		}
		used, err := cgroupMemory(dir, read)
		return used, limit, err
	}, nil
}
