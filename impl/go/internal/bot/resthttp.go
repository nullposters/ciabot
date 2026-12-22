package bot

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/disgoorg/disgo"
	disgobot "github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/rest"
)

// errNotSent marks a request that never went out, because its time ended (or would have) while it
// waited for a rate limit. Discord hasn't done it.
var errNotSent = errors.New("not sent, rate limited")

// newClient makes the Discord client with the bot's REST setup (restClientOpts). Every client has to come
// from here: without the bot's rate limiter, a replay that was never sent counts as maybe posted. log
// should redact secrets, since disgo logs URLs with webhook tokens.
func newClient(token string, log *slog.Logger, opts ...disgobot.ConfigOpt) (*disgobot.Client, error) {
	return disgo.New(token, append([]disgobot.ConfigOpt{
		disgobot.WithLogger(log),
		disgobot.WithRestClientConfigOpts(restClientOpts(log)...),
	}, opts...)...)
}

// restClientOpts sets up disgo's REST client: the bot's HTTP client, and a rate limiter that says so
// when a request wasn't sent.
func restClientOpts(log *slog.Logger) []rest.ClientConfigOpt {
	return []rest.ClientConfigOpt{
		rest.WithHTTPClient(restHTTPClient()),
		rest.WithRateLimiter(sendLimiter{rest.NewRateLimiter(rest.WithRateLimiterLogger(log))}),
	}
}

// sendLimiter is disgo's rate limiter, with errNotSent on the errors of its wait. disgo returns those
// before it sends anything; after a 429 it waits again, and that answer was a refusal too.
type sendLimiter struct{ rest.RateLimiter }

func (l sendLimiter) Wait(ctx context.Context, endpoint *rest.CompiledEndpoint) error {
	if err := l.RateLimiter.Wait(ctx, endpoint); err != nil {
		return fmt.Errorf("%w: %w", errNotSent, err)
	}
	return nil
}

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
