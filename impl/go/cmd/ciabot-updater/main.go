// Command ciabot-updater installs the newest CIABot release that the maintainer has signed.
//
// It runs once and exits (a systemd timer runs it periodically): it lists the GitHub
// releases, takes the newest r<N> newer than the current one that has a minisign
// signature, verifies the signature against the pinned public key and the checksum,
// writes the binary to <state dir>/releases/<tag>/ciabot and atomically switches the
// <state dir>/current link. The previous release is kept for -rollback.
// Setup: impl/go/deploy/PULL-DEPLOY.md.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/nullposters/ciabot/impl/go/internal/updater"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	log := slog.New(slog.NewTextHandler(os.Stdout, nil))

	fs := flag.NewFlagSet("ciabot-updater", flag.ContinueOnError)
	repo := fs.String("repo", "nullposters/ciabot", "GitHub repository to pull releases from")
	pubkey := fs.String("pubkey", "/etc/ciabot-updater/minisign.pub", "pinned minisign public key file")
	stateDir := fs.String("state-dir", os.Getenv("STATE_DIRECTORY"), "where releases and the current link live (default $STATE_DIRECTORY)")
	rollback := fs.Bool("rollback", false, "point current back at the previous release and exit")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *stateDir == "" {
		log.Error("no state directory: pass -state-dir or run under systemd with StateDirectory=")
		return 2
	}

	u := &updater.Updater{
		Repo:     *repo,
		APIBase:  "https://api.github.com",
		StateDir: *stateDir,
		Asset:    updater.DefaultAsset,
		Client:   updater.HTTPSOnly(&http.Client{Timeout: 5 * time.Minute}),
		Log:      log,
	}

	if *rollback {
		res, err := u.Rollback()
		if err != nil {
			log.Error("rollback failed", slog.Any("err", err))
			return 1
		}
		log.Info("rolled back", slog.String("current", res.Tag), slog.String("previous", res.Previous))
		return 0
	}

	keyText, err := os.ReadFile(*pubkey)
	if err != nil {
		log.Error("cannot read the pinned public key", slog.String("path", *pubkey), slog.Any("err", err))
		return 2
	}
	u.PublicKey, err = updater.ParsePublicKey(string(keyText))
	if err != nil {
		if errors.Is(err, updater.ErrPlaceholderKey) {
			log.Error("refusing to run", slog.String("path", *pubkey), slog.Any("err", err))
		} else {
			log.Error("invalid public key", slog.String("path", *pubkey), slog.Any("err", err))
		}
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	log.Info("checking for a signed release", slog.String("version", version), slog.String("repo", *repo),
		slog.String("key_id", fmt.Sprintf("%X", u.PublicKey.KeyID)))
	if _, err := u.Update(ctx); err != nil {
		log.Error("update failed", slog.Any("err", err))
		return 1
	}
	return 0
}
