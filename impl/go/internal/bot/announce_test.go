package bot

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
)

type fakeMessageAPI struct {
	posts []discord.MessageCreate
	to    []snowflake.ID
	err   error
}

func (f *fakeMessageAPI) CreateMessage(channelID snowflake.ID, create discord.MessageCreate, _ ...rest.RequestOpt) (*discord.Message, error) {
	f.to = append(f.to, channelID)
	f.posts = append(f.posts, create)
	if f.err != nil {
		return nil, f.err
	}
	return &discord.Message{}, nil
}

var announceStart = time.Unix(1797000000, 0)

func newAnnouncer(t *testing.T, api messageAPI, version string) (*announcer, *bytes.Buffer) {
	t.Helper()
	var logs bytes.Buffer
	return &announcer{
		api:     api,
		channel: 42,
		build:   Build{Version: version, Started: announceStart, Signed: true, KeyID: "44272C3EB9F1655E"},
		file:    filepath.Join(t.TempDir(), announcedFile),
		log:     slog.New(slog.NewTextHandler(&logs, nil)),
	}, &logs
}

func TestAnnounceOncePerVersion(t *testing.T) {
	api := &fakeMessageAPI{}
	a, _ := newAnnouncer(t, api, "r37-b60bc927c711")

	a.run(context.Background())
	a.run(context.Background()) // a restart on the same build

	if len(api.posts) != 1 || api.to[0] != 42 {
		t.Fatalf("posts = %d to %v, want one to channel 42", len(api.posts), api.to)
	}
	got, _ := os.ReadFile(a.file)
	if strings.TrimSpace(string(got)) != "r37-b60bc927c711" {
		t.Fatalf("recorded %q", got)
	}

	// The next build announces again and names this one as previous.
	a.build.Version = "r38-0123456789ab"
	previousHash := "b60bc927c711" + strings.Repeat("1", 28)
	currentHash := "0123456789ab" + strings.Repeat("2", 28)
	a.build.History = fmt.Sprintf("%s\t%s\tAdded the changelog\n%s\t\tPrevious release\n", currentHash, previousHash, previousHash)
	a.run(context.Background())
	if len(api.posts) != 2 {
		t.Fatalf("posts = %d, want 2", len(api.posts))
	}
	if c := api.posts[1].Content; !strings.Contains(c, "Previous: [`r37`]") || !strings.Contains(c, "`r38`") ||
		!strings.Contains(c, "Commits since the previous build (1)") || !strings.Contains(c, "Added the changelog") {
		t.Fatalf("second announcement = %q", c)
	}
}

func TestAnnounceFailureIsRetriedNextStart(t *testing.T) {
	api := &fakeMessageAPI{err: errors.New("Missing Access")}
	a, logs := newAnnouncer(t, api, "r37-b60bc927c711")

	a.run(context.Background())

	if _, err := os.Stat(a.file); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("version recorded after a failed post: %v", err)
	}
	if !strings.Contains(logs.String(), "couldn't announce the new build") {
		t.Fatalf("failure not logged: %s", logs)
	}
	api.err = nil
	a.run(context.Background())
	if len(api.posts) != 2 {
		t.Fatalf("posts = %d, want a retry", len(api.posts))
	}
}

func TestAnnounceMessage(t *testing.T) {
	b := Build{Version: "r37-b60bc927c711", Started: announceStart, Signed: true, KeyID: "44272C3EB9F1655E"}
	m := announceMessage(b, "r36-e9dc346bbd33")
	want := "**CIABot is up on a new build:** [`r37`](<https://github.com/nullposters/ciabot/releases/tag/r37>) (commit [`b60bc92`](<https://github.com/nullposters/ciabot/commit/b60bc927c711>))\n" +
		"Previous: [`r36`](<https://github.com/nullposters/ciabot/releases/tag/r36>) (commit [`e9dc346`](<https://github.com/nullposters/ciabot/commit/e9dc346bbd33>))\n" +
		"Signed release, checked against key `44272C3EB9F1655E`\n" +
		"Up since <t:1797000000:f> (<t:1797000000:R>)"
	if m.Content != want {
		t.Fatalf("content =\n%s\nwant\n%s", m.Content, want)
	}
	if m.AllowedMentions == nil || len(m.AllowedMentions.Parse) != 0 {
		t.Fatalf("announcement may ping: %+v", m.AllowedMentions)
	}

	b = Build{Version: "dev", Started: announceStart}
	m = announceMessage(b, "")
	if !strings.HasPrefix(m.Content, "**CIABot is up on a new build:** `dev`\nUnsigned build\n") || strings.Contains(m.Content, "Previous") {
		t.Fatalf("dev content = %q", m.Content)
	}
}

func TestDescribeVersion(t *testing.T) {
	for v, want := range map[string]string{
		"dev":               "`dev`",
		"r37":               "`r37`",
		"r37-xyz1234":       "`r37-xyz1234`",
		"r37-abc12":         "`r37-abc12`",
		"r07-b60bc927c711":  "`r07-b60bc927c711`",
		"weird`name":        "`weird'name`",
		"r5-0123456789abcd": "[`r5`](<https://github.com/nullposters/ciabot/releases/tag/r5>) (commit [`0123456`](<https://github.com/nullposters/ciabot/commit/0123456789abcd>))",
	} {
		if got := describeVersion(v); got != want {
			t.Errorf("describeVersion(%q) = %q, want %q", v, got, want)
		}
	}
}
