//go:build !unix

package media

import "os/exec"

// stopGently leaves cmd's cancellation as it is (kill the process) where there are no process
// groups to signal.
func stopGently(*exec.Cmd) {}

// killGroup has nothing to do without process groups.
func killGroup(*exec.Cmd) {}
