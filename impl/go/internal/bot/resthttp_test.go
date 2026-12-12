package bot

import (
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/disgoorg/disgo/rest"
)

// roundTrip is an http.RoundTripper made of a func.
type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRestTransport(t *testing.T) {
	const timeout = 20 * time.Second
	var seen *http.Request
	var fail error
	tr := restTransport{timeout: timeout, next: roundTrip(func(r *http.Request) (*http.Response, error) {
		seen = r
		if fail != nil {
			return nil, fail
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("{}")), Request: r}, nil
	})}
	// left is how long the request that went out has, 0 if it has no deadline.
	left := func() time.Duration {
		deadline, ok := seen.Context().Deadline()
		if !ok {
			return 0
		}
		return time.Until(deadline)
	}
	within := func(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
		if d == 0 {
			return context.WithCancel(ctx)
		}
		return context.WithTimeout(ctx, d)
	}
	for _, tt := range []struct {
		name string
		own  bool
		has  time.Duration // the request's own deadline; 0: none
		want time.Duration
	}{
		{"a request without a deadline", false, 0, timeout},
		{"one with more time than that", false, time.Minute, timeout},
		{"one with less", false, 5 * time.Second, 5 * time.Second},
		{"a video's post", true, time.Minute, time.Minute},
		{"a video's post with little time left", true, 5 * time.Second, 5 * time.Second},
		{"one marked like a video's post, without a deadline", true, 0, timeout},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := within(context.Background(), tt.has)
			defer cancel()
			if tt.own {
				ctx = ownTime(ctx)
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://discord.test/api", nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := tr.RoundTrip(req)
			if err != nil {
				t.Fatal(err)
			}
			if got := left(); got > tt.want || got < tt.want-2*time.Second {
				t.Errorf("the request went out with %v, want %v", got, tt.want)
			}
			// The time covers reading the answer, and ends with it.
			if err := seen.Context().Err(); err != nil {
				t.Errorf("the request's context ended before its answer was read: %v", err)
			}
			if body, err := io.ReadAll(resp.Body); err != nil || string(body) != "{}" {
				t.Errorf("the answer reads as %q, %v", body, err)
			}
			if err := resp.Body.Close(); err != nil {
				t.Error(err)
			}
			if own := tt.own && tt.has > 0; own != (seen.Context().Err() == nil) {
				t.Errorf("after the answer was closed the request's context says %v; want it ended, unless it's the caller's own: %v", seen.Context().Err(), own)
			}
			if req.Context() != ctx {
				t.Error("the caller's request was changed")
			}
		})
	}

	// A request that fails gives its time back at once.
	fail = errors.New("connection reset")
	req, err := http.NewRequest(http.MethodGet, "https://discord.test/api", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tr.RoundTrip(req); !errors.Is(err, fail) {
		t.Errorf("RoundTrip = %v, want the failure", err)
	}
	if seen.Context().Err() == nil {
		t.Error("the failed request's context is still running")
	}

	// The client the bot gives disgo: no time limit of its own, which no request could get out of,
	// and disgo's 20 seconds for each request through the transport.
	client := restHTTPClient()
	if tr, ok := client.Transport.(restTransport); !ok || tr.timeout != restTimeout || tr.next != http.DefaultTransport || client.Timeout != 0 {
		t.Errorf("restHTTPClient() = %+v, want restTimeout by request over the default transport", client)
	}
	if restTimeout != timeout {
		t.Errorf("restTimeout = %v, want disgo's %v", restTimeout, timeout)
	}
}

func TestVideoPostOutlastsRestTimeout(t *testing.T) {
	// Discord's API as a server that takes 300 ms over every answer, and a REST client that gives a
	// request 50 ms: the upload of a video on a slow line, at a fraction of the scale. The video's
	// post goes through, since it's held to the time the bot gave it; the link's reply after it is
	// cut like any request.
	type request struct{ method, path, kind string }
	var mu sync.Mutex
	var answered []request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		select {
		case <-time.After(300 * time.Millisecond):
		case <-r.Context().Done():
			return
		}
		kind, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		mu.Lock()
		answered = append(answered, request{r.Method, r.URL.Path, kind})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"id":"9999","channel_id":"2000"}`)
	}))
	defer srv.Close()
	client := rest.NewClient("made-up-token", rest.WithURL(srv.URL),
		rest.WithHTTPClient(&http.Client{Transport: restTransport{next: http.DefaultTransport, timeout: 50 * time.Millisecond}}))
	defer client.Close(context.Background())

	h, _ := newUploadHarness(uploadPerms())
	h.f.api = rest.New(client)
	h.run("https://instagram.com/reel/AbC https://x.com/a/status/1", outcome{})

	mu.Lock()
	defer mu.Unlock()
	if want := []request{{http.MethodPost, "/channels/2000/messages", "multipart/form-data"}}; len(answered) != 1 || answered[0] != want[0] {
		t.Errorf("the server answered %+v, want the video's post alone: %+v", answered, want)
	}
	logs := h.logs.String()
	if !strings.Contains(logs, "uploaded the video") || strings.Contains(logs, "video reply failed") {
		t.Errorf("the video's post was cut short:\n%s", logs)
	}
	if !strings.Contains(logs, "embed fixes: reply failed") || !strings.Contains(logs, "deadline exceeded") {
		t.Errorf("the link's reply wasn't held to the REST client's time:\n%s", logs)
	}
}
