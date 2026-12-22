package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"testing"

	"golang.org/x/sys/unix"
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
