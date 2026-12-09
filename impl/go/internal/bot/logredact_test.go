package bot

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"
)

func TestRedactSecrets(t *testing.T) {
	var buf bytes.Buffer
	log := redactSecrets(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))

	// What disgo logs on a rate limit, and with debug on, request and response bodies.
	log.Warn("rate limit exceeded", slog.String("endpoint", "https://discord.com/api/v10/webhooks/123/tok-ratelimit?wait=true"), slog.Int("retry_after", 2))
	log.Debug("new response", slog.String("body", `[{"id":"5","name":"CIABot","token": "tok-body"}]`))
	log.Error("failed", slog.Any("err", errors.New("POST /interactions/9/tok-interaction/callback: 500")))
	log.With(slog.String("url", "/webhooks/1/tok-with")).Info("x", slog.Group("g", slog.String("u", "/webhooks/2/tok-group/messages/3")))
	log.Info("message mentions /webhooks/4/tok-message")

	out := buf.String()
	if strings.Contains(out, "tok-") {
		t.Errorf("a token reached the log:\n%s", out)
	}
	for _, want := range []string{"/webhooks/123/<redacted>?wait=true", "retry_after=2", "/interactions/9/<redacted>/callback", "/webhooks/2/<redacted>/messages/3"} {
		if !strings.Contains(out, want) {
			t.Errorf("log lacks %q:\n%s", want, out)
		}
	}
}

func TestRedactLeavesOtherTextAlone(t *testing.T) {
	for _, s := range []string{"guild_id=1000", "https://discord.com/channels/1/2/3", "/webhooks/abc/def"} {
		if got := scrubSecrets(s); got != s {
			t.Errorf("scrubSecrets(%q) = %q", s, got)
		}
	}
}
