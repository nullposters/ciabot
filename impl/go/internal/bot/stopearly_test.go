package bot

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"testing"

	"github.com/nullposters/ciabot/impl/go/internal/config"
)

// A stop while the first request to Discord hangs is a clean exit. As an error, systemd would record a
// failed bot, which the next release starts again.
func TestRunStoppedDuringTheFirstRequest(t *testing.T) {
	next := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = next })
	for _, stopped := range []bool{true, false} {
		ctx, stop := context.WithCancel(context.Background())
		defer stop()
		http.DefaultTransport = roundTrip(func(*http.Request) (*http.Response, error) {
			if stopped {
				stop()
			}
			return nil, errors.New("no network")
		})

		err := run(ctx, config.Config{Token: "MTIzNDU2Nzg5MDEyMzQ1Njc4.x.y"}, nil, slog.New(slog.NewTextHandler(io.Discard, nil)), Build{}, false)

		if (err == nil) != stopped {
			t.Errorf("stopped = %t: run = %v", stopped, err)
		}
	}
}
