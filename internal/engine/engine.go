// Package engine orchestrates vela's core operations: lock-free reads (List,
// Search, Get, Status) over an atomically swapped immutable index.Snapshot, and
// single-writer coalescing Sync with strict linearizability and fail-fast
// external inference semantics.
package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hx652/vela/internal/model"
	"github.com/hx652/vela/internal/store"
)

const healthCheckTimeout = 500 * time.Millisecond

// ErrClosed is returned when an operation (such as Sync) is attempted after
// Engine.Close has started.
var ErrClosed = errors.New("engine: closed")

// Embedder is the consumer interface for an optional external embedding client.
type Embedder interface {
	Fingerprint() string
	ModelName() string
	EmbedQuery(ctx context.Context, query string) ([]float32, error)
	EmbedDocuments(ctx context.Context, texts []string) ([][]float32, error)
	HealthCheck(ctx context.Context) model.HealthState
}

// Reranker is the consumer interface for an optional external reranking client.
type Reranker interface {
	ModelName() string
	Rerank(ctx context.Context, query string, documents []string) ([]float64, error)
	HealthCheck(ctx context.Context) model.HealthState
}

// Config configures a new Engine instance.
type Config struct {
	RootDir       string
	Store         *store.Store
	Embedder      Embedder
	Reranker      Reranker
	StartAutoSync bool
	// LowConfidenceThreshold sets the reranker score cutoff below which
	// SearchResult.LowConfidence is flagged. Values <= 0 default to 0.25;
	// values > 1 (or NaN) are rejected by New.
	LowConfidenceThreshold float64
	// IgnorePatterns specifies optional path/directory/glob ignore patterns
	// merged with any .velaignore file in RootDir.
	IgnorePatterns []string
}

// Engine owns the live index snapshot and coordinates all read and sync operations.
type Engine struct {
	rootDir                string
	rootReal               string
	rootFS                 *os.Root
	store                  *store.Store
	embedder               Embedder
	reranker               Reranker
	lowConfidenceThreshold float64
	ignorePatterns         []string

	snap atomic.Pointer[engineSnapshot]

	// vecCache is read and replaced exclusively by New and the single-writer sync loop.
	vecCache map[string][]float32

	syncMu  sync.Mutex
	closing bool
	running *syncBatch
	pending *syncBatch
	syncWG  sync.WaitGroup

	lastSyncErrMu sync.RWMutex
	lastSyncErr   error

	runCtx    context.Context
	runCancel context.CancelFunc
	bgWG      sync.WaitGroup
	closeOnce sync.Once
}

// New validates cfg, opens a root-confined handle on the resolved vault root,
// loads existing index state from Store into an initial immutable Snapshot
// (verifying VaultRoot identity binding), and optionally kicks off an
// asynchronous incremental Sync.
func New(ctx context.Context, cfg Config) (*Engine, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	// Input validation.
	rootTrim := strings.TrimSpace(cfg.RootDir)
	if rootTrim == "" {
		return nil, errors.New("engine: RootDir is required")
	}
	absRoot, err := filepath.Abs(rootTrim)
	if err != nil {
		return nil, fmt.Errorf("engine: resolve RootDir: %w", err)
	}
	absRoot = filepath.Clean(absRoot)
	info, err := os.Stat(absRoot)
	if err != nil {
		return nil, fmt.Errorf("engine: stat RootDir: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("engine: RootDir %q is not a directory", absRoot)
	}
	rootReal, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return nil, fmt.Errorf("engine: eval symlinks for RootDir: %w", err)
	}
	rootReal = filepath.Clean(rootReal)
	if cfg.Store == nil {
		return nil, errors.New("engine: Store is required")
	}
	if math.IsNaN(cfg.LowConfidenceThreshold) || cfg.LowConfidenceThreshold > 1 {
		return nil, fmt.Errorf("engine: LowConfidenceThreshold %v must be <= 1", cfg.LowConfidenceThreshold)
	}
	lowConfThresh := cfg.LowConfidenceThreshold
	if lowConfThresh <= 0 {
		lowConfThresh = defaultLowConfThresh
	}

	if _, err := newIgnoreMatcher(cfg.IgnorePatterns); err != nil {
		return nil, fmt.Errorf("engine: invalid IgnorePatterns: %w", err)
	}

	rootFS, err := os.OpenRoot(rootReal)
	if err != nil {
		return nil, fmt.Errorf("engine: open root %q: %w", rootReal, err)
	}

	runCtx, runCancel := context.WithCancel(context.Background())
	e := &Engine{
		rootDir:                absRoot,
		rootReal:               rootReal,
		rootFS:                 rootFS,
		store:                  cfg.Store,
		embedder:               cfg.Embedder,
		reranker:               cfg.Reranker,
		lowConfidenceThreshold: lowConfThresh,
		ignorePatterns:         append([]string(nil), cfg.IgnorePatterns...),
		runCtx:                 runCtx,
		runCancel:              runCancel,
	}

	snap, vecCache, err := e.loadSnapshotFromStore(ctx)
	if err != nil {
		_ = rootFS.Close()
		runCancel()
		return nil, err
	}
	if metaRoot := snap.Meta().VaultRoot; metaRoot != "" && metaRoot != e.rootReal {
		_ = rootFS.Close()
		runCancel()
		return nil, fmt.Errorf("engine: store vault_root %q does not match root %q", metaRoot, e.rootReal)
	}
	e.vecCache = vecCache
	e.snap.Store(snap)

	if cfg.StartAutoSync {
		e.bgWG.Add(1)
		go func() {
			defer e.bgWG.Done()
			if _, err := e.Sync(e.runCtx); err != nil {
				e.setLastSyncErr(err)
			}
		}()
	}

	return e, nil
}

// Close marks the engine as closing, cancels in-flight sync passes, fails any
// unstarted pending sync waiters with ErrClosed, waits for active sync
// goroutines to exit, and closes the root filesystem handle.
func (e *Engine) Close() error {
	var closeErr error
	e.closeOnce.Do(func() {
		e.syncMu.Lock()
		e.closing = true
		if e.pending != nil {
			pending := e.pending
			e.pending = nil
			pending.err = ErrClosed
			close(pending.done)
		}
		e.syncMu.Unlock()

		e.runCancel()
		e.bgWG.Wait()
		e.syncWG.Wait()

		if e.rootFS != nil {
			closeErr = e.rootFS.Close()
		}
	})
	return closeErr
}

// LastSyncErr returns the error from the most recent failed startup background
// sync, or nil if startup sync succeeded or was not enabled.
func (e *Engine) LastSyncErr() error {
	e.lastSyncErrMu.RLock()
	defer e.lastSyncErrMu.RUnlock()
	return e.lastSyncErr
}

func (e *Engine) setLastSyncErr(err error) {
	e.lastSyncErrMu.Lock()
	e.lastSyncErr = err
	e.lastSyncErrMu.Unlock()
}

// List returns indexed documents matching an optional relative directory prefix
// or exact file path. It reads the current immutable snapshot lock-free.
func (e *Engine) List(ctx context.Context, req model.ListRequest) (model.ListResult, error) {
	if err := ctx.Err(); err != nil {
		return model.ListResult{}, err
	}

	filter := strings.TrimSpace(req.Path)
	if filter != "" && filter != "." {
		norm, err := normalizeRelPath(filter)
		if err != nil {
			return model.ListResult{}, fmt.Errorf("engine: invalid list path: %w", err)
		}
		filter = norm
	}

	snap := e.snap.Load()
	docs := snap.ListDocuments(filter)

	items := make([]model.ListItem, 0, len(docs))
	for _, doc := range docs {
		items = append(items, model.ListItem{
			Path:          doc.Path,
			Title:         doc.Title,
			Summary:       doc.Summary,
			MtimeUnixNano: doc.MtimeUnixNano,
			Size:          doc.Size,
			Frontmatter:   doc.Frontmatter,
		})
	}

	return model.ListResult{
		Root:  e.rootDir,
		Count: len(items),
		Items: items,
	}, nil
}

// Get reads a Markdown file live from disk, slices an optional 1-based inclusive
// line range, checks its SHA-256 hash against the current snapshot for staleness,
// and attaches grouped inlinks and outlinks from the snapshot.
func (e *Engine) Get(ctx context.Context, req model.GetRequest) (model.GetResult, error) {
	if err := ctx.Err(); err != nil {
		return model.GetResult{}, err
	}

	// Input validation.
	relPath, err := normalizeRelPath(req.Path)
	if err != nil {
		return model.GetResult{}, fmt.Errorf("engine: invalid get path: %w", err)
	}
	if !isEligibleMarkdownPath(relPath) {
		return model.GetResult{}, fmt.Errorf("engine: path %q is not an eligible markdown file: %w", req.Path, fs.ErrInvalid)
	}
	matcher, err := e.loadIgnoreMatcher()
	if err != nil {
		return model.GetResult{}, err
	}
	if matcher.MatchFile(relPath) {
		return model.GetResult{}, fmt.Errorf("engine: path %q is ignored: %w", req.Path, fs.ErrInvalid)
	}
	if err := e.verifyNoSymlinkBypass(relPath, matcher); err != nil {
		return model.GetResult{}, err
	}
	if req.StartLine < 0 || req.EndLine < 0 {
		return model.GetResult{}, fmt.Errorf("engine: start_line and end_line must be non-negative: %w", fs.ErrInvalid)
	}
	if req.StartLine > 0 && req.EndLine > 0 && req.StartLine > req.EndLine {
		return model.GetResult{}, fmt.Errorf("engine: start_line (%d) > end_line (%d): %w", req.StartLine, req.EndLine, fs.ErrInvalid)
	}

	raw, err := e.readRegularFile(relPath)
	if err != nil {
		return model.GetResult{}, fmt.Errorf("engine: read %q: %w", relPath, err)
	}

	content, totalLines, startLine, endLine, err := sliceLines(string(raw), req.StartLine, req.EndLine)
	if err != nil {
		return model.GetResult{}, err
	}

	liveHash := model.SHA256Hex(raw)
	snap := e.snap.Load()
	doc, indexed := snap.Document(relPath)
	inlinks, outlinks := snap.LinksFor(relPath)

	res := model.GetResult{
		Path:       relPath,
		Title:      doc.Title,
		Content:    content,
		TotalLines: totalLines,
		StartLine:  startLine,
		EndLine:    endLine,
		Inlinks:    inlinks,
		Outlinks:   outlinks,
	}

	if !indexed {
		res.NotIndexed = true
		res.StaleNotice = "file exists on disk but is not yet indexed; run sync to update the index"
	} else if doc.ContentHash != liveHash {
		res.ModifiedSinceSync = true
		res.StaleNotice = "file has been modified on disk since last sync; index metadata and links may be stale"
	}

	return res, nil
}

// Status reports index scale, active sync state, pending filesystem changes
// computed via lightweight os.Stat walk (no file body reads), and live health
// checks for enabled external inference services.
func (e *Engine) Status(ctx context.Context) (model.StatusResult, error) {
	if err := ctx.Err(); err != nil {
		return model.StatusResult{}, err
	}

	snap := e.snap.Load()
	meta := snap.Meta()

	e.syncMu.Lock()
	syncing := e.running != nil
	e.syncMu.Unlock()

	matcher, err := e.loadIgnoreMatcher()
	if err != nil {
		return model.StatusResult{}, fmt.Errorf("engine: load ignore rules: %w", err)
	}
	diskFiles, err := scanDiskFiles(ctx, e.rootReal, matcher)
	if err != nil {
		return model.StatusResult{}, fmt.Errorf("engine: scan disk for status: %w", err)
	}

	indexedDocs := snap.AllDocuments()
	indexedByPath := make(map[string]model.Document, len(indexedDocs))
	for _, doc := range indexedDocs {
		indexedByPath[doc.Path] = doc
	}

	var pendingAdded, pendingModified, pendingDeleted int
	seen := make(map[string]struct{}, len(diskFiles))
	for _, df := range diskFiles {
		seen[df.relPath] = struct{}{}
		doc, ok := indexedByPath[df.relPath]
		if !ok {
			pendingAdded++
			continue
		}
		if df.mtimeUnixNano != doc.MtimeUnixNano || df.size != doc.Size {
			pendingModified++
		}
	}
	for _, doc := range indexedDocs {
		if _, ok := seen[doc.Path]; !ok {
			pendingDeleted++
		}
	}

	embedHealth, rerankHealth := e.checkInferenceHealth(ctx)

	return model.StatusResult{
		Root:            e.rootDir,
		DocCount:        snap.DocCount(),
		ChunkCount:      snap.ChunkCount(),
		LinkCount:       snap.LinkCount(),
		LastSyncAt:      meta.LastSyncAt,
		Syncing:         syncing,
		Capabilities:    e.capabilities(),
		EmbedderHealth:  embedHealth,
		RerankerHealth:  rerankHealth,
		PendingAdded:    pendingAdded,
		PendingModified: pendingModified,
		PendingDeleted:  pendingDeleted,
	}, nil
}

func (e *Engine) capabilities() model.Capabilities {
	caps := model.Capabilities{
		BM25: true,
	}
	if e.embedder != nil {
		caps.Embedding = true
		caps.EmbedModel = e.embedder.ModelName()
	}
	if e.reranker != nil {
		caps.Rerank = true
		caps.RerankModel = e.reranker.ModelName()
	}
	return caps
}

func (e *Engine) checkInferenceHealth(ctx context.Context) (model.HealthState, model.HealthState) {
	var embedHealth, rerankHealth model.HealthState
	if e.embedder == nil && e.reranker == nil {
		return embedHealth, rerankHealth
	}

	hcCtx, cancel := context.WithTimeout(ctx, healthCheckTimeout)
	defer cancel()

	var wg sync.WaitGroup
	if e.embedder != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			embedHealth = e.embedder.HealthCheck(hcCtx)
		}()
	}
	if e.reranker != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rerankHealth = e.reranker.HealthCheck(hcCtx)
		}()
	}
	wg.Wait()

	return embedHealth, rerankHealth
}

type diskFile struct {
	relPath       string
	mtimeUnixNano int64
	size          int64
}

// readRegularFile safely opens and reads a regular file confined to e.rootFS.
// It verifies the target is a regular file before opening (avoiding FIFO blocks)
// and again on the opened descriptor before reading.
func (e *Engine) readRegularFile(relPath string) ([]byte, error) {
	nativeRel := filepath.FromSlash(relPath)
	st, err := e.rootFS.Stat(nativeRel)
	if err != nil {
		return nil, err
	}
	if st.IsDir() {
		return nil, fmt.Errorf("path %q is a directory: %w", relPath, fs.ErrInvalid)
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("path %q is not a regular file: %w", relPath, fs.ErrInvalid)
	}

	f, err := e.rootFS.Open(nativeRel)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("path %q is not a regular file: %w", relPath, fs.ErrInvalid)
	}
	return io.ReadAll(f)
}

func isExcludedDirName(name string) bool {
	return strings.HasPrefix(name, ".") || name == "node_modules"
}

// verifyNoSymlinkBypass rejects directory symlinks (matching filepath.WalkDir)
// and ensures file symlinks within rootReal also point to an eligible,
// non-ignored Markdown file.
func (e *Engine) verifyNoSymlinkBypass(relSlash string, matcher *ignoreMatcher) error {
	parts := strings.Split(relSlash, "/")
	for i := 1; i < len(parts); i++ {
		dirRel := filepath.FromSlash(strings.Join(parts[:i], "/"))
		info, err := e.rootFS.Lstat(dirRel)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("engine: symlink directory in path %q is not allowed: %w", relSlash, fs.ErrInvalid)
		}
	}
	full := filepath.Join(e.rootReal, filepath.FromSlash(relSlash))
	linfo, err := os.Lstat(full)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	if linfo.Mode()&os.ModeSymlink != 0 {
		resolved, err := filepath.EvalSymlinks(full)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if !isWithinRoot(e.rootReal, resolved) {
			return fmt.Errorf("engine: path %q escapes root: %w", relSlash, fs.ErrInvalid)
		}
		resolvedRel, err := filepath.Rel(e.rootReal, resolved)
		if err != nil {
			return err
		}
		resolvedSlash := filepath.ToSlash(resolvedRel)
		if !isEligibleMarkdownPath(resolvedSlash) || (matcher != nil && matcher.MatchFile(resolvedSlash)) {
			return fmt.Errorf("engine: symlink target of %q is ignored or ineligible: %w", relSlash, fs.ErrInvalid)
		}
	}
	return nil
}

// isEligibleMarkdownPath reports whether a normalized slash-separated relative
// path is a .md file outside excluded hidden directories and node_modules.
func isEligibleMarkdownPath(relSlash string) bool {
	parts := strings.Split(relSlash, "/")
	if len(parts) == 0 {
		return false
	}
	for _, dir := range parts[:len(parts)-1] {
		if isExcludedDirName(dir) {
			return false
		}
	}
	return strings.EqualFold(path.Ext(parts[len(parts)-1]), ".md")
}

// scanDiskFiles walks rootReal for eligible regular .md files using only
// directory entries and os.Stat (never reading file contents). Hidden
// directories, node_modules, non-regular files, and symlinks escaping rootReal
// are skipped. Unexpected I/O or permission errors are returned rather than
// silently treating files as deleted.
func scanDiskFiles(ctx context.Context, rootReal string, matcher *ignoreMatcher) ([]diskFile, error) {
	var files []diskFile
	err := filepath.WalkDir(rootReal, func(p string, d fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			return walkErr
		}
		if p == rootReal {
			if !d.IsDir() {
				return fmt.Errorf("root %q is not a directory", rootReal)
			}
			return nil
		}

		name := d.Name()
		if d.IsDir() {
			if isExcludedDirName(name) {
				return filepath.SkipDir
			}
			relDir, relErr := filepath.Rel(rootReal, p)
			if relErr != nil {
				return relErr
			}
			if matcher != nil && matcher.MatchDir(filepath.ToSlash(relDir)) {
				return filepath.SkipDir
			}
			return nil
		}

		rel, err := filepath.Rel(rootReal, p)
		if err != nil {
			return err
		}
		relSlash := filepath.ToSlash(rel)
		if !isEligibleMarkdownPath(relSlash) || (matcher != nil && matcher.MatchFile(relSlash)) {
			return nil
		}

		var info fs.FileInfo
		if d.Type()&os.ModeSymlink != 0 {
			resolved, err := filepath.EvalSymlinks(p)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					return nil
				}
				return err
			}
			if !isWithinRoot(rootReal, resolved) {
				return nil
			}
			resolvedRel, relErr := filepath.Rel(rootReal, resolved)
			if relErr != nil {
				return relErr
			}
			resolvedSlash := filepath.ToSlash(resolvedRel)
			if !isEligibleMarkdownPath(resolvedSlash) || (matcher != nil && matcher.MatchFile(resolvedSlash)) {
				return nil
			}
			st, err := os.Stat(resolved)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					return nil
				}
				return err
			}
			if !st.Mode().IsRegular() {
				return nil
			}
			info = st
		} else {
			if !d.Type().IsRegular() {
				return nil
			}
			st, err := d.Info()
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					return nil
				}
				return err
			}
			info = st
		}

		files = append(files, diskFile{
			relPath:       relSlash,
			mtimeUnixNano: info.ModTime().UnixNano(),
			size:          info.Size(),
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	return files, nil
}

// normalizeRelPath validates and cleans a caller-supplied relative path,
// rejecting empty, absolute, or root-escaping paths.
func normalizeRelPath(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("path is empty")
	}
	slashed := strings.ReplaceAll(trimmed, "\\", "/")
	if strings.HasPrefix(slashed, "/") || filepath.IsAbs(trimmed) {
		return "", fmt.Errorf("absolute path %q is not allowed", raw)
	}
	// Reject Windows drive-letter style prefixes just in case.
	if len(slashed) >= 2 && slashed[1] == ':' {
		return "", fmt.Errorf("absolute path %q is not allowed", raw)
	}

	cleaned := path.Clean(slashed)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("path %q escapes root directory", raw)
	}
	return cleaned, nil
}

// isWithinRoot reports whether target is equal to or nested inside rootReal.
func isWithinRoot(rootReal, target string) bool {
	rel, err := filepath.Rel(rootReal, filepath.Clean(target))
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// sliceLines slices rawText by 1-based inclusive [reqStart, reqEnd].
// Zero values default to 1 and totalLines respectively.
func sliceLines(rawText string, reqStart, reqEnd int) (content string, totalLines, startLine, endLine int, err error) {
	if rawText == "" {
		return "", 0, 0, 0, nil
	}

	normalized := strings.ReplaceAll(rawText, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	lines := strings.Split(normalized, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	totalLines = len(lines)
	if totalLines == 0 {
		return "", 0, 0, 0, nil
	}

	startLine = reqStart
	if startLine == 0 {
		startLine = 1
	}
	endLine = reqEnd
	if endLine == 0 || endLine > totalLines {
		endLine = totalLines
	}

	if startLine > totalLines {
		return "", totalLines, startLine, endLine, fmt.Errorf("engine: start_line %d exceeds total lines %d", startLine, totalLines)
	}
	if startLine > endLine {
		return "", totalLines, startLine, endLine, fmt.Errorf("engine: start_line %d exceeds end_line %d", startLine, endLine)
	}

	return strings.Join(lines[startLine-1:endLine], "\n"), totalLines, startLine, endLine, nil
}
