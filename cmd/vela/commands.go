package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/hx652/vela/internal/harbor"
	"github.com/hx652/vela/internal/transport"
)

// optionalIntFlag tracks whether an integer flag was explicitly supplied on the
// command line so omitted flags stay nil while explicit values (including 0)
// produce a non-nil pointer.
type optionalIntFlag struct {
	set bool
	val int
}

func (f *optionalIntFlag) String() string {
	if !f.set {
		return ""
	}
	return strconv.Itoa(f.val)
}

func (f *optionalIntFlag) Set(s string) error {
	v, err := strconv.Atoi(s)
	if err != nil {
		return err
	}
	f.val = v
	f.set = true
	return nil
}

func (f *optionalIntFlag) ptr() *int {
	if !f.set {
		return nil
	}
	v := f.val
	return &v
}

// clientFlags holds the shared --addr and --json flags accepted by all thin CLI
// subcommands, initialized from global flags / VELA_ADDR / defaultServerAddr.
type clientFlags struct {
	addr    string
	jsonOut bool
}

func bindClientFlags(fs *flag.FlagSet, globals globalOptions) *clientFlags {
	cf := &clientFlags{
		addr:    globals.addr,
		jsonOut: globals.jsonOut,
	}
	fs.StringVar(&cf.addr, "addr", globals.addr, "vela server base URL")
	fs.BoolVar(&cf.jsonOut, "json", globals.jsonOut, "output raw JSON")
	return cf
}

// parseFlagsInterleaved allows flags to appear before, between, or after
// positional arguments while still honoring "--" as the end-of-flags marker.
func parseFlagsInterleaved(fs *flag.FlagSet, args []string) ([]string, error) {
	var flagArgs []string
	var positionals []string

	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			positionals = append(positionals, args[i+1:]...)
			break
		}
		if strings.HasPrefix(arg, "-") && arg != "-" {
			name := strings.TrimLeft(arg, "-")
			if eq := strings.IndexByte(name, '='); eq >= 0 {
				flagArgs = append(flagArgs, arg)
				continue
			}
			f := fs.Lookup(name)
			if f == nil {
				// Forward unknown flags and -h/--help to fs.Parse for standard reporting.
				flagArgs = append(flagArgs, arg)
				continue
			}
			flagArgs = append(flagArgs, arg)
			isBool := false
			if bf, ok := f.Value.(interface{ IsBoolFlag() bool }); ok && bf.IsBoolFlag() {
				isBool = true
			}
			if !isBool && i+1 < len(args) {
				i++
				flagArgs = append(flagArgs, args[i])
			}
			continue
		}
		positionals = append(positionals, arg)
	}

	if err := fs.Parse(flagArgs); err != nil {
		return nil, err
	}
	return positionals, nil
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func parseKeywordsCSV(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func compactDate(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "-"
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC().Format("2006-01-02")
	}
	return s
}

func listItemDate(item harbor.ListItem, sortMode string) string {
	if sortMode == "created" {
		if item.Created != "" {
			return compactDate(item.Created)
		}
		return compactDate(item.Mtime)
	}
	if item.Updated != "" {
		return compactDate(item.Updated)
	}
	if item.Created != "" {
		return compactDate(item.Created)
	}
	return compactDate(item.Mtime)
}

func formatStringList(items []string) string {
	if len(items) == 0 {
		return "(none)"
	}
	return strings.Join(items, ", ")
}

func cmdHealth(ctx context.Context, args []string, globals globalOptions, env cliEnv) error {
	const usage = "Usage: vela health [--addr URL] [--json]\n"
	fs := flag.NewFlagSet("health", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	cf := bindClientFlags(fs, globals)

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

	client := transport.NewClient(cf.addr, transport.ClientOptions{})
	res, err := client.Health(ctx)
	if err != nil {
		return err
	}
	if cf.jsonOut {
		return writeJSON(env.stdout, res)
	}
	fmt.Fprintf(env.stdout, "status: %s\nkb_count: %d\n", res.Status, res.KBCount)
	return nil
}

func cmdKBs(ctx context.Context, args []string, globals globalOptions, env cliEnv) error {
	const usage = "Usage: vela kbs [--addr URL] [--json]\n"
	fs := flag.NewFlagSet("kbs", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	cf := bindClientFlags(fs, globals)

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

	client := transport.NewClient(cf.addr, transport.ClientOptions{})
	kbs, err := client.ListKBs(ctx)
	if err != nil {
		return err
	}
	if kbs == nil {
		kbs = []harbor.KBSummary{}
	}
	if cf.jsonOut {
		return writeJSON(env.stdout, kbs)
	}
	if len(kbs) == 0 {
		fmt.Fprintln(env.stdout, "No knowledge bases configured.")
		return nil
	}

	tw := tabwriter.NewWriter(env.stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tDOCS\tHOST_PATH\tMETA_FILES\tSUMMARY")
	for _, kb := range kbs {
		hostPath := kb.HostPath
		if hostPath == "" {
			hostPath = "-"
		}
		metaFiles := "-"
		if len(kb.MetaFiles) > 0 {
			metaFiles = strings.Join(kb.MetaFiles, ", ")
		}
		fmt.Fprintf(tw, "%s\t%d\t%s\t%s\t%s\n", kb.Name, kb.DocCount, hostPath, metaFiles, kb.Summary)
	}
	return tw.Flush()
}

type reloadSyncError struct {
	KB    string `json:"kb"`
	Error string `json:"error"`
	Retry string `json:"retry,omitempty"`
}

type reloadSyncOutput struct {
	Reload *harbor.ReloadReport `json:"reload"`
	Synced []harbor.SyncResult  `json:"synced"`
	Errors []reloadSyncError    `json:"errors,omitempty"`
}

// formatSyncRetryCmd builds the direct retry command for a failed sync,
// preserving an explicit non-empty --addr flag and inserting "--" before a
// KB name that starts with "-".
func formatSyncRetryCmd(kbName string, addr string, addrExplicit bool) string {
	parts := []string{"vela", "sync"}
	if addrExplicit && addr != "" {
		parts = append(parts, "--addr", addr)
	}
	if strings.HasPrefix(kbName, "-") {
		parts = append(parts, "--")
	}
	parts = append(parts, kbName)
	return strings.Join(parts, " ")
}

// reloadSyncTargets returns the deduplicated, ascending-sorted union of Added
// and ContentScopeChanged KBs from report.
func reloadSyncTargets(report *harbor.ReloadReport) []string {
	seen := make(map[string]struct{}, len(report.Added)+len(report.ContentScopeChanged))
	targets := make([]string, 0, len(report.Added)+len(report.ContentScopeChanged))
	for _, name := range report.Added {
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		targets = append(targets, name)
	}
	for _, name := range report.ContentScopeChanged {
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		targets = append(targets, name)
	}
	slices.Sort(targets)
	return targets
}

func cmdReload(ctx context.Context, args []string, globals globalOptions, env cliEnv) error {
	const usage = "Usage: vela reload [--sync] [--addr URL] [--json]\n"
	fs := flag.NewFlagSet("reload", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	cf := bindClientFlags(fs, globals)
	syncTargetsFlag := fs.Bool("sync", false, "sync added and content-scope-changed knowledge bases after reload")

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

	addrSet := globals.addrSet
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "addr" {
			addrSet = true
		}
	})

	client := transport.NewClient(cf.addr, transport.ClientOptions{})
	report, reloadErr := client.Reload(ctx)
	if report == nil {
		return reloadErr
	}

	if !*syncTargetsFlag {
		if cf.jsonOut {
			if err := writeJSON(env.stdout, report); err != nil {
				return errors.Join(reloadErr, err)
			}
			return reloadErr
		}
		printReloadReport(env.stdout, report)
		return reloadErr
	}

	targets := reloadSyncTargets(report)
	out := reloadSyncOutput{
		Reload: report,
		Synced: make([]harbor.SyncResult, 0, len(targets)),
	}
	var syncErrs []error
	for _, kbName := range targets {
		sr, serr := client.Sync(ctx, kbName, harbor.SyncOptions{})
		if serr != nil {
			retryCmd := formatSyncRetryCmd(kbName, cf.addr, addrSet)
			out.Errors = append(out.Errors, reloadSyncError{KB: kbName, Error: serr.Error(), Retry: retryCmd})
			syncErrs = append(syncErrs, fmt.Errorf("sync %s failed (retry with: %s): %w", kbName, retryCmd, serr))
			continue
		}
		out.Synced = append(out.Synced, sr)
	}

	if cf.jsonOut {
		if err := writeJSON(env.stdout, out); err != nil {
			return errors.Join(append([]error{reloadErr, err}, syncErrs...)...)
		}
	} else {
		printReloadReport(env.stdout, report)
		if len(targets) > 0 {
			fmt.Fprintln(env.stdout, "synced:")
			for _, sr := range out.Synced {
				fmt.Fprintf(env.stdout, "  %s: added=%d updated=%d touched=%d deleted=%d skipped=%d (%dms)\n",
					sr.KB, sr.Added, sr.Updated, sr.Touched, sr.Deleted, sr.Skipped, sr.DurationMS)
			}
			for _, se := range out.Errors {
				fmt.Fprintf(env.stdout, "  %s: FAILED (%s); retry with: %s\n", se.KB, se.Error, se.Retry)
			}
		}
	}

	var allErrs []error
	if reloadErr != nil {
		allErrs = append(allErrs, reloadErr)
	}
	allErrs = append(allErrs, syncErrs...)
	if len(allErrs) > 0 {
		return errors.Join(allErrs...)
	}
	return nil
}

func printReloadReport(w io.Writer, report *harbor.ReloadReport) {
	fmt.Fprintf(w, "added: %s\n", formatStringList(report.Added))
	fmt.Fprintf(w, "updated: %s\n", formatStringList(report.Updated))
	fmt.Fprintf(w, "content_scope_changed: %s\n", formatStringList(report.ContentScopeChanged))
	fmt.Fprintf(w, "removed: %s\n", formatStringList(report.Removed))
	fmt.Fprintf(w, "unchanged: %s\n", formatStringList(report.Unchanged))
}

func cmdSync(ctx context.Context, args []string, globals globalOptions, env cliEnv) error {
	const usage = "Usage: vela sync <kb> [--full] [--addr URL] [--json]\n"
	fs := flag.NewFlagSet("sync", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	cf := bindClientFlags(fs, globals)
	full := fs.Bool("full", false, "force full re-parse and re-embed")

	pos, err := parseFlagsInterleaved(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(env.stdout, usage)
			return flag.ErrHelp
		}
		return &usageError{err: err, usage: usage}
	}
	if len(pos) != 1 {
		return &usageError{err: fmt.Errorf("expected 1 argument (<kb>), got %d", len(pos)), usage: usage}
	}

	client := transport.NewClient(cf.addr, transport.ClientOptions{})
	res, err := client.Sync(ctx, pos[0], harbor.SyncOptions{Full: *full})
	if err != nil {
		return err
	}
	if cf.jsonOut {
		return writeJSON(env.stdout, res)
	}
	fmt.Fprintf(env.stdout, "kb: %s\nadded: %d\nupdated: %d\ntouched: %d\ndeleted: %d\nskipped: %d\nfull_reembed: %t\nduration_ms: %d\n",
		res.KB, res.Added, res.Updated, res.Touched, res.Deleted, res.Skipped, res.FullReembed, res.DurationMS)
	return nil
}

func cmdStatus(ctx context.Context, args []string, globals globalOptions, env cliEnv) error {
	const usage = "Usage: vela status <kb> [--addr URL] [--json]\n"
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	cf := bindClientFlags(fs, globals)

	pos, err := parseFlagsInterleaved(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(env.stdout, usage)
			return flag.ErrHelp
		}
		return &usageError{err: err, usage: usage}
	}
	if len(pos) != 1 {
		return &usageError{err: fmt.Errorf("expected 1 argument (<kb>), got %d", len(pos)), usage: usage}
	}

	client := transport.NewClient(cf.addr, transport.ClientOptions{})
	res, err := client.Status(ctx, pos[0])
	if err != nil {
		return err
	}
	if cf.jsonOut {
		return writeJSON(env.stdout, res)
	}

	fmt.Fprintf(env.stdout, "kb: %s\n", res.KB)
	fmt.Fprintf(env.stdout, "summary: %s\n", res.Summary)
	if res.HostPath != "" {
		fmt.Fprintf(env.stdout, "host_path: %s\n", res.HostPath)
	}
	fmt.Fprintf(env.stdout, "meta_files: %s\n", formatStringList(res.MetaFiles))
	fmt.Fprintf(env.stdout, "docs: %d  chunks: %d  links: %d\n", res.DocCount, res.ChunkCount, res.LinkCount)
	lastSync := res.LastSync
	if lastSync == "" {
		lastSync = "never"
	}
	fmt.Fprintf(env.stdout, "last_sync: %s\n", lastSync)
	fmt.Fprintf(env.stdout, "pending: added=%d modified=%d deleted=%d\n",
		res.Pending.Added, res.Pending.Modified, res.Pending.Deleted)
	if res.EmbedFingerprint != "" {
		fmt.Fprintf(env.stdout, "embed_fingerprint: %s (match=%t)\n", res.EmbedFingerprint, res.EmbedFingerprintMatch)
	}
	fmt.Fprintf(env.stdout, "capabilities: bm25=%t embedding=%t rerank=%t\n",
		res.Capabilities.BM25, res.Capabilities.Embedding, res.Capabilities.Rerank)
	if res.InferenceHealth.Embedding.Enabled {
		fmt.Fprintf(env.stdout, "embedding_health: healthy=%t latency_ms=%d",
			res.InferenceHealth.Embedding.Healthy, res.InferenceHealth.Embedding.LatencyMS)
		if res.InferenceHealth.Embedding.Error != "" {
			fmt.Fprintf(env.stdout, " error=%q", res.InferenceHealth.Embedding.Error)
		}
		fmt.Fprintln(env.stdout)
	}
	if res.InferenceHealth.Rerank.Enabled {
		fmt.Fprintf(env.stdout, "rerank_health: healthy=%t latency_ms=%d",
			res.InferenceHealth.Rerank.Healthy, res.InferenceHealth.Rerank.LatencyMS)
		if res.InferenceHealth.Rerank.Error != "" {
			fmt.Fprintf(env.stdout, " error=%q", res.InferenceHealth.Rerank.Error)
		}
		fmt.Fprintln(env.stdout)
	}
	return nil
}

func cmdMeta(ctx context.Context, args []string, globals globalOptions, env cliEnv) error {
	const usage = "Usage: vela meta <kb> [--addr URL] [--json]\n"
	fs := flag.NewFlagSet("meta", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	cf := bindClientFlags(fs, globals)

	pos, err := parseFlagsInterleaved(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(env.stdout, usage)
			return flag.ErrHelp
		}
		return &usageError{err: err, usage: usage}
	}
	if len(pos) != 1 {
		return &usageError{err: fmt.Errorf("expected 1 argument (<kb>), got %d", len(pos)), usage: usage}
	}

	client := transport.NewClient(cf.addr, transport.ClientOptions{})
	res, err := client.GetMeta(ctx, pos[0])
	if err != nil {
		return err
	}
	if res.Files == nil {
		res.Files = []harbor.MetaFile{}
	}
	if cf.jsonOut {
		return writeJSON(env.stdout, res)
	}
	if len(res.Files) == 0 {
		fmt.Fprintf(env.stdout, "No metadata files configured for %s.\n", res.KB)
		return nil
	}

	for i, f := range res.Files {
		if i > 0 {
			if _, err := fmt.Fprintln(env.stdout); err != nil {
				return err
			}
		}
		header := fmt.Sprintf("# %s", f.Path)
		if f.HostPath != "" {
			header += fmt.Sprintf(" (%s)", f.HostPath)
		}
		if _, err := fmt.Fprintln(env.stdout, header); err != nil {
			return err
		}
		if f.Content != "" {
			if _, err := fmt.Fprint(env.stdout, f.Content); err != nil {
				return err
			}
			if !strings.HasSuffix(f.Content, "\n") {
				if _, err := fmt.Fprintln(env.stdout); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func cmdList(ctx context.Context, args []string, globals globalOptions, env cliEnv) error {
	const usage = "Usage: vela list <kb> [--path <prefix>] [--sort path|updated|created] [--limit N] [--addr URL] [--json]\n"
	fs := flag.NewFlagSet("list", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	cf := bindClientFlags(fs, globals)
	prefix := fs.String("path", "", "filter by path prefix")
	sortBy := fs.String("sort", "", "sort order: path, updated, or created")
	var limit optionalIntFlag
	fs.Var(&limit, "limit", "maximum number of documents to return")

	pos, err := parseFlagsInterleaved(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(env.stdout, usage)
			return flag.ErrHelp
		}
		return &usageError{err: err, usage: usage}
	}
	if len(pos) != 1 {
		return &usageError{err: fmt.Errorf("expected 1 argument (<kb>), got %d", len(pos)), usage: usage}
	}

	req := harbor.ListRequest{
		Path:  *prefix,
		Sort:  *sortBy,
		Limit: limit.ptr(),
	}
	client := transport.NewClient(cf.addr, transport.ClientOptions{})
	res, err := client.List(ctx, pos[0], req)
	if err != nil {
		return err
	}
	if cf.jsonOut {
		return writeJSON(env.stdout, res)
	}
	if len(res.Items) == 0 {
		fmt.Fprintf(env.stdout, "No documents found in %s.\n", res.KB)
		return nil
	}

	dateHeader := "UPDATED"
	if *sortBy == "created" {
		dateHeader = "CREATED"
	}

	tw := tabwriter.NewWriter(env.stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintf(tw, "PATH\t%s\tLINES\tTITLE\n", dateHeader)
	for _, item := range res.Items {
		fmt.Fprintf(tw, "%s\t%s\t%d\t%s\n", item.Path, listItemDate(item, *sortBy), item.TotalLines, item.Title)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if res.Total > res.Count {
		fmt.Fprintf(env.stdout, "\nShowing %d of %d documents.\n", res.Count, res.Total)
	}
	return nil
}

func cmdSearch(ctx context.Context, args []string, globals globalOptions, env cliEnv) error {
	const usage = "Usage: vela search <kb> <question> [--keywords k1,k2] [--limit N] [--addr URL] [--json]\n"
	fs := flag.NewFlagSet("search", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	cf := bindClientFlags(fs, globals)
	keywordsCSV := fs.String("keywords", "", "comma-separated exact keywords")
	var limit optionalIntFlag
	fs.Var(&limit, "limit", "maximum number of hits to return")

	pos, err := parseFlagsInterleaved(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(env.stdout, usage)
			return flag.ErrHelp
		}
		return &usageError{err: err, usage: usage}
	}
	if len(pos) != 2 {
		return &usageError{err: fmt.Errorf("expected 2 arguments (<kb> <question>), got %d", len(pos)), usage: usage}
	}

	req := harbor.SearchRequest{
		Question: pos[1],
		Keywords: parseKeywordsCSV(*keywordsCSV),
		Limit:    limit.ptr(),
	}
	client := transport.NewClient(cf.addr, transport.ClientOptions{})
	res, err := client.Search(ctx, pos[0], req)
	if err != nil {
		return err
	}
	if cf.jsonOut {
		return writeJSON(env.stdout, res)
	}
	if len(res.Hits) == 0 {
		fmt.Fprintln(env.stdout, "No hits.")
		return nil
	}
	if res.LowConfidence {
		fmt.Fprintln(env.stdout, "[low confidence]")
	}
	for i, hit := range res.Hits {
		if i > 0 {
			fmt.Fprintln(env.stdout)
		}
		fmt.Fprintf(env.stdout, "%d. %s (lines %d-%d/%d, score=%.4f, matched=%s)\n",
			i+1, hit.Path, hit.StartLine, hit.EndLine, hit.TotalLines, hit.Score, strings.Join(hit.MatchedBy, "+"))
		if hit.Title != "" {
			fmt.Fprintf(env.stdout, "   title: %s\n", hit.Title)
		}
		if hit.HeadingChain != "" {
			fmt.Fprintf(env.stdout, "   section: %s\n", hit.HeadingChain)
		}
		if hit.Snippet != "" {
			fmt.Fprintf(env.stdout, "   %s\n", strings.ReplaceAll(strings.TrimSpace(hit.Snippet), "\n", "\n   "))
		}
	}
	return nil
}

func cmdGet(ctx context.Context, args []string, globals globalOptions, env cliEnv) error {
	const usage = "Usage: vela get <kb> <path> [--start-line N] [--end-line N] [--addr URL] [--json]\n"
	fs := flag.NewFlagSet("get", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	cf := bindClientFlags(fs, globals)
	var startLine optionalIntFlag
	var endLine optionalIntFlag
	fs.Var(&startLine, "start-line", "1-based inclusive start line")
	fs.Var(&endLine, "end-line", "1-based inclusive end line")

	pos, err := parseFlagsInterleaved(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(env.stdout, usage)
			return flag.ErrHelp
		}
		return &usageError{err: err, usage: usage}
	}
	if len(pos) != 2 {
		return &usageError{err: fmt.Errorf("expected 2 arguments (<kb> <path>), got %d", len(pos)), usage: usage}
	}

	req := harbor.GetRequest{
		Path:      pos[1],
		StartLine: startLine.ptr(),
		EndLine:   endLine.ptr(),
	}
	client := transport.NewClient(cf.addr, transport.ClientOptions{})
	res, err := client.Get(ctx, pos[0], req)
	if err != nil {
		return err
	}
	if cf.jsonOut {
		return writeJSON(env.stdout, res)
	}

	header := fmt.Sprintf("# %s (%d-%d/%d)", res.Path, res.StartLine, res.EndLine, res.TotalLines)
	if res.Stale {
		header += " [stale]"
	}
	if _, err := fmt.Fprintln(env.stdout, header); err != nil {
		return err
	}
	if res.Content != "" {
		if _, err := fmt.Fprint(env.stdout, res.Content); err != nil {
			return err
		}
		if !strings.HasSuffix(res.Content, "\n") {
			if _, err := fmt.Fprintln(env.stdout); err != nil {
				return err
			}
		}
	}
	if len(res.Inlinks) > 0 {
		paths := make([]string, len(res.Inlinks))
		for i, l := range res.Inlinks {
			paths[i] = l.Path
		}
		if _, err := fmt.Fprintf(env.stdout, "\ninlinks: %s\n", strings.Join(paths, ", ")); err != nil {
			return err
		}
	}
	if len(res.Outlinks) > 0 {
		paths := make([]string, len(res.Outlinks))
		for i, l := range res.Outlinks {
			paths[i] = l.Path
		}
		if _, err := fmt.Fprintf(env.stdout, "outlinks: %s\n", strings.Join(paths, ", ")); err != nil {
			return err
		}
	}
	if len(res.Attachments) > 0 {
		paths := make([]string, len(res.Attachments))
		for i, a := range res.Attachments {
			paths[i] = a.Path
		}
		if _, err := fmt.Fprintf(env.stdout, "attachments: %s\n", strings.Join(paths, ", ")); err != nil {
			return err
		}
	}
	return nil
}
