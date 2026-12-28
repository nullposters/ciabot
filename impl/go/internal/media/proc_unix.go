//go:build unix

package media

import (
	"errors"
	"os/exec"
	"syscall"
)

// stopGently puts cmd in a process group of its own and makes cancelling it send SIGTERM to the
// whole group instead of SIGKILL to the process alone. yt-dlp's standalone build is a launcher that
// unpacks Python into /tmp (in RAM on the host) and runs it as a child: killed outright, the launcher
// can't stop the child or delete what it unpacked. On SIGTERM it passes the signal on and cleans up.
func stopGently(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) }
}

// startLimited starts cmd. release, once cmd has been waited for, kills whatever is left of its
// process group, however cmd ended.
func startLimited(cmd *exec.Cmd, _ tool) (release func(), err error) {
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }, nil
}

// killedOutright reports whether err is the exit of a process that SIGKILL ended.
func killedOutright(err error) bool {
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ProcessState == nil {
		return false
	}
	ws, ok := exit.Sys().(syscall.WaitStatus)
	return ok && ws.Signaled() && ws.Signal() == syscall.SIGKILL
}
