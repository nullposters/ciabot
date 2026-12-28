//go:build !unix && !windows

package media

import "os/exec"

// stopGently leaves cmd's cancellation as it is: kill the process.
func stopGently(*exec.Cmd) {}

// startLimited starts cmd. Nothing here can limit it, or stop what it leaves behind.
func startLimited(cmd *exec.Cmd, _ tool) (release func(), err error) {
	return func() {}, cmd.Start()
}

// killedOutright: nothing here says how a process was ended.
func killedOutright(error) bool { return false }
