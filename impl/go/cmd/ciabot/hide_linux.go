package main

import "golang.org/x/sys/unix"

// hideProcess keeps this process's environment and memory to itself: other programs of the same user
// can't read them in /proc. It also means no core dumps.
func hideProcess() error { return unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0) }
