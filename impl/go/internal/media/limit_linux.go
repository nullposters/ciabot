package media

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// A process can only be limited before it starts from inside, so the bot starts itself under this
// name first: that sets the limits and turns into the tool.
const limiterName = "ciabot-tool"

func init() {
	if len(os.Args) >= 4 && os.Args[0] == limiterName {
		fmt.Fprintln(os.Stderr, becomeTool(os.Args[1], os.Args[2], os.Args[3], os.Args[3:]))
		os.Exit(126)
	}
}

// limitedCommand is the command for t, by way of becomeTool.
func limitedCommand(ctx context.Context, t tool, path string, args []string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "/proc/self/exe")
	cmd.Args = append([]string{limiterName, strconv.FormatInt(t.memory, 10), strconv.FormatBool(t.network), path}, args...)
	return cmd
}

// becomeTool sets this process's limits and replaces it with the tool. It only returns an error.
func becomeTool(memory, network, path string, argv []string) error {
	runtime.LockOSThread() // some of the limits are the thread's, and pass to what it turns into
	limit, err := strconv.ParseUint(memory, 10, 64)
	if err != nil {
		return err
	}
	// If the service runs out of memory all the same, the tool goes before the bot.
	_ = os.WriteFile("/proc/self/oom_score_adj", []byte("1000"), 0)
	limitNetwork(network == "true")
	// What a process has allocated, which it can't get around by not touching it.
	for _, r := range []struct {
		what int
		max  uint64
	}{{unix.RLIMIT_CORE, 0}, {unix.RLIMIT_DATA, limit}} {
		var now unix.Rlimit
		if err := unix.Getrlimit(r.what, &now); err != nil {
			return fmt.Errorf("limits: %w", err)
		}
		most := min(r.max, now.Max)
		if err := unix.Setrlimit(r.what, &unix.Rlimit{Cur: most, Max: most}); err != nil {
			return fmt.Errorf("limits: %w", err)
		}
	}
	return syscall.Exec(path, argv, os.Environ())
}

// landlockRuleNetPort is LANDLOCK_RULE_NET_PORT, which x/sys doesn't have. Its rule is two 64-bit
// numbers: the access allowed, and the port.
const landlockRuleNetPort = 2

// limitNetwork keeps this thread, and what it turns into, from TCP connections: all of them, or with
// allowed, all but those to port 443 and to 53 for names. It takes a kernel with Landlock's network
// rules (6.7); on an older one the tools go without, and what they're asked to read is what limits
// them.
func limitNetwork(allowed bool) {
	abi, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, 0, 0, unix.LANDLOCK_CREATE_RULESET_VERSION)
	if errno != 0 || abi < 4 {
		return
	}
	attr := unix.LandlockRulesetAttr{Handled_access_net: unix.LANDLOCK_ACCESS_NET_BIND_TCP | unix.LANDLOCK_ACCESS_NET_CONNECT_TCP}
	fd, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, uintptr(unsafe.Pointer(&attr)), unsafe.Sizeof(attr), 0)
	if errno != 0 {
		return
	}
	defer unix.Close(int(fd))
	if allowed {
		for _, port := range []uint64{443, 53} {
			rule := struct{ access, port uint64 }{unix.LANDLOCK_ACCESS_NET_CONNECT_TCP, port}
			if _, _, errno := unix.Syscall6(unix.SYS_LANDLOCK_ADD_RULE, fd, landlockRuleNetPort, uintptr(unsafe.Pointer(&rule)), 0, 0, 0); errno != 0 {
				return
			}
		}
	}
	if unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0) == nil {
		_, _, _ = unix.Syscall(unix.SYS_LANDLOCK_RESTRICT_SELF, fd, 0, 0)
	}
}
