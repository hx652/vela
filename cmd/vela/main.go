// Command vela provides the single-port multi-KB server ("vela serve") and the
// thin HTTP CLI client ("vela health", "vela kbs", "vela reload", "vela sync",
// "vela status", "vela meta", "vela list", "vela search", "vela get").
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/hx652/vela/internal/config"
	"github.com/hx652/vela/internal/harbor"
	"github.com/hx652/vela/internal/infer"
	"github.com/hx652/vela/internal/transport"
)

const (
	defaultServerAddr   = "http://127.0.0.1:8180"
	defaultServerConfig = "/config/server.yaml"
	shutdownTimeout     = 10 * time.Second

	exitOK    = 0
	exitError = 1
	exitUsage = 2
)

// usageError marks invalid CLI arguments or flags so run maps them to exitUsage.
type usageError struct {
	err   error
	usage string
}

func (e *usageError) Error() string {
	return e.err.Error()
}

func (e *usageError) Unwrap() error {
	return e.err
}

type globalOptions struct {
	addr     string
	addrSet  bool
	jsonOut  bool
	jsonSet  bool
}

type cliEnv struct {
	stdout io.Writer
	stderr io.Writer
	getenv func(string) string
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	os.Exit(runWithEnv(ctx, os.Args[1:], cliEnv{
		stdout: os.Stdout,
		stderr: os.Stderr,
		getenv: os.Getenv,
	}))
}

func run(args []string) int {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	return runWithEnv(ctx, args, cliEnv{
		stdout: os.Stdout,
		stderr: os.Stderr,
		getenv: os.Getenv,
	})
}

func runWithEnv(ctx context.Context, args []string, env cliEnv) int {
	if env.stdout == nil {
		env.stdout = io.Discard
	}
	if env.stderr == nil {
		env.stderr = io.Discard
	}
	if env.getenv == nil {
		env.getenv = func(string) string { return "" }
	}

	// Parse optional global flags appearing before the subcommand name.
	var globals globalOptions
	fs := flag.NewFlagSet("vela", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&globals.addr, "addr", "", "vela server base URL")
	fs.BoolVar(&globals.jsonOut, "json", false, "output raw JSON")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printRootUsage(env.stdout)
			return exitOK
		}
		fmt.Fprintf(env.stderr, "error: %v\n\n", err)
		printRootUsage(env.stderr)
		return exitUsage
	}
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "addr":
			globals.addrSet = true
		case "json":
			globals.jsonSet = true
		}
	})

	rest := fs.Args()
	if len(rest) == 0 {
		printRootUsage(env.stderr)
		return exitUsage
	}

	subcmd := rest[0]
	subargs := rest[1:]

	if subcmd == "help" || subcmd == "-h" || subcmd == "--help" {
		printRootUsage(env.stdout)
		return exitOK
	}

	// Resolve default address: --addr > VELA_ADDR > defaultServerAddr.
	if !globals.addrSet {
		if envAddr := strings.TrimSpace(env.getenv("VELA_ADDR")); envAddr != "" {
			globals.addr = envAddr
		} else {
			globals.addr = defaultServerAddr
		}
	}

	var err error
	switch subcmd {
	case "serve":
		err = cmdServe(ctx, subargs, env)
	case "health":
		err = cmdHealth(ctx, subargs, globals, env)
	case "kbs":
		err = cmdKBs(ctx, subargs, globals, env)
	case "reload":
		err = cmdReload(ctx, subargs, globals, env)
	case "sync":
		err = cmdSync(ctx, subargs, globals, env)
	case "status":
		err = cmdStatus(ctx, subargs, globals, env)
	case "meta":
		err = cmdMeta(ctx, subargs, globals, env)
	case "list":
		err = cmdList(ctx, subargs, globals, env)
	case "search":
		err = cmdSearch(ctx, subargs, globals, env)
	case "get":
		err = cmdGet(ctx, subargs, globals, env)
	default:
		fmt.Fprintf(env.stderr, "error: unknown command %q\n\n", subcmd)
		printRootUsage(env.stderr)
		return exitUsage
	}

	if err == nil {
		return exitOK
	}
	if errors.Is(err, flag.ErrHelp) {
		return exitOK
	}
	var ue *usageError
	if errors.As(err, &ue) {
		fmt.Fprintf(env.stderr, "error: %v\n", ue.err)
		if ue.usage != "" {
			fmt.Fprintf(env.stderr, "\n%s", ue.usage)
		}
		return exitUsage
	}
	fmt.Fprintf(env.stderr, "error: %v\n", err)
	return exitError
}

func printRootUsage(w io.Writer) {
	fmt.Fprint(w, `Usage:
  vela [global flags] <command> [command flags] [args]

Commands:
  serve   Start the vela HTTP + MCP server
  health  Check server liveness and loaded KB count
  kbs     List configured knowledge bases
  reload  Hot-reload kbs.yaml on the running server
  sync    Synchronize a knowledge base index
  status  Show index and inference status for a knowledge base
  meta    Read metadata/convention files for a knowledge base
  list    List indexed documents in a knowledge base
  search  Search a knowledge base
  get     Retrieve a document from a knowledge base

Global flags (also accepted on client subcommands):
  --addr string   Server base URL (default: $VELA_ADDR or http://127.0.0.1:8180)
  --json          Output raw JSON
`)
}

func cmdServe(ctx context.Context, args []string, env cliEnv) error {
	const usage = "Usage: vela serve [--config /config/server.yaml]\n"
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	configPath := fs.String("config", defaultServerConfig, "path to server.yaml")

	pos, err := parseFlagsInterleaved(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(env.stdout, usage)
			return flag.ErrHelp
		}
		return &usageError{err: err, usage: usage}
	}
	if len(pos) > 0 {
		return &usageError{err: fmt.Errorf("unexpected arguments: %s", strings.Join(pos, " ")), usage: usage}
	}

	cfg, err := config.LoadServer(*configPath)
	if err != nil {
		return fmt.Errorf("load server config: %w", err)
	}

	inferClient, err := infer.NewHTTPClient(infer.Options{
		EmbedEnabled:           cfg.Embedding.Enabled,
		EmbedBaseURL:           cfg.Embedding.BaseURL,
		EmbedModel:             cfg.Embedding.Model,
		EmbedAPIKey:            cfg.Embedding.APIKey,
		EmbedQueryPrefix:       cfg.Embedding.QueryPrefix,
		EmbedDocumentPrefix:    cfg.Embedding.DocumentPrefix,
		EmbedBatchSize:         cfg.Embedding.BatchSize,
		EmbedTimeout:           cfg.Embedding.Timeout,
		RerankEnabled:          cfg.Rerank.Enabled,
		RerankBaseURL:          cfg.Rerank.BaseURL,
		RerankModel:            cfg.Rerank.Model,
		RerankAPIKey:           cfg.Rerank.APIKey,
		RerankScoreMode:        cfg.Rerank.ScoreMode,
		LowConfidenceThreshold: cfg.Rerank.LowConfidenceThreshold,
		RerankTimeout:          cfg.Rerank.Timeout,
	})
	if err != nil {
		return fmt.Errorf("init inference client: %w", err)
	}

	h, err := harbor.New(cfg, inferClient)
	if err != nil {
		return fmt.Errorf("init harbor: %w", err)
	}

	srv := transport.NewServer(h, transport.ServerOptions{
		ListenAddr: cfg.Listen,
	})

	fmt.Fprintf(env.stderr, "vela serving on %s (kbs=%d)\n", cfg.Listen, len(h.ListKBs()))

	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.ListenAndServe()
	}()

	select {
	case serveErr := <-errCh:
		closeCtx, closeCancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer closeCancel()
		closeErr := h.Close(closeCtx)
		if serveErr != nil {
			return fmt.Errorf("server error: %w", serveErr)
		}
		if closeErr != nil {
			return fmt.Errorf("close harbor: %w", closeErr)
		}
		return nil

	case <-ctx.Done():
		fmt.Fprintln(env.stderr, "shutting down vela server...")
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer shutdownCancel()

		shutdownErr := srv.Shutdown(shutdownCtx)
		serveErr := <-errCh

		closeCtx, closeCancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer closeCancel()
		closeErr := h.Close(closeCtx)

		return errors.Join(shutdownErr, serveErr, closeErr)
	}
}
