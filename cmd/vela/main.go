package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/hx652/vela/internal/httpapi"
	"github.com/hx652/vela/internal/markdown"
	"github.com/hx652/vela/internal/service"
	"github.com/hx652/vela/internal/store"
)

const (
	version           = "0.0.1-dev"
	defaultListenAddr = "127.0.0.1:8182"
)

func run(args []string, stdout io.Writer) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	return runWithContext(ctx, args, stdout)
}

func runWithContext(ctx context.Context, args []string, stdout io.Writer) error {
	if len(args) == 0 {
		printUsage(stdout)
		return errors.New("missing subcommand")
	}

	cmd := args[0]
	switch cmd {
	case "help", "-h", "--help":
		printUsage(stdout)
		return nil
	case "version":
		if len(args) > 1 {
			return errors.New("version takes no arguments")
		}
		_, err := fmt.Fprintf(stdout, "vela %s\n", version)
		return err
	case "serve":
		return runServe(ctx, args[1:], stdout)
	case "status", "sync", "list", "search", "get":
		defaultAddr := envOrDefault("VELA_ADDR", DefaultServerAddr)
		return runClientCommand(ctx, cmd, args[1:], defaultAddr, stdout)
	default:
		printUsage(stdout)
		return fmt.Errorf("unknown subcommand %q", cmd)
	}
}

func runServe(ctx context.Context, args []string, stdout io.Writer) error {
	fs := newFlagSet("serve")
	root := fs.String("root", os.Getenv("VELA_ROOT"), "knowledge base root directory")
	dbPath := fs.String("db", os.Getenv("VELA_DB"), "SQLite index database file path")
	listen := fs.String("listen", envOrDefault("VELA_LISTEN", defaultListenAddr), "HTTP listen address")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return errors.New("serve takes no positional arguments")
	}

	// Input validation
	rootVal := strings.TrimSpace(*root)
	if rootVal == "" {
		return errors.New("serve requires --root (or VELA_ROOT)")
	}
	dbVal := strings.TrimSpace(*dbPath)
	if dbVal == "" {
		return errors.New("serve requires --db (or VELA_DB)")
	}
	listenVal := strings.TrimSpace(*listen)
	if listenVal == "" {
		listenVal = defaultListenAddr
	}

	st, err := store.Open(dbVal)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer st.Close()

	svc, err := service.New(rootVal, st, markdown.DefaultOptions())
	if err != nil {
		return fmt.Errorf("init service: %w", err)
	}

	ln, err := net.Listen("tcp", listenVal)
	if err != nil {
		return fmt.Errorf("listen %q: %w", listenVal, err)
	}

	srv := &http.Server{
		Addr:              ln.Addr().String(),
		Handler:           httpapi.NewHandler(svc),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	_, _ = fmt.Fprintf(stdout, "vela serving %s on http://%s\n", rootVal, ln.Addr().String())

	serveErrCh := make(chan error, 1)
	go func() {
		err := srv.Serve(ln)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		serveErrCh <- err
	}()

	select {
	case err := <-serveErrCh:
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		shutdownErr := srv.Shutdown(shutdownCtx)
		serveErr := <-serveErrCh
		if shutdownErr != nil {
			return shutdownErr
		}
		return serveErr
	}
}

func envOrDefault(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func printUsage(w io.Writer) {
	_, _ = fmt.Fprintln(w, `Usage: vela <command> [flags] [args]

Commands:
  serve    Start the Vela HTTP server (--root, --db, --listen)
  status   Show index status and pending changes
  sync     Synchronize Markdown files into the index
  list     List indexed documents (--path)
  search   Search the knowledge base (--limit, --keyword) <question>
  get      Read raw document lines (--start, --end) <path>
  version  Print Vela version`)
}

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		fmt.Fprintf(os.Stderr, "vela: %v\n", err)
		os.Exit(1)
	}
}
