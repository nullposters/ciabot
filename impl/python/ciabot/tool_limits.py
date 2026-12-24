"""Starts a video tool (yt-dlp, ffmpeg, ffprobe) under its limits, on Linux. A process can only be
limited from inside before it starts, so media.py runs this file first, by its path and with nothing
of the bot's packages:

    python -I -S tool_limits.py <memory> <network> <path> <argv...>

It sets the limits and turns into the tool, path with argv. memory is the most the tool's process
may allocate, in bytes; network is "1" when the tool may connect to port 443 (and 53, for names),
"0" for no connections at all. The same limits as the Go bot's (impl/go/internal/media/limit_linux.go).
"""

import ctypes
import os
import resource
import sys

# Landlock's system calls, the same numbers on every architecture.
_CREATE_RULESET, _ADD_RULE, _RESTRICT_SELF = 444, 445, 446
_CREATE_RULESET_VERSION = 1
_RULE_NET_PORT = 2
_ACCESS_NET_BIND_TCP, _ACCESS_NET_CONNECT_TCP = 1, 2
_PR_SET_NO_NEW_PRIVS = 38
_PR_SET_DUMPABLE = 4


class _RulesetAttr(ctypes.Structure):
    _fields_ = [("handled_access_fs", ctypes.c_uint64), ("handled_access_net", ctypes.c_uint64)]


class _NetPortAttr(ctypes.Structure):
    _pack_ = 1
    _fields_ = [("allowed_access", ctypes.c_uint64), ("port", ctypes.c_uint64)]


def limit_network(allowed: bool) -> bool:
    """Keeps this process, and what it turns into, from TCP connections: all of them, or with
    allowed, all but those to port 443 and to 53 for names. It takes a kernel with Landlock's network
    rules (6.7); on an older one the tools go without, and what they're asked to read is what limits
    them. Returns whether the limit is on."""
    libc = ctypes.CDLL(None, use_errno=True)
    libc.syscall.restype = ctypes.c_long
    abi = libc.syscall(_CREATE_RULESET, None, ctypes.c_size_t(0), ctypes.c_uint32(_CREATE_RULESET_VERSION))
    if abi < 4:
        return False
    attr = _RulesetAttr(0, _ACCESS_NET_BIND_TCP | _ACCESS_NET_CONNECT_TCP)
    fd = libc.syscall(_CREATE_RULESET, ctypes.byref(attr), ctypes.c_size_t(ctypes.sizeof(attr)), ctypes.c_uint32(0))
    if fd < 0:
        return False
    try:
        if allowed:
            for port in (443, 53):
                rule = _NetPortAttr(_ACCESS_NET_CONNECT_TCP, port)
                if libc.syscall(_ADD_RULE, ctypes.c_int(fd), ctypes.c_int(_RULE_NET_PORT), ctypes.byref(rule), 0) < 0:
                    return False
        if libc.prctl(_PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0) != 0:
            return False
        return libc.syscall(_RESTRICT_SELF, ctypes.c_int(fd), ctypes.c_uint32(0)) == 0
    finally:
        os.close(fd)


def hide_process() -> str:
    """Keeps this process's environment and memory to itself: other programs of the same user
    can't read them in /proc. It also means no core dumps. The bot runs it at startup; what it
    starts is dumpable again. Returns why it couldn't, "" when it did or there's no /proc."""
    if sys.platform != "linux":
        return ""
    try:
        libc = ctypes.CDLL(None, use_errno=True)
        if libc.prctl(_PR_SET_DUMPABLE, 0, 0, 0, 0) != 0:
            return os.strerror(ctypes.get_errno())
    except (OSError, AttributeError) as e:
        return str(e) or type(e).__name__
    return ""


def set_limits(memory: int) -> None:
    """No core dumps, and at most memory bytes allocated: what a process has asked for, which it
    can't get around by not touching it."""
    for what, most in ((resource.RLIMIT_CORE, 0), (resource.RLIMIT_DATA, memory)):
        _soft, hard = resource.getrlimit(what)
        if hard != resource.RLIM_INFINITY:
            most = min(most, hard)
        resource.setrlimit(what, (most, most))


def become_tool(memory: int, network: bool, path: str, argv: list[str]) -> None:
    """Sets this process's limits and replaces it with the tool. It only returns with an error."""
    # If the service runs out of memory all the same, the tool goes before the bot.
    try:
        with open("/proc/self/oom_score_adj", "w") as f:
            f.write("1000")
    except OSError:
        pass
    limit_network(network)
    set_limits(memory)
    os.execv(path, argv)


def main(args: list[str]) -> int:
    if len(args) < 4:
        print("usage: tool_limits.py <memory> <network> <path> <argv...>", file=sys.stderr)
        return 2
    try:
        become_tool(int(args[0]), args[1] == "1", args[2], args[3:])
    except (OSError, ValueError) as e:
        print(f"limits: {e}", file=sys.stderr)
    return 126


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
