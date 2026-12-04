package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/izziec/suwayomi-musubi/internal/api"
	"github.com/izziec/suwayomi-musubi/internal/auth"
	"github.com/izziec/suwayomi-musubi/internal/config"
	"github.com/izziec/suwayomi-musubi/internal/downloads"
	"github.com/izziec/suwayomi-musubi/internal/server"
	"github.com/izziec/suwayomi-musubi/internal/store"
	"github.com/izziec/suwayomi-musubi/internal/suwayomi"
)

// version is set at build time by scripts/package.sh (-ldflags -X main.version=...).
var version = "dev"

const usage = `Usage:
  suwayomi-musubi serve [-config config.yaml]        run the server (the default command)
  suwayomi-musubi init-config [-config config.yaml]  create a config file interactively
  suwayomi-musubi version                            print the version
`

func main() {
	var err error
	args := os.Args[1:]
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		switch args[0] {
		case "serve":
			err = runServe(args[1:])
		case "init-config":
			err = runInitConfig(args[1:])
		case "version":
			fmt.Println(version)
			return
		default:
			fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s", args[0], usage)
			os.Exit(2)
		}
	} else {
		err = runServe(args)
	}
	if err != nil {
		slog.Error("Command failed", "error", err, "version", version)
		os.Exit(1)
	}
}

func runServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	configPath := fs.String("config", "config.yaml", "Path to the configuration file")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		return err
	}
	slog.Info("suwayomi-musubi", "version", version, "auth_mode", cfg.Auth.Mode)

	// The SQLite file and the downloads cache beside it both live under this
	// directory, which a fresh deployment starts out without.
	if dir := filepath.Dir(cfg.Database.Path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create database directory: %w", err)
		}
	}

	st, err := store.Open(cfg.Database.Path)
	if err != nil {
		return fmt.Errorf("failed to open database: %w", err)
	}
	defer st.Close()

	startupCtx, cancelStartup := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelStartup()

	authenticator, err := auth.New(startupCtx, cfg, st)
	if err != nil {
		return err
	}

	upstream, err := suwayomi.New(cfg.Suwayomi)
	if err != nil {
		return err
	}

	dl, err := downloads.NewManager(
		filepath.Join(filepath.Dir(cfg.Database.Path), "downloads"),
		st,
		downloads.NewSuwayomiUpstream(upstream),
	)
	if err != nil {
		return err
	}
	defer dl.Close()

	var ui http.Handler
	if cfg.Suwayomi.ProxyUI {
		ui = upstream.UIHandler()
	}

	srv := server.New(
		cfg,
		authenticator,
		api.New(upstream.GraphQL(), cfg.Suwayomi.Languages, api.WithDownloader(dl)).Routes(),
		upstream.ImageHandler(),
		dl,
		ui,
	)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := srv.Run(ctx); err != nil {
		return err
	}

	slog.Info("Server stopped gracefully")
	return nil
}
