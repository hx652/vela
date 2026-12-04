// Command watcher runs the standalone multi-directory file watcher companion
// configured by watcher.yaml.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/hx652/vela/internal/watcher"
)

const defaultConfigPath = "/config/watcher.yaml"

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	return runWithContext(ctx, args, os.Stderr, logger, nil)
}

func runWithContext(ctx context.Context, args []string, stderr io.Writer, logger *slog.Logger, onReady func()) int {
	fs := flag.NewFlagSet("watcher", flag.ContinueOnError)
	fs.SetOutput(stderr)
	configPath := fs.String("config", defaultConfigPath, "path to watcher.yaml configuration file")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "watcher: unexpected positional arguments: %s\n", strings.Join(fs.Args(), " "))
		fs.Usage()
		return 2
	}

	if logger == nil {
		logger = slog.New(slog.NewTextHandler(stderr, nil))
	}

	cfg, err := watcher.LoadConfig(*configPath)
	if err != nil {
		logger.Error("failed to load config", "path", *configPath, "err", err)
		return 1
	}

	runner, err := watcher.NewRunner(cfg, watcher.RunnerOptions{
		Logger:  logger,
		OnReady: onReady,
	})
	if err != nil {
		logger.Error("failed to initialize watcher", "err", err)
		return 1
	}

	logger.Info("watcher starting", "config", *configPath, "targets", len(cfg.Targets))
	if err := runner.Run(ctx); err != nil {
		logger.Error("watcher exited with error", "err", err)
		return 1
	}

	logger.Info("watcher stopped")
	return 0
}
