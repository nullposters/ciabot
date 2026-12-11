// Command ciabot runs the CIABot Discord bot.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/disgoorg/disgo"

	"github.com/nullposters/ciabot/impl/go/internal/bot"
	"github.com/nullposters/ciabot/impl/go/internal/config"
	"github.com/nullposters/ciabot/impl/go/internal/media"
	"github.com/nullposters/ciabot/impl/go/internal/store"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	if len(os.Args) > 1 && os.Args[1] == "video" {
		os.Exit(videoCmd(os.Args[2:]))
	}
	os.Exit(run())
}

// videoCmd fetches one post's video the way an upload would, without Discord, and reports what it
// got; nothing is written. For checking a host: ciabot video https://www.instagram.com/reel/<id>/
// -limit (MiB) tries a smaller upload limit, to see the ffmpeg path work.
func videoCmd(args []string) int {
	fs := flag.NewFlagSet("video", flag.ContinueOnError)
	limit := fs.Int64("limit", 20, "upload limit in MiB")
	if err := fs.Parse(args); err != nil || fs.NArg() != 1 || *limit <= 0 {
		fmt.Fprintln(os.Stderr, "usage: ciabot video [-limit MiB] <link>")
		return 2
	}
	args = fs.Args()
	tools, err := media.FindTools(strings.TrimSpace(os.Getenv(config.EnvYtDlp)))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Printf("yt-dlp %s, ffmpeg %q, ffprobe %q\n", tools.YtDlp, tools.FFmpeg, tools.FFprobe)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	start := time.Now()
	v, err := media.New(tools).Fetch(ctx, args[0], *limit<<20)
	if err != nil {
		fmt.Printf("no video after %v: %v\n", time.Since(start).Round(time.Millisecond), err)
		return 1
	}
	fmt.Printf("ok: %s, %.2f MiB, %s, %v\n", v.Name, float64(len(v.Data))/(1<<20), v.How, time.Since(start).Round(time.Millisecond))
	return 0
}

func run() int {
	log := slog.New(slog.NewTextHandler(os.Stdout, nil))
	slog.SetDefault(log)

	cfg, err := config.Load(os.Getenv)
	if err != nil {
		log.Error("invalid configuration", slog.Any("err", err))
		return 2
	}
	log.Info("starting ciabot", slog.String("version", version), slog.String("disgo", disgo.Version), slog.Any("config", cfg))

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

	if err := bot.Run(ctx, cfg, st, log); err != nil {
		log.Error("bot stopped with an error", slog.Any("err", err))
		return 1
	}
	log.Info("bye")
	return 0
}
