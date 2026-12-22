package dossiertopics

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"path/filepath"
	"testing"
	"time"
)

func TestScoreStripsProtectedSpans(t *testing.T) {
	listener := listen(t)
	requests := make(chan request, 1)
	serveOne(t, listener, func(conn net.Conn) {
		var req request
		_ = json.NewDecoder(conn).Decode(&req)
		requests <- req
		_ = json.NewEncoder(conn).Encode(response{Version: 1, Result: Result{
			State: Match, Topic: "cooking", Similarity: .8,
		}})
	})
	client := NewClient(listener.Addr().String())
	topics := []Topic{{Name: "cooking", Examples: []string{"from scratch"}}}
	got, err := client.Score(context.Background(), "made `ignored code` dinner! <:food:22> <@1000> https://discord.com/foo", topics, .35)
	if err != nil || got != (Result{State: Match, Topic: "cooking", Similarity: .8}) {
		t.Fatalf("Score() = %+v, %v", got, err)
	}
	req := <-requests
	if req.Version != 1 || req.Text != "made dinner" || req.Threshold != .35 || len(req.Topics) != 1 {
		t.Fatalf("unexpected request: %+v", req)
	}
}

func TestScoreShortMessageNeedsNoWorker(t *testing.T) {
	client := NewClient("")
	topics := []Topic{{Name: "cooking", Examples: []string{"from scratch"}}}
	got, err := client.Score(context.Background(), "<@1> 🦀 same", topics, .35)
	if err != nil || got.State != Unscorable {
		t.Fatalf("Score() = %+v, %v", got, err)
	}
}

func TestScoreWorkerFailure(t *testing.T) {
	client := NewClient(filepath.Join(t.TempDir(), "unavailable.sock"))
	topics := []Topic{{Name: "cooking", Examples: []string{"from scratch"}}}
	got, err := client.Score(context.Background(), "two words", topics, .35)
	if err == nil || got.State != Unavailable {
		t.Fatalf("Score() = %+v, %v", got, err)
	}
}

func TestScoreContextDeadline(t *testing.T) {
	listener := listen(t)
	serveOne(t, listener, func(conn net.Conn) {
		// Read the request and then wait for the client to give up.
		_, _ = io.Copy(io.Discard, conn)
	})
	client := NewClient(listener.Addr().String())
	topics := []Topic{{Name: "cooking", Examples: []string{"from scratch"}}}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	got, err := client.Score(ctx, "two words", topics, .35)
	if !errors.Is(err, context.DeadlineExceeded) || got.State != Unavailable {
		t.Fatalf("Score() = %+v, %v", got, err)
	}
}

func listen(t *testing.T) net.Listener {
	t.Helper()
	// Relative addresses fit the Unix socket pathname limit even under long sandbox temp paths.
	t.Chdir(t.TempDir())
	listener, err := net.Listen("unix", "worker.sock")
	if err != nil {
		t.Skipf("Unix sockets unavailable: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	return listener
}

func serveOne(t *testing.T, listener net.Listener, serve func(net.Conn)) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		serve(conn)
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		<-done
	})
}

func TestAnalyzeAndLegacyWorkerFallback(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		name := "new worker"
		if legacy {
			name = "legacy worker"
		}
		t.Run(name, func(t *testing.T) {
			listener := listen(t)
			serveOne(t, listener, func(conn net.Conn) {
				var wire struct{ Operation, Text string }
				if err := json.NewDecoder(conn).Decode(&wire); err != nil {
					return
				}
				if legacy {
					_ = json.NewEncoder(conn).Encode(response{Version: 1, Result: Result{State: Unavailable}})
					return
				}
				if wire.Operation == "analyze" && wire.Text == "two words" {
					_ = json.NewEncoder(conn).Encode(Analysis{Version: 1, State: "ready", Scores: []float64{.5}, Rank: []int{0}})
				}
			})
			result, err := NewClient(listener.Addr().String()).Analyze(t.Context(), "two words", []Topic{{Name: "vibes", Examples: []string{"good vibes"}}}, []string{"words"})
			if legacy {
				if err == nil {
					t.Error("legacy worker appeared to support topic analysis")
				}
			} else if err != nil || len(result.Scores) != 1 || result.Scores[0] != .5 || len(result.Rank) != 1 || result.Rank[0] != 0 {
				t.Fatalf("analysis=%+v, err=%v", result, err)
			}
		})
	}
}
