// Command ciabot runs the CIABot Discord bot.
package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/disgoorg/disgo"

	"github.com/nullposters/ciabot/impl/go/internal/bot"
	"github.com/nullposters/ciabot/impl/go/internal/config"
	"github.com/nullposters/ciabot/impl/go/internal/store"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	os.Exit(run())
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
