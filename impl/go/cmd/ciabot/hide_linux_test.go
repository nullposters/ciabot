package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/nullposters/ciabot/impl/go/internal/config"
)

func TestHideProcess(t *testing.T) {
	if os.Getenv("CIABOT_TEST_HIDE") == "1" { // this test, run as the bot
		if err := hideProcess(); err != nil {
			fmt.Println(err)
			os.Exit(1)
		}
		dumpable, err := unix.PrctlRetInt(unix.PR_GET_DUMPABLE, 0, 0, 0, 0)
		fmt.Println(dumpable, err)
		_, _ = io.Copy(io.Discard, os.Stdin) // until the test is done
		os.Exit(0)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestHideProcess$")
	cmd.Env = append(os.Environ(), "CIABOT_TEST_HIDE=1")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Wait()
	defer stdin.Close()
	if line, err := bufio.NewReader(stdout).ReadString('\n'); line != "0 <nil>\n" {
		t.Fatalf("the process said %q, %v; want it hidden", line, err)
	}
	if os.Geteuid() == 0 {
		return // root can read any process
	}
	for _, name := range []string{"environ", "mem", "maps"} {
		f, err := os.Open(fmt.Sprintf("/proc/%d/%s", cmd.Process.Pid, name))
		if err == nil {
			f.Close()
		}
		if !errors.Is(err, fs.ErrPermission) {
			t.Errorf("opening its %s = %v, want it denied", name, err)
		}
	}
}

func TestMainHidesTheProcess(t *testing.T) {
	if dir := os.Getenv("CIABOT_TEST_MAIN"); dir != "" { // this test, run as the bot
		go func() {
			for { // until main has a tool running
				if _, err := os.Stat(filepath.Join(dir, "started")); err == nil {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			dumpable, err := unix.PrctlRetInt(unix.PR_GET_DUMPABLE, 0, 0, 0, 0)
			fmt.Println("dumpable:", dumpable, err)
			_ = os.WriteFile(filepath.Join(dir, "done"), nil, 0o600)
		}()
		os.Args = []string{"ciabot", "video", "https://www.instagram.com/reel/AbC_1-x/"}
		main()
	}
	dir := t.TempDir()
	// Stands in for yt-dlp, and fails once the check is made.
	script := `#!/bin/sh
if cat "/proc/$PPID/environ" >/dev/null 2>&1; then echo yes; else echo no; fi >"$CIABOT_TEST_MAIN/readable"
: >"$CIABOT_TEST_MAIN/started"
i=0
while [ ! -e "$CIABOT_TEST_MAIN/done" ] && [ $i -lt 200 ]; do sleep 0.05; i=$((i+1)); done
exit 1
`
	tool := filepath.Join(dir, "yt-dlp")
	if err := os.WriteFile(tool, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestMainHidesTheProcess$", "-test.timeout=30s")
	cmd.Env = append(os.Environ(), "CIABOT_TEST_MAIN="+dir, config.EnvYtDlp+"="+tool)
	out, _ := cmd.CombinedOutput() // main fails, like its yt-dlp
	if !strings.Contains(string(out), "dumpable: 0 <nil>\n") {
		t.Errorf("main left the process open to others:\n%s", out)
	}
	if os.Geteuid() == 0 {
		return // root can read any process
	}
	if got, err := os.ReadFile(filepath.Join(dir, "readable")); string(got) != "no\n" {
		t.Errorf("a tool could read the bot's environment: %q, %v", got, err)
	}
}
