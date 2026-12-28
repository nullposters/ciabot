//go:build unix

package media

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"
)

func running(pid int) bool {
	if syscall.Kill(pid, 0) != nil {
		return false
	}
	// A process that ended is there until somebody asks about it. Linux tells, after the name in
	// brackets: Z.
	stat, _ := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	_, state, _ := strings.Cut(string(stat), ") ")
	return !strings.HasPrefix(state, "Z")
}

var sh = tool{path: "sh", memory: 1 << 30}

func TestCancelStopsTheWholeProcessGroup(t *testing.T) {
	// Like yt-dlp's launcher: a parent whose child holds the output pipe open. Killing the parent
	// alone would leave Run waiting for the child (or for WaitDelay).
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := execRunner(ctx, sh, "-c", "sleep 30 & wait")
	if err == nil {
		t.Fatal("execRunner() = nil, want the cancellation")
	}
	if took := time.Since(start); took > stopGrace/2 {
		t.Errorf("execRunner took %v after cancelling, want the group stopped at once", took)
	}
}

func TestExecRunnerKilledOutright(t *testing.T) {
	// SIGKILL that isn't the bot's own is the kernel's, when the service runs out of memory: the
	// tool goes first (oom_score_adj).
	_, err := execRunner(context.Background(), sh, "-c", "kill -9 $$")
	var low *MemoryError
	if !errors.As(err, &low) || low.Tool != "sh" {
		t.Errorf("execRunner() = %v, want a *MemoryError", err)
	}
	// One the bot stops isn't.
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := execRunner(ctx, sh, "-c", "trap '' TERM; sleep 30"); err == nil || errors.Is(err, ErrLowMemory) {
		t.Errorf("stopped by the bot: execRunner() = %v, want no ErrLowMemory", err)
	}
	// Nor is a plain failure.
	if _, err := execRunner(context.Background(), sh, "-c", "exit 3"); err == nil || errors.Is(err, ErrLowMemory) {
		t.Errorf("exit 3: execRunner() = %v, want no ErrLowMemory", err)
	}
}

func TestExecRunnerOutput(t *testing.T) {
	out, err := execRunner(context.Background(), sh, "-c", "echo hello; echo 'oops https://cdn.example/v?sig=x' >&2")
	if err != nil || string(out) != "hello\n" {
		t.Errorf("execRunner() = %q, %v", out, err)
	}
	_, err = execRunner(context.Background(), sh, "-c", "echo 'failed https://cdn.example/v?sig=secret' >&2; exit 3")
	if err == nil || !strings.Contains(err.Error(), "failed <address>") || strings.Contains(err.Error(), "secret") {
		t.Errorf("execRunner() error = %v, want stderr's last line without the address", err)
	}
}
