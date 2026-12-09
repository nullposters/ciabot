package bot

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
)

// secretPatterns find webhook and interaction tokens in log text. disgo logs REST endpoint URLs
// (for a webhook: /webhooks/{id}/{token}) on rate limits and errors, and request and response
// bodies at debug level (a webhook listing carries "token" fields).
var secretPatterns = []struct {
	re   *regexp.Regexp
	repl string
}{
	{regexp.MustCompile(`(/(?:webhooks|interactions)/\d+/)[^/?\s"']+`), "${1}<redacted>"},
	{regexp.MustCompile(`("token"\s*:\s*")[^"]*(")`), "${1}<redacted>${2}"},
}

// scrubSecrets blanks every token secretPatterns finds in s.
func scrubSecrets(s string) string {
	for _, p := range secretPatterns {
		s = p.re.ReplaceAllString(s, p.repl)
	}
	return s
}

// redactSecrets returns a logger that blanks webhook and interaction tokens in messages and
// attribute values before they reach log's handler. Give it to disgo, which logs request URLs.
func redactSecrets(log *slog.Logger) *slog.Logger {
	return slog.New(redactingHandler{next: log.Handler()})
}

type redactingHandler struct{ next slog.Handler }

func (h redactingHandler) Enabled(ctx context.Context, l slog.Level) bool {
	return h.next.Enabled(ctx, l)
}

func (h redactingHandler) Handle(ctx context.Context, r slog.Record) error {
	out := slog.NewRecord(r.Time, r.Level, scrubSecrets(r.Message), r.PC)
	r.Attrs(func(a slog.Attr) bool {
		out.AddAttrs(redactAttr(a))
		return true
	})
	return h.next.Handle(ctx, out)
}

func (h redactingHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	clean := make([]slog.Attr, len(attrs))
	for i, a := range attrs {
		clean[i] = redactAttr(a)
	}
	return redactingHandler{next: h.next.WithAttrs(clean)}
}

func (h redactingHandler) WithGroup(name string) slog.Handler {
	return redactingHandler{next: h.next.WithGroup(name)}
}

// redactAttr redacts an attribute's value. Strings, errors and other values that print as text
// are redacted as text; numbers, bools, times and durations can't hold a token and pass through.
func redactAttr(a slog.Attr) slog.Attr {
	v := a.Value.Resolve()
	switch v.Kind() {
	case slog.KindString:
		return slog.String(a.Key, scrubSecrets(v.String()))
	case slog.KindGroup:
		group := v.Group()
		clean := make([]any, len(group))
		for i, g := range group {
			clean[i] = redactAttr(g)
		}
		return slog.Group(a.Key, clean...)
	case slog.KindAny:
		return slog.String(a.Key, scrubSecrets(fmt.Sprint(v.Any())))
	}
	return slog.Attr{Key: a.Key, Value: v}
}
