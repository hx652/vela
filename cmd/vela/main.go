// Command vela is the CLI and server entrypoint for the vela knowledge base
// retrieval service.
//
// Subcommands:
//   - serve  : runs the HTTP + Streamable HTTP /mcp server.
//   - reload : reloads kbs.yaml on a running server (supports --sync to sync
//              newly added and content-scope-changed KBs).
//   - sync   : triggers synchronization for a knowledge base.
//   - status : inspects indexing status, pending changes, and inference health.
//   - list   : lists synced content documents in a knowledge base.
//   - search : runs hybrid search against a knowledge base.
//   - get    : reads a content document (or line range) from a knowledge base.
//   - meta   : reads declared metadata/convention files for a knowledge base.
package main

import (
	"context"
	"fmt"
	"os"

	"github.com/hx652/vela/internal/config"
	"github.com/hx652/vela/internal/harbor"
	"github.com/hx652/vela/internal/infer"
	"github.com/hx652/vela/internal/kb"
	"github.com/hx652/vela/internal/retrieval"
	"github.com/hx652/vela/internal/transport"
)

func main() {
	if err := run(context.Background(), os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "vela: %v\n", err)
		os.Exit(1)
	}
}

// run dispatches CLI subcommands (serve, reload, sync, status, list, search,
// get, meta).
func run(ctx context.Context, args []string) error {
	if len(args) == 0 {
		panic("not implemented: cmd/vela usage")
	}
	switch args[0] {
	case "serve":
		return runServe(ctx, args[1:])
	case "reload":
		return runReload(ctx, args[1:])
	case "sync":
		return runSync(ctx, args[1:])
	case "status":
		return runStatus(ctx, args[1:])
	case "list":
		return runList(ctx, args[1:])
	case "search":
		return runSearch(ctx, args[1:])
	case "get":
		return runGet(ctx, args[1:])
	case "meta":
		return runMeta(ctx, args[1:])
	default:
		return fmt.Errorf("unknown subcommand %q", args[0])
	}
}

func runServe(ctx context.Context, args []string) error {
	// Reference wired packages so M0 compile check verifies all cross-package
	// signatures end-to-end.
	var (
		_ config.ServerConfig
		_ infer.Embedder
		_ infer.Reranker
		_ *harbor.Harbor
		_ transport.ServerOptions
	)
	panic("not implemented: runServe")
}

func runReload(ctx context.Context, args []string) error {
	var _ *transport.Client
	panic("not implemented: runReload")
}

func runSync(ctx context.Context, args []string) error {
	var _ kb.SyncOptions
	panic("not implemented: runSync")
}

func runStatus(ctx context.Context, args []string) error {
	panic("not implemented: runStatus")
}

func runList(ctx context.Context, args []string) error {
	var _ kb.ListRequest
	panic("not implemented: runList")
}

func runSearch(ctx context.Context, args []string) error {
	var _ retrieval.SearchRequest
	panic("not implemented: runSearch")
}

func runGet(ctx context.Context, args []string) error {
	var _ kb.GetRequest
	panic("not implemented: runGet")
}

func runMeta(ctx context.Context, args []string) error {
	panic("not implemented: runMeta")
}
