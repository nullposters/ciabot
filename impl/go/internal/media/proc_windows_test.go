package media

import (
	"testing"

	"golang.org/x/sys/windows"
)

func running(pid int) bool {
	p, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		return false
	}
	defer windows.CloseHandle(p)
	ev, _ := windows.WaitForSingleObject(p, 0)
	return ev == uint32(windows.WAIT_TIMEOUT)
}

func TestToolMemoryLimit(t *testing.T) {
	if out, err := asTool(t, "hold 100", tool{memory: 256 << 20}); err != nil || out != "held 100" {
		t.Errorf("100 MiB under a limit of 256: %q, %v", out, err)
	}
	if out, err := asTool(t, "hold 400", tool{memory: 256 << 20}); err == nil {
		t.Errorf("400 MiB under a limit of 256: %q, want it to fail", out)
	}
}
