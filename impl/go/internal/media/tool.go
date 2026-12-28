package media

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
)

// tool is a program to run and what it may use.
type tool struct {
	path string
	// memory is the most each of its processes may hold, in bytes: one that needs more fails, and
	// the video's link goes out instead.
	memory int64
	// network lets it make connections, to port 443 alone (and 53, for names).
	network bool
	// stdin is closed once the tool is done; nil gives it nothing to read.
	stdin io.ReadCloser
}

// What the tools may hold, over what they need (measured on Linux: README, "Video uploads"), and
// small enough for a service with a few hundred MB. At most two uploads are in progress (internal/bot).
// Only a re-encode comes near ffmpeg's limit: one runs at a time, and no other upload's tools start
// during it.
const (
	ytdlpMemory  = 160 << 20
	ffmpegMemory = 256 << 20
)

func ytdlpTool(path string) tool { return tool{path: path, memory: ytdlpMemory, network: true} }

// ffmpegTool is ffmpeg or ffprobe. The bot hands them what they read, so they need no network.
func ffmpegTool(path string, stdin io.ReadCloser) tool {
	return tool{path: path, memory: ffmpegMemory, stdin: stdin}
}

// execRunner runs t under its limits. When it returns, t is gone, and so are the processes t
// started: on Linux those in its process group, where yt-dlp and ffmpeg leave theirs.
func execRunner(ctx context.Context, t tool, args ...string) ([]byte, error) {
	name := filepath.Base(t.path)
	path, err := exec.LookPath(t.path)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	cmd := limitedCommand(ctx, t, path, args)
	cmd.Env = toolEnv(os.Environ())
	stopGently(cmd)
	cmd.WaitDelay = stopGrace
	stdout := &cappedBuffer{max: maxInfo}
	stderr := &stderrTail{max: maxStderr}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	err = runTool(cmd, t)
	if err == nil && stdout.over {
		err = fmt.Errorf("more than %d bytes of output", maxInfo)
	}
	if err != nil {
		tail := stderr.text()
		if ctx.Err() == nil {
			if low := ownMemoryError(t, err, tail); low != nil {
				return nil, low
			}
		}
		return nil, fmt.Errorf("%s: %w: %s", name, err, lastLine(tail))
	}
	return stdout.Bytes(), nil
}

// runTool runs cmd, feeding it t's stdin, and stops what it leaves behind.
func runTool(cmd *exec.Cmd, t tool) error {
	if t.stdin == nil {
		release, err := startLimited(cmd, t)
		if err != nil {
			return err
		}
		defer release()
		return cmd.Wait()
	}
	defer t.stdin.Close()
	// A pipe of our own: with cmd.Stdin a plain reader, Wait would wait for the source, also when the
	// tool is done with it.
	r, w, err := os.Pipe()
	if err != nil {
		return err
	}
	cmd.Stdin = r
	release, err := startLimited(cmd, t)
	r.Close() // the tool has its own; writing has to fail once the tool is gone
	if err != nil {
		w.Close()
		return err
	}
	// Only now: with nobody to read it, a write could hold up closing the pipe.
	fed := make(chan struct{})
	go func() {
		defer close(fed)
		defer w.Close()
		_, _ = io.Copy(w, t.stdin) // the tool says when it's short of input; stream knows why
	}()
	err = cmd.Wait()
	release()
	t.stdin.Close()
	<-fed
	return err
}
