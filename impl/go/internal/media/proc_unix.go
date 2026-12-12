//go:build unix

package media

import (
	"os/exec"
	"syscall"
)

// stopGently makes cancelling cmd send SIGTERM to its whole process group instead of SIGKILL to
// the process alone. yt-dlp's standalone build is a launcher that unpacks Python into /tmp (in
// RAM on the host) and runs it as a child: killed outright, the launcher can't stop the child or
// delete what it unpacked. On SIGTERM it passes the signal on and cleans up.
func stopGently(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) }
}

// killGroup kills whatever is left of cmd's process group once cmd has been waited for.
func killGroup(cmd *exec.Cmd) {
	if cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}
