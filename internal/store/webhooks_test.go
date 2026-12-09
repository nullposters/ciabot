package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestWebhookCache(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()

	if _, err := s.Webhook(ctx, 100); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Webhook on empty cache err = %v, want ErrNotFound", err)
	}

	first := Webhook{ChannelID: 100, ID: 200, Token: "first-token"}
	if err := s.PutWebhook(ctx, first); err != nil {
		t.Fatal(err)
	}
	got, err := s.Webhook(ctx, 100)
	if err != nil {
		t.Fatal(err)
	}
	if got != first {
		t.Errorf("Webhook = %+v, want %+v", got, first)
	}

	// Replacing a channel's webhook (e.g. after it was deleted in Discord).
	second := Webhook{ChannelID: 100, ID: 300, Token: "second-token"}
	if err := s.PutWebhook(ctx, second); err != nil {
		t.Fatal(err)
	}
	got, err = s.Webhook(ctx, 100)
	if err != nil {
		t.Fatal(err)
	}
	if got != second {
		t.Errorf("after replace Webhook = %+v, want %+v", got, second)
	}

	if err := s.DeleteWebhook(ctx, 100); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Webhook(ctx, 100); !errors.Is(err, ErrNotFound) {
		t.Errorf("Webhook after delete err = %v, want ErrNotFound", err)
	}
	if err := s.DeleteWebhook(ctx, 100); err != nil {
		t.Errorf("deleting an uncached webhook: %v", err)
	}
}

func TestPutWebhookRequiresFields(t *testing.T) {
	s := openTemp(t)
	for _, w := range []Webhook{
		{ID: 2, Token: "t"},
		{ChannelID: 1, Token: "t"},
		{ChannelID: 1, ID: 2},
	} {
		if err := s.PutWebhook(context.Background(), w); err == nil {
			t.Errorf("PutWebhook(%v) accepted a webhook with a missing field", w)
		}
	}
}

func TestWebhookFormattingHidesToken(t *testing.T) {
	w := Webhook{ChannelID: 1, ID: 2, Token: "super-secret"}
	for _, verb := range []string{"%v", "%s", "%+v", "%#v"} {
		if out := fmt.Sprintf(verb, w); strings.Contains(out, "super-secret") {
			t.Errorf("%s printed the token: %s", verb, out)
		}
	}
}
