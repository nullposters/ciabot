// Command ciabot runs the CIABot Discord bot.
package main

import (
	"cmp"
	"context"
	"embed"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/disgoorg/disgo"

	"github.com/nullposters/ciabot/impl/go/deploy"
	"github.com/nullposters/ciabot/impl/go/internal/bot"
	"github.com/nullposters/ciabot/impl/go/internal/config"
	"github.com/nullposters/ciabot/impl/go/internal/media"
	"github.com/nullposters/ciabot/impl/go/internal/store"
	"github.com/nullposters/ciabot/impl/go/internal/updater"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

// The release workflow supplies commits.tsv. Local builds can run without it.
//
//go:embed all:buildinfo
var buildInfo embed.FS

func main() {
	if err := hideProcess(); err != nil {
		fmt.Fprintln(os.Stderr, "ciabot: hide the process:", err)
	}
	if len(os.Args) > 1 && os.Args[1] == "video" {
		os.Exit(videoCmd(os.Args[2:]))
	}
	os.Exit(run())
}

// videoCmd fetches one post's video the way an upload would, without Discord, and reports what it
// got and how it was made; the video isn't kept. For checking a host:
// ciabot video https://www.instagram.com/reel/<id>/
// -limit (MiB) tries another upload limit: a small one shows the ffmpeg paths working, a smaller
// rendition where the site has one and a re-encode where it doesn't.
func videoCmd(args []string) int {
	fs := flag.NewFlagSet("video", flag.ContinueOnError)
	limit := fs.Int64("limit", 20, "upload limit in MiB, 1 to 100")
	if err := fs.Parse(args); err != nil || fs.NArg() != 1 || *limit < 1 || *limit > 100 {
		fmt.Fprintln(os.Stderr, "usage: ciabot video [-limit MiB] <link>")
		return 2
	}
	ytdlp := strings.TrimSpace(os.Getenv(config.EnvYtDlp))
	if strings.EqualFold(ytdlp, media.Off) {
		fmt.Fprintf(os.Stderr, "%s=off: video uploads are switched off\n", config.EnvYtDlp)
		return 1
	}
	tools, err := media.FindTools(ytdlp)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Printf("yt-dlp %s, ffmpeg %q, ffprobe %q\n", tools.YtDlp, tools.FFmpeg, tools.FFprobe)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	f := media.New(tools)
	f.MaxBytes = *limit << 20
	return fetchVideo(ctx, os.Stdout, f, fs.Arg(0), *limit<<20)
}

// videoFetchTimeout bounds the fetch of ciabot video. A re-encode comes on top, with the budget
// the bot gives it.
const videoFetchTimeout = 2 * time.Minute

// fetchVideo is what ciabot video does once it has a fetcher: it fetches link's video, takes the
// offer of a re-encode when the fetch ends in one, as the bot does, and writes to w what it got,
// from which of yt-dlp's formats and how, or why it got nothing. It returns the exit code.
func fetchVideo(ctx context.Context, w io.Writer, f interface {
	Fetch(context.Context, string, int64) (*media.Video, error)
}, link string, limit int64) int {
	start := time.Now()
	fctx, cancel := context.WithTimeout(ctx, videoFetchTimeout)
	v, err := f.Fetch(fctx, link, limit)
	cancel()
	var enc media.Reencoder
	if errors.As(err, &enc) {
		cause := errors.Unwrap(enc)
		if cause == nil {
			cause = enc
		}
		fmt.Fprintf(w, "re-encoding: %v\n", cause)
		ectx, cancel := context.WithTimeout(ctx, media.EncodeBudget)
		v, err = enc.Run(ectx)
		cancel()
	}
	if err != nil {
		fmt.Fprintf(w, "no video after %v: %v\n", time.Since(start).Round(time.Millisecond), err)
		return 1
	}
	fmt.Fprintf(w, "ok: %s, %.2f MiB, %s, format %s, %v\n", v.Name, float64(len(v.Data))/(1<<20), v.How, v.Format, time.Since(start).Round(time.Millisecond))
	return 0
}

func run() int {
	started := time.Now()
	log := slog.New(slog.NewTextHandler(os.Stdout, nil))
	slog.SetDefault(log)

	cfg, err := config.Load(os.Getenv)
	if err != nil {
		log.Error("invalid configuration", slog.Any("err", err))
		return 2
	}
	log.Info("starting ciabot", slog.String("version", version), slog.String("disgo", disgo.Version), slog.Any("config", cfg))
	if cfg.DossierGuildsIgnored {
		log.Warn(config.EnvDossierGuilds+" does nothing any more: "+config.EnvDossiers+" turns dossiers on or off", slog.String("dossiers", cmp.Or(cfg.Dossiers, config.DossiersOff)))
	}

	st, err := store.Open(context.Background(), cfg.DBPath)
	if err != nil {
		log.Error("cannot open the database", slog.String("db", cfg.DBPath), slog.Any("err", err))
		return 1
	}
	defer func() {
		if err := st.Close(); err != nil {
			log.Error("close database", slog.Any("err", err))
		}
	}()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// After the first signal, stop catching them: a second Ctrl+C kills the process
	// if a clean shutdown hangs.
	go func() {
		<-ctx.Done()
		stop()
	}()

	if err := bot.Run(ctx, cfg, st, log, checkBuild(started, log)); err != nil {
		log.Error("bot stopped with an error", slog.Any("err", err))
		return 1
	}
	log.Info("bye")
	return 0
}

// checkBuild describes the running binary for the new-build announcement, checking whether it is
// a signed release against the key built in from deploy/minisign.pub.
func checkBuild(started time.Time, log *slog.Logger) bot.Build {
	history, _ := buildInfo.ReadFile("buildinfo/commits.tsv")
	b := bot.Build{Version: version, Started: started, History: string(history)}
	signed, err := checkSigned()
	if err != nil {
		log.Info("unsigned build", slog.String("version", version), slog.String("reason", err.Error()))
		return b
	}
	b.Signed, b.KeyID = true, signed.KeyID
	log.Info("signed release", slog.String("tag", signed.Tag), slog.String("key_id", signed.KeyID))
	return b
}

func checkSigned() (updater.SignedBuild, error) {
	pk, err := updater.ParsePublicKey(deploy.PublicKey)
	if err != nil {
		return updater.SignedBuild{}, err
	}
	exe, err := os.Executable()
	if err != nil {
		return updater.SignedBuild{}, err
	}
	return updater.CheckSelf(exe, pk, version)
}
