// Command vela is the CLI and server entrypoint for the vela knowledge base
// retrieval service.
//
// Subcommands:
//   - serve  : runs the HTTP + Streamable HTTP /mcp server.
//   - health : checks server liveness.
//   - kbs    : lists active knowledge bases.
//   - reload : reloads kbs.yaml on a running server (supports --sync to sync
//              newly added and content-scope-changed KBs).
//   - sync   : triggers synchronization for a knowledge base.
//   - status : inspects indexing status, pending changes, and inference health.
//   - meta   : reads declared metadata/convention files for a knowledge base.
//   - list   : lists synced content documents in a knowledge base.
//   - search : runs hybrid search against a knowledge base.
//   - get    : reads a content document (or line range) from a knowledge base.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintf(os.Stderr, "vela: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		printUsage(stderr)
		return fmt.Errorf("missing subcommand")
	}

	switch args[0] {
	case "serve":
		return runServe(ctx, args[1:], stderr)
	case "health":
		return runHealth(ctx, args[1:], stdout, stderr)
	case "kbs":
		return runKBs(ctx, args[1:], stdout, stderr)
	case "reload":
		return runReload(ctx, args[1:], stdout, stderr)
	case "sync":
		return runSync(ctx, args[1:], stdout, stderr)
	case "status":
		return runStatus(ctx, args[1:], stdout, stderr)
	case "meta":
		return runMeta(ctx, args[1:], stdout, stderr)
	case "list":
		return runList(ctx, args[1:], stdout, stderr)
	case "search":
		return runSearch(ctx, args[1:], stdout, stderr)
	case "get":
		return runGet(ctx, args[1:], stdout, stderr)
	case "help", "-h", "--help":
		printUsage(stdout)
		return nil
	default:
		printUsage(stderr)
		return fmt.Errorf("unknown subcommand %q", args[0])
	}
}

func printUsage(w io.Writer) {
	fmt.Fprint(w, `Usage: vela <command> [flags] [args]

Commands:
  serve   --server-config <path> --kbs-config <path>
  health  [--url <url>]
  kbs     [--url <url>]
  reload  [--url <url>] [--sync]
  sync    <kb> [--full] [--url <url>]
  status  <kb> [--url <url>]
  meta    <kb> [--url <url>]
  list    <kb> [--path <prefix>] [--sort path|updated|created] [--limit <n>] [--url <url>]
  search  <kb> <question> [--keywords <k1,k2>] [--limit <n>] [--url <url>]
  get     <kb> <path> [--start <n>] [--end <n>] [--url <url>]

Environment:
  VELA_URL  Default server URL for CLI commands (default: http://127.0.0.1:8180)
`)
}
