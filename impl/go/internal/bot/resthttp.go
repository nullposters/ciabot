package bot

import (
	"context"
	"io"
	"net/http"
	"time"
)

// restTimeout is how long a request to Discord's REST API gets, from sending it to the end of the
// answer. It's what disgo's own HTTP client gives every request.
const restTimeout = 20 * time.Second

type ownTimeKey struct{}

// ownTime marks ctx for a request that is held to ctx's deadline and not to restTimeout: a video's
// post, whose body is the video. A context without a deadline gets restTimeout all the same.
func ownTime(ctx context.Context) context.Context {
	return context.WithValue(ctx, ownTimeKey{}, true)
}

// hasOwnTime reports whether ctx was marked by ownTime and has a deadline.
func hasOwnTime(ctx context.Context) bool {
	_, bounded := ctx.Deadline()
	return bounded && ctx.Value(ownTimeKey{}) != nil
}

// restHTTPClient is the HTTP client for Discord's REST API. Like disgo's own it ends a request after
// restTimeout, except one whose context ownTime marked. disgo's does it with a timeout on the client,
// which no request can get out of; this one does it request by request.
func restHTTPClient() *http.Client {
	return &http.Client{Transport: restTransport{next: http.DefaultTransport, timeout: restTimeout}}
}

// restTransport gives each request timeout, unless its context was marked by ownTime.
type restTransport struct {
	next    http.RoundTripper
	timeout time.Duration
}

func (t restTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if hasOwnTime(r.Context()) {
		return t.next.RoundTrip(r)
	}
	ctx, cancel := context.WithTimeout(r.Context(), t.timeout)
	resp, err := t.next.RoundTrip(r.WithContext(ctx))
	if err != nil {
		cancel()
		return nil, err
	}
	// The answer is read within the same time; closing it ends the wait for that.
	resp.Body = &cancelOnClose{resp.Body, cancel}
	return resp, nil
}

// CloseIdleConnections lets the client close the connections it keeps, as it does at shutdown.
func (t restTransport) CloseIdleConnections() {
	if c, ok := t.next.(interface{ CloseIdleConnections() }); ok {
		c.CloseIdleConnections()
	}
}

// cancelOnClose is an answer's body that calls cancel once it's closed.
type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *cancelOnClose) Close() error {
	err := b.ReadCloser.Close()
	b.cancel()
	return err
}
