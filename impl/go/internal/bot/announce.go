package bot

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
)

// Build describes the running binary, for the new-build announcement.
type Build struct {
	Version string    // main.version: "r37-<commit>" for a release, "dev" otherwise
	Started time.Time // when the process started
	Signed  bool      // the binary is a signed release; checked by updater.CheckSelf
	KeyID   string    // the signing key's id when Signed
	History string    // commit, parents and subject from git log --topo-order
}

// announcedFile keeps the last version announced. It sits next to the database rather than in it:
// a schema change would stop an older release from opening the database after a rollback.
const announcedFile = "announced-version"

// announceTimeout bounds the announcement once the gateway is up.
const announceTimeout = 30 * time.Second

// repoURL is where release and commit links in the announcement point.
const repoURL = "https://github.com/nullposters/ciabot"

// messageAPI is the part of Discord's REST API the announcement uses. *rest.Rest implements it.
type messageAPI interface {
	CreateMessage(channelID snowflake.ID, create discord.MessageCreate, opts ...rest.RequestOpt) (*discord.Message, error)
}

// announcer posts one message to a channel when the bot starts on a build it hasn't announced.
type announcer struct {
	api     messageAPI
	channel snowflake.ID
	build   Build
	file    string // path of announcedFile
	log     *slog.Logger
}

// run posts the announcement unless this version was announced already. The version is recorded
// only once the post is up, so a failed post is tried again on the next start. Failures are
// logged; they never stop the bot.
func (a *announcer) run(ctx context.Context) {
	last, err := os.ReadFile(a.file)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		a.log.Warn("can't read the last announced build; announcing this one", slog.String("file", a.file), slog.Any("err", err))
	}
	previous := strings.TrimSpace(string(last))
	if previous == a.build.Version {
		a.log.Info("build already announced", slog.String("version", a.build.Version))
		return
	}
	ctx, cancel := context.WithTimeout(ctx, announceTimeout)
	defer cancel()
	if _, err := a.api.CreateMessage(a.channel, announceMessage(a.build, previous), rest.WithCtx(ctx)); err != nil {
		a.log.Warn("couldn't announce the new build",
			slog.String("channel_id", a.channel.String()),
			slog.String("hint", permissionHint(err, "View Channel and Send Messages")),
			slog.Any("err", err))
		return
	}
	if err := writeFileAtomic(a.file, []byte(a.build.Version+"\n")); err != nil {
		a.log.Error("announced the new build but couldn't record it; it will be announced again", slog.String("file", a.file), slog.Any("err", err))
		return
	}
	a.log.Info("announced the new build", slog.String("version", a.build.Version), slog.String("previous", previous), slog.String("channel_id", a.channel.String()))
}

// announceMessage is the announcement for b; previous is the last version announced, if any.
func announceMessage(b Build, previous string) discord.MessageCreate {
	var sb strings.Builder
	fmt.Fprintf(&sb, "**CIABot is up on a new build:** %s\n", describeVersion(b.Version))
	if previous != "" {
		fmt.Fprintf(&sb, "Previous: %s\n", describeVersion(previous))
	}
	if b.Signed {
		fmt.Fprintf(&sb, "Signed release, checked against key `%s`\n", b.KeyID)
	} else {
		sb.WriteString("Unsigned build\n")
	}
	unix := b.Started.Unix()
	fmt.Fprintf(&sb, "Up since <t:%d:f> (<t:%d:R>)", unix, unix)
	appendChangelog(&sb, b, previous)
	return discord.MessageCreate{Content: sb.String(), AllowedMentions: noMentions()}
}

// describeVersion renders "r37-<commit>" as linked release and short commit, and anything else
// (a dev build) as code.
func describeVersion(v string) string {
	tag, commit, ok := releaseVersion(v)
	if !ok {
		return "`" + strings.ReplaceAll(v, "`", "'") + "`"
	}
	return fmt.Sprintf("[`%s`](<%s/releases/tag/%s>) (commit [`%s`](<%s/commit/%s>))", tag, repoURL, tag, commit[:7], repoURL, commit)
}

func releaseVersion(v string) (tag, commit string, ok bool) {
	tag, commit, ok = strings.Cut(v, "-")
	return tag, commit, ok && isReleaseTag(tag) && len(commit) >= 7 && isHex(commit)
}

func isReleaseTag(s string) bool {
	if len(s) < 2 || s[0] != 'r' || s[1] == '0' {
		return false
	}
	for _, c := range s[1:] {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func isHex(s string) bool {
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return s != ""
}

// writeFileAtomic replaces path with data by writing a temporary file and renaming it over.
func writeFileAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // no-op once renamed
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
