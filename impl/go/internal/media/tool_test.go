package media

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

// asTool runs this test binary as a tool that does what TestToolProcess does for mode.
func asTool(t *testing.T, mode string, tl tool) (string, error) {
	t.Helper()
	t.Setenv("CIABOT_TEST_TOOL", mode)
	tl.path = os.Args[0]
	if tl.memory == 0 {
		tl.memory = 1 << 40 // the race detector's own needs are huge
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	out, err := execRunner(ctx, tl, "-test.run=^TestToolProcess$")
	return strings.TrimSpace(string(out)), err
}

func TestToolProcess(t *testing.T) {
	mode, arg, _ := strings.Cut(os.Getenv("CIABOT_TEST_TOOL"), " ")
	switch mode {
	case "":
		t.Skip("only does something as a tool")
	case "leave": // starts another process and ends without waiting for it
		cmd := exec.Command(os.Args[0], "-test.run=^TestToolProcess$")
		cmd.Env = append(os.Environ(), "CIABOT_TEST_TOOL=wait")
		if err := cmd.Start(); err != nil {
			fmt.Println(err)
			os.Exit(1)
		}
		fmt.Println(cmd.Process.Pid)
	case "wait":
		time.Sleep(time.Minute)
	case "hold": // that many MiB
		n, _ := strconv.Atoi(arg)
		held := make([]byte, n<<20)
		for i := 0; i < len(held); i += 4096 {
			held[i] = 1
		}
		fmt.Println("held", len(held)>>20)
	case "dial":
		conn, err := net.DialTimeout("tcp", arg, 5*time.Second)
		if err == nil {
			conn.Close()
		}
		fmt.Println(err)
	case "count": // stdin
		n, err := io.Copy(io.Discard, os.Stdin)
		fmt.Println(n, err)
	}
	os.Exit(0)
}

func TestLeavesNothingRunning(t *testing.T) {
	out, err := asTool(t, "leave", tool{})
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(out)
	if err != nil {
		t.Fatalf("the tool said %q, want what it started", out)
	}
	for start := time.Now(); running(pid); time.Sleep(20 * time.Millisecond) {
		if time.Since(start) > 5*time.Second {
			t.Fatal("what the tool started is still running")
		}
	}
}

func TestToolStdin(t *testing.T) {
	const n = 1 << 20
	in := &closeCounter{Reader: io.LimitReader(zeros{}, n)}
	if out, err := asTool(t, "count", tool{stdin: in}); err != nil || out != fmt.Sprint(n, " <nil>") {
		t.Errorf("the tool read %q, %v; want %d bytes and the end", out, err, n)
	}
	if in.closed == 0 {
		t.Error("stdin wasn't closed")
	}
	// A tool that's done before its input is: nothing waits for the rest, which never ends here.
	in = &closeCounter{Reader: zeros{}}
	start := time.Now()
	if out, err := asTool(t, "hold 1", tool{stdin: in}); err != nil || out != "held 1" {
		t.Errorf("the tool said %q, %v", out, err)
	}
	if took := time.Since(start); took > stopGrace || in.closed == 0 {
		t.Errorf("it took %v, and stdin was closed %d times", took, in.closed)
	}
	// One that never starts.
	for range 50 {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		in = &closeCounter{Reader: zeros{}}
		if _, err := execRunner(ctx, tool{path: os.Args[0], memory: 1 << 40, stdin: in}, "-test.run=^TestToolProcess$"); err == nil || in.closed == 0 {
			t.Fatalf("a cancelled run = %v, and stdin was closed %d times", err, in.closed)
		}
	}
	if out, err := asTool(t, "count", tool{}); err != nil || out != "0 <nil>" {
		t.Errorf("without stdin the tool read %q, %v; want nothing", out, err)
	}
}

type closeCounter struct {
	io.Reader
	closed int
}

func (c *closeCounter) Close() error { c.closed++; return nil }
