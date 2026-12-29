package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/hx652/vela/internal/config"
	"github.com/hx652/vela/internal/harbor"
	"github.com/hx652/vela/internal/infer"
	"github.com/hx652/vela/internal/kb"
	"github.com/hx652/vela/internal/retrieval"
	"github.com/hx652/vela/internal/transport"
)

const (
	defaultServerURL = "http://127.0.0.1:8180"
	shutdownTimeout  = 20 * time.Second
)

type reloadWithSyncResult struct {
	Reload harbor.ReloadResult `json:"reload"`
	Synced []kb.SyncResult     `json:"synced"`
}

// optionalInt distinguishes an omitted integer flag from an explicit value
// (including 0 or negative numbers).
type optionalInt struct {
	set bool
	val int
}

func (o *optionalInt) String() string {
	if !o.set {
		return ""
	}
	return strconv.Itoa(o.val)
}

func (o *optionalInt) Set(s string) error {
	v, err := strconv.Atoi(s)
	if err != nil {
		return fmt.Errorf("invalid integer %q", s)
	}
	o.val = v
	o.set = true
	return nil
}

func (o *optionalInt) ptr() *int {
	if !o.set {
		return nil
	}
	v := o.val
	return &v
}

func defaultURL() string {
	if u := strings.TrimSpace(os.Getenv("VELA_URL")); u != "" {
		return u
	}
	return defaultServerURL
}

func newFlagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	return fs
}

func newClientFlagSet(name string) (*flag.FlagSet, *string) {
	fs := newFlagSet(name)
	url := fs.String("url", defaultURL(), "vela server base URL (env: VELA_URL)")
	return fs, url
}

// parseCommandFlags allows flags to appear either before or after positional
// arguments (e.g. "vela sync kb1 --full" as well as "vela sync --full kb1").
// Arguments after "--" are always treated as positional.
func parseCommandFlags(fs *flag.FlagSet, args []string, stderr io.Writer) ([]string, bool, error) {
	reordered := reorderFlags(fs, args)
	if err := fs.Parse(reordered); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fs.SetOutput(stderr)
			fs.Usage()
			return nil, true, nil
		}
		return nil, false, fmt.Errorf("%s: %w", fs.Name(), err)
	}
	return fs.Args(), false, nil
}

func reorderFlags(fs *flag.FlagSet, args []string) []string {
	var flags, positionals []string
	hasSeparator := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			hasSeparator = true
			positionals = append(positionals, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			positionals = append(positionals, arg)
			continue
		}

		flags = append(flags, arg)

		trimmed := strings.TrimLeft(arg, "-")
		if strings.Contains(trimmed, "=") {
			continue
		}
		f := fs.Lookup(trimmed)
		if f == nil {
			continue
		}
		if bf, ok := f.Value.(interface{ IsBoolFlag() bool }); ok && bf.IsBoolFlag() {
			continue
		}
		if i+1 < len(args) {
			i++
			flags = append(flags, args[i])
		}
	}
	if hasSeparator {
		flags = append(flags, "--")
	}
	return append(flags, positionals...)
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}

func runServe(ctx context.Context, args []string, stderr io.Writer) error {
	fs := newFlagSet("serve")
	serverConfigPath := fs.String("server-config", "", "path to server.yaml (required)")
	kbsConfigPath := fs.String("kbs-config", "", "path to kbs.yaml (required)")

	pos, helpShown, err := parseCommandFlags(fs, args, stderr)
	if err != nil {
		return err
	}
	if helpShown {
		return nil
	}
	// Input validation.
	if len(pos) > 0 {
		return fmt.Errorf("serve: unexpected positional arguments: %s", strings.Join(pos, " "))
	}
	if strings.TrimSpace(*serverConfigPath) == "" {
		return fmt.Errorf("serve: --server-config is required")
	}
	if strings.TrimSpace(*kbsConfigPath) == "" {
		return fmt.Errorf("serve: --kbs-config is required")
	}

	logger := slog.New(slog.NewTextHandler(stderr, nil))

	srvCfg, err := config.LoadServerConfig(*serverConfigPath)
	if err != nil {
		return fmt.Errorf("load server config: %w", err)
	}

	emb, err := infer.NewHTTPEmbedder(infer.EmbedderOptions{
		Enabled:            srvCfg.Inference.Embedder.Enabled,
		BaseURL:            srvCfg.Inference.Embedder.BaseURL,
		Model:              srvCfg.Inference.Embedder.Model,
		QueryPrefix:        srvCfg.Inference.Embedder.QueryPrefix,
		APIKey:             srvCfg.Inference.Embedder.APIKey,
		Timeout:            srvCfg.Inference.Embedder.Timeout,
		MaxBatchSize:       srvCfg.Inference.Embedder.MaxBatchSize,
		MaxSyncConcurrency: srvCfg.Inference.Embedder.MaxSyncConcurrency,
	})
	if err != nil {
		return fmt.Errorf("init embedder: %w", err)
	}

	rr, err := infer.NewHTTPReranker(infer.RerankerOptions{
		Enabled: srvCfg.Inference.Reranker.Enabled,
		BaseURL: srvCfg.Inference.Reranker.BaseURL,
		Model:   srvCfg.Inference.Reranker.Model,
		APIKey:  srvCfg.Inference.Reranker.APIKey,
		Timeout: srvCfg.Inference.Reranker.Timeout,
	})
	if err != nil {
		return fmt.Errorf("init reranker: %w", err)
	}

	h, err := harbor.Open(ctx, harbor.Options{
		ServerConfig:  srvCfg,
		KBsConfigPath: *kbsConfigPath,
		Embedder:      emb,
		Reranker:      rr,
		Logger:        logger,
	})
	if err != nil {
		return fmt.Errorf("open harbor: %w", err)
	}

	handler := transport.NewHandler(h, transport.ServerOptions{
		Logger: logger,
	})

	srv := &http.Server{
		Addr:              srvCfg.Listen,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
	}

	ln, err := net.Listen("tcp", srvCfg.Listen)
	if err != nil {
		_ = h.Close()
		return fmt.Errorf("listen %s: %w", srvCfg.Listen, err)
	}

	logger.Info("vela server listening",
		"addr", ln.Addr().String(),
		"index_dir", srvCfg.IndexDir,
		"kbs_config", *kbsConfigPath,
	)

	errCh := make(chan error, 1)
	go func() {
		if serveErr := srv.Serve(ln); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			errCh <- serveErr
		}
		close(errCh)
	}()

	var runErr error
	select {
	case serveErr := <-errCh:
		runErr = serveErr
	case <-ctx.Done():
		logger.Info("shutting down vela server")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			runErr = fmt.Errorf("http shutdown: %w", err)
		}
		if serveErr := <-errCh; serveErr != nil {
			runErr = errors.Join(runErr, serveErr)
		}
	}

	if err := h.Close(); err != nil {
		runErr = errors.Join(runErr, fmt.Errorf("close harbor: %w", err))
	}
	return runErr
}

func runHealth(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs, baseURL := newClientFlagSet("health")
	pos, helpShown, err := parseCommandFlags(fs, args, stderr)
	if err != nil {
		return err
	}
	if helpShown {
		return nil
	}
	if len(pos) > 0 {
		return fmt.Errorf("health: unexpected arguments: %s", strings.Join(pos, " "))
	}

	c, err := transport.NewClient(*baseURL, transport.ClientOptions{})
	if err != nil {
		return err
	}
	if err := c.Health(ctx); err != nil {
		return err
	}
	return writeJSON(stdout, map[string]string{"status": "ok"})
}

func runKBs(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs, baseURL := newClientFlagSet("kbs")
	pos, helpShown, err := parseCommandFlags(fs, args, stderr)
	if err != nil {
		return err
	}
	if helpShown {
		return nil
	}
	if len(pos) > 0 {
		return fmt.Errorf("kbs: unexpected arguments: %s", strings.Join(pos, " "))
	}

	c, err := transport.NewClient(*baseURL, transport.ClientOptions{})
	if err != nil {
		return err
	}
	res, err := c.ListKBs(ctx)
	if err != nil {
		return err
	}
	return writeJSON(stdout, res)
}

func runReload(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs, baseURL := newClientFlagSet("reload")
	doSync := fs.Bool("sync", false, "sync newly added and content-scope-changed KBs after reload")
	pos, helpShown, err := parseCommandFlags(fs, args, stderr)
	if err != nil {
		return err
	}
	if helpShown {
		return nil
	}
	if len(pos) > 0 {
		return fmt.Errorf("reload: unexpected arguments: %s", strings.Join(pos, " "))
	}

	c, err := transport.NewClient(*baseURL, transport.ClientOptions{})
	if err != nil {
		return err
	}
	res, err := c.Reload(ctx)
	if err != nil {
		return err
	}
	if !*doSync {
		return writeJSON(stdout, res)
	}

	targets := dedupeNames(res.Added, res.ContentScopeChanged)
	synced := make([]kb.SyncResult, 0, len(targets))
	for _, name := range targets {
		syncRes, err := c.Sync(ctx, name, kb.SyncOptions{})
		if err != nil {
			return fmt.Errorf("reload succeeded (added=%v, content_scope_changed=%v), but sync %q failed: %w",
				res.Added, res.ContentScopeChanged, name, err)
		}
		synced = append(synced, syncRes)
	}
	return writeJSON(stdout, reloadWithSyncResult{
		Reload: res,
		Synced: synced,
	})
}

func dedupeNames(lists ...[]string) []string {
	seen := make(map[string]struct{})
	var out []string
	for _, list := range lists {
		for _, name := range list {
			if _, ok := seen[name]; ok {
				continue
			}
			seen[name] = struct{}{}
			out = append(out, name)
		}
	}
	return out
}

func runSync(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs, baseURL := newClientFlagSet("sync")
	full := fs.Bool("full", false, "force full re-parse and re-embed")
	pos, helpShown, err := parseCommandFlags(fs, args, stderr)
	if err != nil {
		return err
	}
	if helpShown {
		return nil
	}
	if len(pos) != 1 {
		return fmt.Errorf("sync: usage: vela sync <kb> [--full] [--url <url>]")
	}

	c, err := transport.NewClient(*baseURL, transport.ClientOptions{})
	if err != nil {
		return err
	}
	res, err := c.Sync(ctx, pos[0], kb.SyncOptions{Full: *full})
	if err != nil {
		return err
	}
	return writeJSON(stdout, res)
}

func runStatus(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs, baseURL := newClientFlagSet("status")
	pos, helpShown, err := parseCommandFlags(fs, args, stderr)
	if err != nil {
		return err
	}
	if helpShown {
		return nil
	}
	if len(pos) != 1 {
		return fmt.Errorf("status: usage: vela status <kb> [--url <url>]")
	}

	c, err := transport.NewClient(*baseURL, transport.ClientOptions{})
	if err != nil {
		return err
	}
	res, err := c.Status(ctx, pos[0])
	if err != nil {
		return err
	}
	return writeJSON(stdout, res)
}

func runMeta(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs, baseURL := newClientFlagSet("meta")
	pos, helpShown, err := parseCommandFlags(fs, args, stderr)
	if err != nil {
		return err
	}
	if helpShown {
		return nil
	}
	if len(pos) != 1 {
		return fmt.Errorf("meta: usage: vela meta <kb> [--url <url>]")
	}

	c, err := transport.NewClient(*baseURL, transport.ClientOptions{})
	if err != nil {
		return err
	}
	res, err := c.GetMeta(ctx, pos[0])
	if err != nil {
		return err
	}
	return writeJSON(stdout, res)
}

func runList(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs, baseURL := newClientFlagSet("list")
	pathPrefix := fs.String("path", "", "filter by KB-relative path prefix")
	sortOrder := fs.String("sort", "", "sort order: path, updated, or created")
	var limit optionalInt
	fs.Var(&limit, "limit", "maximum number of documents to return")

	pos, helpShown, err := parseCommandFlags(fs, args, stderr)
	if err != nil {
		return err
	}
	if helpShown {
		return nil
	}
	if len(pos) != 1 {
		return fmt.Errorf("list: usage: vela list <kb> [--path <prefix>] [--sort path|updated|created] [--limit <n>] [--url <url>]")
	}

	c, err := transport.NewClient(*baseURL, transport.ClientOptions{})
	if err != nil {
		return err
	}
	res, err := c.List(ctx, pos[0], kb.ListRequest{
		PathPrefix: *pathPrefix,
		Sort:       kb.ListSort(*sortOrder),
		Limit:      limit.ptr(),
	})
	if err != nil {
		return err
	}
	return writeJSON(stdout, res)
}

func runSearch(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs, baseURL := newClientFlagSet("search")
	keywordsFlag := fs.String("keywords", "", "comma-separated boost keywords")
	var limit optionalInt
	fs.Var(&limit, "limit", "maximum number of search hits to return")

	pos, helpShown, err := parseCommandFlags(fs, args, stderr)
	if err != nil {
		return err
	}
	if helpShown {
		return nil
	}
	if len(pos) != 2 {
		return fmt.Errorf("search: usage: vela search <kb> <question> [--keywords <k1,k2>] [--limit <n>] [--url <url>]")
	}

	var keywords []string
	if *keywordsFlag != "" {
		for _, part := range strings.Split(*keywordsFlag, ",") {
			if kw := strings.TrimSpace(part); kw != "" {
				keywords = append(keywords, kw)
			}
		}
	}

	c, err := transport.NewClient(*baseURL, transport.ClientOptions{})
	if err != nil {
		return err
	}
	res, err := c.Search(ctx, pos[0], retrieval.SearchRequest{
		Question: pos[1],
		Keywords: keywords,
		Limit:    limit.ptr(),
	})
	if err != nil {
		return err
	}
	return writeJSON(stdout, res)
}

func runGet(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs, baseURL := newClientFlagSet("get")
	var startLine, endLine optionalInt
	fs.Var(&startLine, "start", "1-based inclusive start line")
	fs.Var(&endLine, "end", "1-based inclusive end line")

	pos, helpShown, err := parseCommandFlags(fs, args, stderr)
	if err != nil {
		return err
	}
	if helpShown {
		return nil
	}
	if len(pos) != 2 {
		return fmt.Errorf("get: usage: vela get <kb> <path> [--start <n>] [--end <n>] [--url <url>]")
	}

	c, err := transport.NewClient(*baseURL, transport.ClientOptions{})
	if err != nil {
		return err
	}
	res, err := c.Get(ctx, pos[0], kb.GetRequest{
		Path:      pos[1],
		StartLine: startLine.ptr(),
		EndLine:   endLine.ptr(),
	})
	if err != nil {
		return err
	}
	return writeJSON(stdout, res)
}
