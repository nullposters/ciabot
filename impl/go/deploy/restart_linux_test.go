package deploy_test

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestMain lets a copy of this test binary stand in for a running bot.
func TestMain(m *testing.M) {
	if os.Getenv("FAKE_BOT") != "" {
		_, _ = io.Copy(io.Discard, os.Stdin) // until the test closes it or ends
		return
	}
	os.Exit(m.Run())
}

// host is an updater state directory and a stub systemctl.
type host struct {
	dir   string
	props map[string]string // what "systemctl show ciabot.service" answers
}

func newHost(t *testing.T) *host {
	t.Helper()
	h := &host{dir: t.TempDir(), props: map[string]string{}}
	h.props["LoadState"], h.props["UnitFileState"] = "loaded", "enabled"
	h.props["ExecStart"] = "{ path=" + h.dir + "/state/current/ciabot ; argv[]=" + h.dir + "/state/current/ciabot ; ignore_errors=no }"
	h.write(t, "bin/systemctl", `#!/bin/sh
case $1 in
show) [ "$2 $4 $5" = "-p --value --timestamp=us+utc" ] && cat "$STUB/$6/$3" ;;
*) echo "$*" >> "$STUB/calls" ;;
esac
`, 0o755)
	return h
}

func (h *host) write(t *testing.T, name, body string, mode os.FileMode) {
	t.Helper()
	p := filepath.Join(h.dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
}

// release installs a release the way the updater does, as a copy of this test binary.
func (h *host) release(t *testing.T, tag string) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	h.write(t, "state/releases/"+tag+"/ciabot", string(b), 0o755)
	h.link(t, tag)
}

func (h *host) link(t *testing.T, tag string) {
	t.Helper()
	tmp := filepath.Join(h.dir, "state/.current.tmp")
	if err := os.Symlink("releases/"+tag, tmp); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, filepath.Join(h.dir, "state/current")); err != nil {
		t.Fatal(err)
	}
}

// started says the bot was last started now, at a time clearly apart from links made before and after.
func (h *host) started() {
	time.Sleep(20 * time.Millisecond)
	h.props["ExecMainStartTimestamp"] = time.Now().UTC().Format("Mon 2006-01-02 15:04:05.000000 UTC")
	time.Sleep(20 * time.Millisecond)
}

// run starts the current release as the bot.
func (h *host) run(t *testing.T) {
	t.Helper()
	cmd := exec.Command(filepath.Join(h.dir, "state/current/ciabot"))
	cmd.Env = append(os.Environ(), "FAKE_BOT=1")
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { in.Close(); _ = cmd.Wait() })
	h.started()
	h.props["ActiveState"], h.props["MainPID"] = "active", strconv.Itoa(cmd.Process.Pid)
}

func (h *host) fail(result string) {
	h.started()
	h.props["ActiveState"], h.props["Result"], h.props["MainPID"] = "failed", result, "0"
}

func (h *host) answer(t *testing.T, unit string, props map[string]string) {
	t.Helper()
	for k, v := range props {
		h.write(t, unit+"/"+k, v+"\n", 0o644)
	}
}

// check runs the script and returns what it told systemd to do.
func (h *host) check(t *testing.T, units ...string) (string, error) {
	t.Helper()
	h.answer(t, "ciabot.service", h.props)
	cmd := exec.Command("sh", append([]string{"ciabot-restart-if-new.sh"}, units...)...)
	cmd.Env = append(os.Environ(), "PATH="+filepath.Join(h.dir, "bin")+":"+os.Getenv("PATH"), "STUB="+h.dir,
		"CIABOT_UPDATER_STATE="+filepath.Join(h.dir, "state"))
	out, err := cmd.CombinedOutput()
	t.Logf("script: %v\n%s", err, out)
	calls, _ := os.ReadFile(filepath.Join(h.dir, "calls"))
	return strings.ReplaceAll(strings.TrimSpace(string(calls)), "\n", "; "), err
}

func TestRestartIfNew(t *testing.T) {
	const restart = "try-restart ciabot.service"
	const start = "reset-failed ciabot.service; start ciabot.service"
	for _, tc := range []struct {
		name string
		do   func(t *testing.T, h *host)
		want string
	}{
		{"running the installed release", func(t *testing.T, h *host) { h.run(t) }, ""},
		{"running, new release", func(t *testing.T, h *host) { h.run(t); h.release(t, "r2") }, restart},
		{"running a pruned release", func(t *testing.T, h *host) {
			h.run(t)
			h.release(t, "r2")
			if err := os.RemoveAll(filepath.Join(h.dir, "state/releases/r1")); err != nil {
				t.Fatal(err)
			}
		}, restart},
		{"failed, new release", func(t *testing.T, h *host) { h.fail("exit-code"); h.release(t, "r2") }, start},
		{"failed, rolled back", func(t *testing.T, h *host) { h.release(t, "r2"); h.fail("exit-code"); h.link(t, "r1") }, start},
		{"failed on the installed release", func(t *testing.T, h *host) { h.fail("exit-code") }, ""},
		{"failed, but not on an updater release", func(t *testing.T, h *host) {
			h.props["ExecStart"] = "{ path=/usr/local/bin/ciabot ; argv[]=/usr/local/bin/ciabot ; ignore_errors=no }"
			h.fail("exit-code")
			h.release(t, "r2")
		}, ""},
		{"failed without ever starting", func(t *testing.T, h *host) {
			h.fail("resources")
			h.props["ExecMainStartTimestamp"] = ""
			h.release(t, "r2")
		}, ""},
		{"stopped by hand, new release", func(t *testing.T, h *host) {
			h.fail("success")
			h.props["ActiveState"] = "inactive"
			h.release(t, "r2")
		}, ""},
		{"stopped by hand but too slowly, new release", func(t *testing.T, h *host) { h.fail("timeout"); h.release(t, "r2") }, ""},
		{"failed, then disabled by hand, new release", func(t *testing.T, h *host) {
			h.fail("exit-code")
			h.props["UnitFileState"] = "disabled"
			h.release(t, "r2")
		}, ""},
		{"waiting to restart, new release", func(t *testing.T, h *host) {
			h.fail("exit-code")
			h.props["ActiveState"] = "activating"
			h.release(t, "r2")
		}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHost(t)
			h.release(t, "r1")
			tc.do(t, h)

			if got, err := h.check(t); got != tc.want || err != nil {
				t.Fatalf("systemctl calls = %q, %v, want %q", got, err, tc.want)
			}
		})
	}
}

// One updater can serve several bots. Trouble with one of them doesn't keep the others back.
func TestRestartIfNewSeveralUnits(t *testing.T) {
	h := newHost(t)
	h.release(t, "r1")
	h.run(t)
	h.answer(t, "gone.service", map[string]string{"LoadState": "not-found"})
	h.answer(t, "second.service", h.props)
	h.release(t, "r2")

	got, err := h.check(t, "gone.service", "ciabot.service", "second.service")

	if want := "try-restart ciabot.service; try-restart second.service"; got != want || err == nil {
		t.Fatalf("systemctl calls = %q, %v, want %q and an error for gone.service", got, err, want)
	}
}
