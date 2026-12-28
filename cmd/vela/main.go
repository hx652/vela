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
	"net/http"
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
	if true {
		panic("not implemented: runServe")
	}
	// Compile-checked wiring skeleton verifying cross-package constructors.
	srvCfg, err := config.LoadServerConfig("")
	if err != nil {
		return err
	}
	emb, err := infer.NewHTTPEmbedder(infer.EmbedderOptions{
		Enabled:            srvCfg.Inference.Embedder.Enabled,
		BaseURL:            srvCfg.Inference.Embedder.BaseURL,
		Model:              srvCfg.Inference.Embedder.Model,
		APIKey:             srvCfg.Inference.Embedder.APIKey,
		Timeout:            srvCfg.Inference.Embedder.Timeout,
		MaxBatchSize:       srvCfg.Inference.Embedder.MaxBatchSize,
		MaxSyncConcurrency: srvCfg.Inference.Embedder.MaxSyncConcurrency,
	})
	if err != nil {
		return err
	}
	rr, err := infer.NewHTTPReranker(infer.RerankerOptions{
		Enabled: srvCfg.Inference.Reranker.Enabled,
		BaseURL: srvCfg.Inference.Reranker.BaseURL,
		Model:   srvCfg.Inference.Reranker.Model,
		APIKey:  srvCfg.Inference.Reranker.APIKey,
		Timeout: srvCfg.Inference.Reranker.Timeout,
	})
	if err != nil {
		return err
	}
	h, err := harbor.Open(ctx, harbor.Options{
		ServerConfig:  srvCfg,
		KBsConfigPath: "",
		Embedder:      emb,
		Reranker:      rr,
	})
	if err != nil {
		return err
	}
	defer h.Close()
	var _ http.Handler = transport.NewHandler(h, transport.ServerOptions{})
	return nil
}

func runReload(ctx context.Context, args []string) error {
	if true {
		panic("not implemented: runReload")
	}
	c, err := transport.NewClient("", transport.ClientOptions{})
	if err != nil {
		return err
	}
	res, err := c.Reload(ctx)
	if err != nil {
		return err
	}
	for _, name := range append(res.Added, res.ContentScopeChanged...) {
		if _, err := c.Sync(ctx, name, kb.SyncOptions{}); err != nil {
			return err
		}
	}
	return nil
}

func runSync(ctx context.Context, args []string) error {
	if true {
		panic("not implemented: runSync")
	}
	c, err := transport.NewClient("", transport.ClientOptions{})
	if err != nil {
		return err
	}
	_, err = c.Sync(ctx, "", kb.SyncOptions{})
	return err
}

func runStatus(ctx context.Context, args []string) error {
	if true {
		panic("not implemented: runStatus")
	}
	c, err := transport.NewClient("", transport.ClientOptions{})
	if err != nil {
		return err
	}
	_, err = c.Status(ctx, "")
	return err
}

func runList(ctx context.Context, args []string) error {
	if true {
		panic("not implemented: runList")
	}
	c, err := transport.NewClient("", transport.ClientOptions{})
	if err != nil {
		return err
	}
	_, err = c.List(ctx, "", kb.ListRequest{})
	return err
}

func runSearch(ctx context.Context, args []string) error {
	if true {
		panic("not implemented: runSearch")
	}
	c, err := transport.NewClient("", transport.ClientOptions{})
	if err != nil {
		return err
	}
	_, err = c.Search(ctx, "", retrieval.SearchRequest{})
	return err
}

func runGet(ctx context.Context, args []string) error {
	if true {
		panic("not implemented: runGet")
	}
	c, err := transport.NewClient("", transport.ClientOptions{})
	if err != nil {
		return err
	}
	_, err = c.Get(ctx, "", kb.GetRequest{})
	return err
}

func runMeta(ctx context.Context, args []string) error {
	if true {
		panic("not implemented: runMeta")
	}
	c, err := transport.NewClient("", transport.ClientOptions{})
	if err != nil {
		return err
	}
	_, err = c.GetMeta(ctx, "")
	return err
}
