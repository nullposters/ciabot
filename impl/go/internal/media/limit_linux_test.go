package media

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

func TestToolMemoryLimit(t *testing.T) {
	// tail keeps a line in memory until it ends, and this one doesn't. It's a process the tool starts:
	// each has the limit.
	line := func(mib int, limit int64) string {
		t.Helper()
		out, _ := execRunner(context.Background(), tool{path: "sh", memory: limit}, "-c",
			fmt.Sprintf("head -c %d /dev/zero | tail -n 1 | wc -c", mib<<20))
		return strings.TrimSpace(string(out))
	}
	if got := line(50, 256<<20); got != fmt.Sprint(50<<20) {
		t.Errorf("50 MiB under a limit of 256: %s bytes came through, want all", got)
	}
	if got := line(200, 64<<20); got != "0" {
		t.Errorf("200 MiB under a limit of 64: %s bytes came through, want none", got)
	}
	// A tool that fails on its limit fails for want of memory.
	if _, err := execRunner(context.Background(), tool{path: "sh", memory: 64 << 20}, "-c", "head -c 209715200 /dev/zero | tail -n 1 >/dev/null"); !errors.Is(err, ErrLowMemory) {
		t.Errorf("200 MiB in one line under a limit of 64: %v, want ErrLowMemory", err)
	}
	out, err := execRunner(context.Background(), tool{path: "sh", memory: 64 << 20}, "-c", "ulimit -d; ulimit -Hd; ulimit -c; cat /proc/self/oom_score_adj")
	if err != nil || string(out) != "65536\n65536\n0\n1000\n" {
		t.Errorf("the tool's limits = %q, %v", out, err)
	}
}

func TestToolNetworkLimit(t *testing.T) {
	abi, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, 0, 0, unix.LANDLOCK_CREATE_RULESET_VERSION)
	if errno != 0 || abi < 4 {
		t.Skipf("this kernel has no network rules to use (%d, %v)", abi, errno)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	denied := syscall.EACCES.Error()
	for _, tt := range []struct {
		addr    string
		network bool
		denied  bool
	}{
		{l.Addr().String(), false, true},
		{l.Addr().String(), true, true}, // not one of the two ports
		{"127.0.0.1:80", true, true},
		{"127.0.0.1:443", false, true},
		{"127.0.0.1:443", true, false}, // refused by the machine or answered, not by the limit
		{"127.0.0.1:53", true, false},
	} {
		out, err := asTool(t, "dial "+tt.addr, tool{network: tt.network})
		if err != nil || out == "" || strings.Contains(out, denied) != tt.denied {
			t.Errorf("connecting to %s with network %v: %q, %v; want it denied: %v", tt.addr, tt.network, out, err, tt.denied)
		}
	}
}
