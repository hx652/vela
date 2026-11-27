package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/hx652/vela/internal/engine"
	"github.com/hx652/vela/internal/inference"
	"github.com/hx652/vela/internal/model"
	"github.com/hx652/vela/internal/server"
	"github.com/hx652/vela/internal/store"
)

const (
	defaultListenAddr       = "127.0.0.1:8182"
	defaultEmbedBatchSize   = 32
	defaultRerankScoreMode  = inference.ScoreModeSigmoid
	gracefulShutdownTimeout = 10 * time.Second
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		printRootUsage(stderr)
		return errors.New("missing subcommand")
	}

	switch args[0] {
	case "-h", "--help", "help":
		printRootUsage(stdout)
		return nil
	case "serve":
		return runServe(ctx, args[1:], stdout, stderr)
	case "sync":
		return runSync(ctx, args[1:], stdout, stderr)
	case "status":
		return runStatus(ctx, args[1:], stdout, stderr)
	case "list":
		return runList(ctx, args[1:], stdout, stderr)
	case "search":
		return runSearch(ctx, args[1:], stdout, stderr)
	case "get":
		return runGet(ctx, args[1:], stdout, stderr)
	default:
		printRootUsage(stderr)
		return fmt.Errorf("unknown subcommand %q", args[0])
	}
}

func printRootUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage: vela <command> [flags]")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "Commands:")
	fmt.Fprintln(w, "  serve   Start the vela HTTP and Streamable HTTP MCP server")
	fmt.Fprintln(w, "  sync    Trigger an incremental index sync on a running server")
	fmt.Fprintln(w, "  status  Inspect index status, pending changes, and service health")
	fmt.Fprintln(w, "  list    List indexed Markdown documents")
	fmt.Fprintln(w, "  search  Search the knowledge base")
	fmt.Fprintln(w, "  get     Read a Markdown document (or line range) with links")
}

type serveConfig struct {
	Root                   string
	DB                     string
	Listen                 string
	NoStartupSync          bool
	LowConfidenceThreshold float64
	IgnorePatterns         []string

	EmbedEnabled bool
	Embed        inference.EmbedConfig

	RerankEnabled bool
	Rerank        inference.RerankConfig
}

func parseServeFlags(args []string, stderr io.Writer) (serveConfig, error) {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var cfg serveConfig
	var ignoreFlags stringSliceFlag
	fs.StringVar(&cfg.Root, "root", "", "Knowledge base root directory (required)")
	fs.StringVar(&cfg.DB, "db", "", "SQLite cache database path (required)")
	fs.StringVar(&cfg.Listen, "listen", defaultListenAddr, "HTTP listen address")
	fs.BoolVar(&cfg.NoStartupSync, "no-startup-sync", false, "Disable asynchronous startup sync")
	fs.Float64Var(&cfg.LowConfidenceThreshold, "low-confidence-threshold", 0.25, "Calibrated reranker score threshold below which search flags low_confidence (0, 1]")
	fs.Var(&ignoreFlags, "ignore", "Path, directory (trailing /), or glob pattern to exclude (repeatable; merged with .velaignore)")

	fs.StringVar(&cfg.Embed.BaseURL, "embed-url", "", "External /v1/embeddings base URL")
	fs.StringVar(&cfg.Embed.Model, "embed-model", "", "External embedding model name")
	fs.StringVar(&cfg.Embed.APIKey, "embed-api-key", "", "Optional API key for embedding service")
	fs.StringVar(&cfg.Embed.QueryPrefix, "embed-query-prefix", "", "Optional prefix prepended to query text")
	fs.StringVar(&cfg.Embed.DocPrefix, "embed-doc-prefix", "", "Optional prefix prepended to document text")
	fs.IntVar(&cfg.Embed.BatchSize, "embed-batch-size", defaultEmbedBatchSize, "Batch size for embedding requests")
	fs.StringVar(&cfg.Embed.Fingerprint, "embed-fingerprint", "", "Optional explicit embedding cache fingerprint")

	fs.StringVar(&cfg.Rerank.BaseURL, "rerank-url", "", "External /v1/rerank base URL")
	fs.StringVar(&cfg.Rerank.Model, "rerank-model", "", "External reranker model name")
	fs.StringVar(&cfg.Rerank.APIKey, "rerank-api-key", "", "Optional API key for reranker service")
	fs.StringVar(&cfg.Rerank.ScoreMode, "rerank-score-mode", defaultRerankScoreMode, "Reranker score mode (sigmoid or raw)")

	if err := fs.Parse(args); err != nil {
		return serveConfig{}, err
	}

	// Input validation.
	if fs.NArg() > 0 {
		return serveConfig{}, fmt.Errorf("serve: unexpected arguments: %s", strings.Join(fs.Args(), " "))
	}
	cfg.Root = strings.TrimSpace(cfg.Root)
	if cfg.Root == "" {
		return serveConfig{}, errors.New("serve: --root is required")
	}
	cfg.DB = strings.TrimSpace(cfg.DB)
	if cfg.DB == "" {
		return serveConfig{}, errors.New("serve: --db is required")
	}
	cfg.Listen = strings.TrimSpace(cfg.Listen)
	if cfg.Listen == "" {
		return serveConfig{}, errors.New("serve: --listen must not be empty")
	}

	fs.Visit(func(f *flag.Flag) {
		if strings.HasPrefix(f.Name, "embed-") {
			cfg.EmbedEnabled = true
		}
		if strings.HasPrefix(f.Name, "rerank-") {
			cfg.RerankEnabled = true
		}
	})

	if cfg.EmbedEnabled {
		if strings.TrimSpace(cfg.Embed.BaseURL) == "" || strings.TrimSpace(cfg.Embed.Model) == "" {
			return serveConfig{}, errors.New("serve: both --embed-url and --embed-model are required when any --embed-* flag is set")
		}
		if cfg.Embed.BatchSize <= 0 {
			return serveConfig{}, fmt.Errorf("serve: --embed-batch-size must be positive (got %d)", cfg.Embed.BatchSize)
		}
	}

	if cfg.RerankEnabled {
		if strings.TrimSpace(cfg.Rerank.BaseURL) == "" || strings.TrimSpace(cfg.Rerank.Model) == "" {
			return serveConfig{}, errors.New("serve: both --rerank-url and --rerank-model are required when any --rerank-* flag is set")
		}
	}

	if math.IsNaN(cfg.LowConfidenceThreshold) || math.IsInf(cfg.LowConfidenceThreshold, 0) || cfg.LowConfidenceThreshold <= 0 || cfg.LowConfidenceThreshold > 1 {
		return serveConfig{}, fmt.Errorf("serve: --low-confidence-threshold must be in (0, 1] (got %v)", cfg.LowConfidenceThreshold)
	}
	cfg.IgnorePatterns = []string(ignoreFlags)

	return cfg, nil
}

func runServe(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	cfg, err := parseServeFlags(args, stderr)
	if err != nil {
		return err
	}

	var embedder engine.Embedder
	if cfg.EmbedEnabled {
		client, err := inference.NewEmbedClient(cfg.Embed)
		if err != nil {
			return fmt.Errorf("serve: %w", err)
		}
		embedder = client
	}

	var reranker engine.Reranker
	if cfg.RerankEnabled {
		client, err := inference.NewRerankClient(cfg.Rerank)
		if err != nil {
			return fmt.Errorf("serve: %w", err)
		}
		reranker = client
	}

	st, err := store.Open(cfg.DB)
	if err != nil {
		return fmt.Errorf("serve: open store: %w", err)
	}

	eng, err := engine.New(ctx, engine.Config{
		RootDir:                cfg.Root,
		Store:                  st,
		Embedder:               embedder,
		Reranker:               reranker,
		StartAutoSync:          !cfg.NoStartupSync,
		LowConfidenceThreshold: cfg.LowConfidenceThreshold,
		IgnorePatterns:         cfg.IgnorePatterns,
	})
	if err != nil {
		_ = st.Close()
		return fmt.Errorf("serve: init engine: %w", err)
	}

	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		_ = eng.Close()
		_ = st.Close()
		return fmt.Errorf("serve: listen %q: %w", cfg.Listen, err)
	}

	httpServer := &http.Server{
		Handler:           server.NewHandler(eng),
		ReadHeaderTimeout: 10 * time.Second,
	}

	fmt.Fprintf(stderr, "vela serving %s on http://%s\n", cfg.Root, ln.Addr().String())

	serveErrCh := make(chan error, 1)
	go func() {
		err := httpServer.Serve(ln)
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveErrCh <- err
			return
		}
		serveErrCh <- nil
	}()

	select {
	case err := <-serveErrCh:
		engErr := eng.Close()
		stErr := st.Close()
		return errors.Join(err, engErr, stErr)
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), gracefulShutdownTimeout)
		defer cancel()

		shutdownErr := httpServer.Shutdown(shutdownCtx)
		serveErr := <-serveErrCh
		engErr := eng.Close()
		stErr := st.Close()
		return errors.Join(shutdownErr, serveErr, engErr, stErr)
	}
}

func runSync(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("sync", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var addr string
	var asJSON bool
	fs.StringVar(&addr, "addr", "", "vela server address (default VELA_ADDR or http://127.0.0.1:8182)")
	fs.BoolVar(&asJSON, "json", false, "Output raw JSON")

	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("sync: unexpected arguments: %s", strings.Join(fs.Args(), " "))
	}

	client, err := newClient(resolveAddr(addr), nil)
	if err != nil {
		return err
	}

	res, raw, err := client.Sync(ctx)
	if err != nil {
		return err
	}
	if asJSON {
		return writeRawJSON(stdout, raw)
	}
	printSyncResult(stdout, res)
	return nil
}

func runStatus(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var addr string
	var asJSON bool
	fs.StringVar(&addr, "addr", "", "vela server address (default VELA_ADDR or http://127.0.0.1:8182)")
	fs.BoolVar(&asJSON, "json", false, "Output raw JSON")

	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("status: unexpected arguments: %s", strings.Join(fs.Args(), " "))
	}

	client, err := newClient(resolveAddr(addr), nil)
	if err != nil {
		return err
	}

	res, raw, err := client.Status(ctx)
	if err != nil {
		return err
	}
	if asJSON {
		return writeRawJSON(stdout, raw)
	}
	printStatusResult(stdout, res)
	return nil
}

func runList(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("list", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var addr string
	var pathFilter string
	var asJSON bool
	fs.StringVar(&addr, "addr", "", "vela server address (default VELA_ADDR or http://127.0.0.1:8182)")
	fs.StringVar(&pathFilter, "path", "", "Optional relative directory prefix or file path")
	fs.BoolVar(&asJSON, "json", false, "Output raw JSON")

	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("list: unexpected arguments: %s", strings.Join(fs.Args(), " "))
	}

	client, err := newClient(resolveAddr(addr), nil)
	if err != nil {
		return err
	}

	res, raw, err := client.List(ctx, model.ListRequest{Path: pathFilter})
	if err != nil {
		return err
	}
	if asJSON {
		return writeRawJSON(stdout, raw)
	}
	printListResult(stdout, res)
	return nil
}

type stringSliceFlag []string

func (s *stringSliceFlag) String() string {
	return strings.Join(*s, ", ")
}

func (s *stringSliceFlag) Set(val string) error {
	*s = append(*s, val)
	return nil
}

func runSearch(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("search", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var addr string
	var limit int
	var keywords stringSliceFlag
	var asJSON bool
	fs.StringVar(&addr, "addr", "", "vela server address (default VELA_ADDR or http://127.0.0.1:8182)")
	fs.IntVar(&limit, "limit", 0, "Maximum number of document hits to return")
	fs.Var(&keywords, "keyword", "Plain keyword for BM25 matching (repeatable)")
	fs.BoolVar(&asJSON, "json", false, "Output raw JSON")

	if err := fs.Parse(args); err != nil {
		return err
	}

	// Input validation.
	if limit < 0 {
		return fmt.Errorf("search: --limit must be non-negative (got %d)", limit)
	}
	question := strings.TrimSpace(strings.Join(fs.Args(), " "))
	if question == "" && len(keywords) == 0 {
		return errors.New("search: a <question> argument or at least one --keyword is required")
	}

	client, err := newClient(resolveAddr(addr), nil)
	if err != nil {
		return err
	}

	res, raw, err := client.Search(ctx, model.SearchRequest{
		Question: question,
		Keywords: []string(keywords),
		Limit:    limit,
	})
	if err != nil {
		return err
	}
	if asJSON {
		return writeRawJSON(stdout, raw)
	}
	printSearchResult(stdout, res)
	return nil
}

func runGet(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("get", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var addr string
	var startLine int
	var endLine int
	var asJSON bool
	fs.StringVar(&addr, "addr", "", "vela server address (default VELA_ADDR or http://127.0.0.1:8182)")
	fs.IntVar(&startLine, "start", 0, "Optional 1-based inclusive starting line")
	fs.IntVar(&endLine, "end", 0, "Optional 1-based inclusive ending line")
	fs.BoolVar(&asJSON, "json", false, "Output raw JSON")

	if err := fs.Parse(args); err != nil {
		return err
	}

	// Input validation.
	if fs.NArg() != 1 {
		return errors.New("get: requires exactly one <path> argument")
	}
	if startLine < 0 || endLine < 0 {
		return errors.New("get: --start and --end must be non-negative")
	}
	if startLine > 0 && endLine > 0 && startLine > endLine {
		return fmt.Errorf("get: --start (%d) must not exceed --end (%d)", startLine, endLine)
	}

	client, err := newClient(resolveAddr(addr), nil)
	if err != nil {
		return err
	}

	res, raw, err := client.Get(ctx, model.GetRequest{
		Path:      fs.Arg(0),
		StartLine: startLine,
		EndLine:   endLine,
	})
	if err != nil {
		return err
	}
	if asJSON {
		return writeRawJSON(stdout, raw)
	}
	printGetResult(stdout, res)
	return nil
}

func writeRawJSON(w io.Writer, raw []byte) error {
	trimmed := bytes.TrimSpace(raw)
	if _, err := w.Write(trimmed); err != nil {
		return err
	}
	_, err := io.WriteString(w, "\n")
	return err
}

func printSyncResult(w io.Writer, res model.SyncResult) {
	fmt.Fprintf(w, "Sync completed in %dms\n", res.DurationMs)
	fmt.Fprintf(w, "  Documents: +%d added, ~%d modified, -%d deleted, %d unchanged\n",
		res.Added, res.Modified, res.Deleted, res.Unchanged)
	fmt.Fprintf(w, "  Chunks:    %d total (%d embedded, %d reused)\n",
		res.ChunksTotal, res.ChunksEmbedded, res.ChunksReused)
	if res.FullReembed {
		fmt.Fprintln(w, "  Full re-embed: yes")
	}
}

func printStatusResult(w io.Writer, res model.StatusResult) {
	lastSync := "never"
	if res.LastSyncAt != nil {
		lastSync = res.LastSyncAt.UTC().Format(time.RFC3339)
	}

	fmt.Fprintf(w, "Root:      %s\n", res.Root)
	fmt.Fprintf(w, "Indexed:   %d docs, %d chunks, %d links\n", res.DocCount, res.ChunkCount, res.LinkCount)
	fmt.Fprintf(w, "Last sync: %s (syncing: %t)\n", lastSync, res.Syncing)
	fmt.Fprintf(w, "Pending:   +%d added, ~%d modified, -%d deleted\n",
		res.PendingAdded, res.PendingModified, res.PendingDeleted)

	var caps []string
	if res.Capabilities.BM25 {
		caps = append(caps, "bm25")
	}
	if res.Capabilities.Embedding {
		caps = append(caps, fmt.Sprintf("embedding(%s)", res.Capabilities.EmbedModel))
	}
	if res.Capabilities.Rerank {
		caps = append(caps, fmt.Sprintf("rerank(%s)", res.Capabilities.RerankModel))
	}
	fmt.Fprintf(w, "Retrieval: %s\n", strings.Join(caps, ", "))
	fmt.Fprintf(w, "Embedder:  %s\n", formatHealthState(res.EmbedderHealth))
	fmt.Fprintf(w, "Reranker:  %s\n", formatHealthState(res.RerankerHealth))
}

func formatHealthState(h model.HealthState) string {
	if !h.Enabled {
		return "disabled"
	}
	if h.Healthy {
		return "healthy"
	}
	if h.Error != "" {
		return "unhealthy (" + h.Error + ")"
	}
	return "unhealthy"
}

func printListResult(w io.Writer, res model.ListResult) {
	fmt.Fprintf(w, "Root: %s (%d documents)\n", res.Root, res.Count)
	if len(res.Items) == 0 {
		fmt.Fprintln(w, "(no documents indexed)")
		return
	}
	for _, item := range res.Items {
		if item.Title != "" {
			fmt.Fprintf(w, "  %s  —  %s\n", item.Path, item.Title)
		} else {
			fmt.Fprintf(w, "  %s\n", item.Path)
		}
		if item.Summary != "" {
			fmt.Fprintf(w, "    %s\n", item.Summary)
		}
	}
}

func printSearchResult(w io.Writer, res model.SearchResult) {
	if res.IndexStale {
		fmt.Fprintln(w, "[stale] index may be out of date; run `vela sync`")
	}
	if res.LowConfidence {
		if res.LowConfidenceReason != "" {
			fmt.Fprintf(w, "[low confidence] %s\n", res.LowConfidenceReason)
		} else {
			fmt.Fprintln(w, "[low confidence]")
		}
	}
	if len(res.Hits) == 0 {
		fmt.Fprintln(w, "(no matches)")
		return
	}
	for i, hit := range res.Hits {
		fmt.Fprintf(w, "%d. %s:%d-%d (score: %.4f", i+1, hit.Path, hit.StartLine, hit.EndLine, hit.Score)
		if len(hit.MatchedBy) > 0 {
			fmt.Fprintf(w, ", matched_by: %s", strings.Join(hit.MatchedBy, "+"))
		}
		fmt.Fprintln(w, ")")
		if hit.Title != "" || hit.HeadingChain != "" {
			switch {
			case hit.Title != "" && hit.HeadingChain != "" && hit.HeadingChain != hit.Title:
				fmt.Fprintf(w, "   %s › %s\n", hit.Title, hit.HeadingChain)
			case hit.Title != "":
				fmt.Fprintf(w, "   %s\n", hit.Title)
			default:
				fmt.Fprintf(w, "   %s\n", hit.HeadingChain)
			}
		}
		if hit.Snippet != "" {
			for _, line := range strings.Split(strings.TrimRight(hit.Snippet, "\n"), "\n") {
				fmt.Fprintf(w, "   | %s\n", line)
			}
		}
	}
}

func printGetResult(w io.Writer, res model.GetResult) {
	if res.Title != "" {
		fmt.Fprintf(w, "# %s (%s, lines %d-%d of %d)\n", res.Title, res.Path, res.StartLine, res.EndLine, res.TotalLines)
	} else {
		fmt.Fprintf(w, "# %s (lines %d-%d of %d)\n", res.Path, res.StartLine, res.EndLine, res.TotalLines)
	}
	if res.StaleNotice != "" {
		fmt.Fprintf(w, "[stale] %s\n", res.StaleNotice)
	}
	fmt.Fprintln(w, "")
	if res.Content != "" {
		fmt.Fprintln(w, res.Content)
	}
	if len(res.Inlinks) > 0 {
		fmt.Fprintln(w, "\nInlinks:")
		printLinks(w, res.Inlinks)
	}
	if len(res.Outlinks) > 0 {
		fmt.Fprintln(w, "\nOutlinks:")
		printLinks(w, res.Outlinks)
	}
}

func printLinks(w io.Writer, links []model.GetLink) {
	for _, l := range links {
		fmt.Fprintf(w, "  - %s\n", l.Path)
		for _, ctxLine := range l.ContextLines {
			fmt.Fprintf(w, "      %s\n", ctxLine)
		}
	}
}
