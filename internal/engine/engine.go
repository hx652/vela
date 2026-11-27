// Package engine orchestrates vela's core operations: lock-free reads (List,
// Search, Get, Status) over an atomically swapped immutable index.Snapshot, and
// single-writer coalescing Sync with strict linearizability and fail-fast
// external inference semantics.
package engine

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hx652/vela/internal/index"
	"github.com/hx652/vela/internal/model"
	"github.com/hx652/vela/internal/store"
)

const healthCheckTimeout = 500 * time.Millisecond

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
}

// Engine owns the live index snapshot and coordinates all read and sync operations.
type Engine struct {
	rootDir  string
	rootReal string
	store    *store.Store
	embedder Embedder
	reranker Reranker

	snap atomic.Pointer[index.Snapshot]

	// vecCache is read and replaced exclusively by New and the single-writer sync loop.
	vecCache map[string][]float32

	syncMu  sync.Mutex
	running *syncBatch
	pending *syncBatch
	syncWG  sync.WaitGroup

	bgCtx     context.Context
	bgCancel  context.CancelFunc
	bgWG      sync.WaitGroup
	closeOnce sync.Once
}

// New validates cfg, loads existing index state from Store into an initial
// immutable Snapshot, and optionally kicks off an asynchronous incremental Sync.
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
	if cfg.Store == nil {
		return nil, errors.New("engine: Store is required")
	}

	bgCtx, bgCancel := context.WithCancel(context.Background())
	e := &Engine{
		rootDir:  absRoot,
		rootReal: filepath.Clean(rootReal),
		store:    cfg.Store,
		embedder: cfg.Embedder,
		reranker: cfg.Reranker,
		bgCtx:    bgCtx,
		bgCancel: bgCancel,
	}

	snap, vecCache, err := e.loadSnapshotFromStore(ctx)
	if err != nil {
		bgCancel()
		return nil, err
	}
	e.vecCache = vecCache
	e.snap.Store(snap)

	if cfg.StartAutoSync {
		e.bgWG.Add(1)
		go func() {
			defer e.bgWG.Done()
			_, _ = e.Sync(e.bgCtx)
		}()
	}

	return e, nil
}

// Close cancels the background sync context and waits for any in-flight
// background sync goroutines to finish cleanly.
func (e *Engine) Close() error {
	e.closeOnce.Do(func() {
		e.bgCancel()
		e.bgWG.Wait()
		e.syncWG.Wait()
	})
	return nil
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
	if req.StartLine < 0 || req.EndLine < 0 {
		return model.GetResult{}, errors.New("engine: start_line and end_line must be non-negative")
	}
	if req.StartLine > 0 && req.EndLine > 0 && req.StartLine > req.EndLine {
		return model.GetResult{}, fmt.Errorf("engine: start_line (%d) > end_line (%d)", req.StartLine, req.EndLine)
	}

	absPath := filepath.Join(e.rootDir, filepath.FromSlash(relPath))
	resolved, err := filepath.EvalSymlinks(absPath)
	if err != nil {
		return model.GetResult{}, fmt.Errorf("engine: resolve %q: %w", relPath, err)
	}
	if !isWithinRoot(e.rootReal, resolved) {
		return model.GetResult{}, fmt.Errorf("engine: path %q escapes root directory", req.Path)
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return model.GetResult{}, fmt.Errorf("engine: stat %q: %w", relPath, err)
	}
	if info.IsDir() {
		return model.GetResult{}, fmt.Errorf("engine: path %q is a directory", relPath)
	}

	raw, err := os.ReadFile(resolved)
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

	diskFiles, err := scanDiskFiles(ctx, e.rootDir, e.rootReal)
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
	absPath       string
	mtimeUnixNano int64
	size          int64
}

// scanDiskFiles walks rootDir for .md files using only directory entries and
// os.Stat (never reading file contents). Hidden directories, node_modules, and
// symlinks escaping rootReal are skipped.
func scanDiskFiles(ctx context.Context, rootDir, rootReal string) ([]diskFile, error) {
	var files []diskFile
	err := filepath.WalkDir(rootDir, func(p string, d fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			return walkErr
		}
		if p == rootDir {
			return nil
		}

		name := d.Name()
		if d.IsDir() {
			if strings.HasPrefix(name, ".") || name == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}

		if !strings.EqualFold(filepath.Ext(name), ".md") {
			return nil
		}

		var info fs.FileInfo
		if d.Type()&os.ModeSymlink != 0 {
			resolved, err := filepath.EvalSymlinks(p)
			if err != nil {
				return nil
			}
			if !isWithinRoot(rootReal, resolved) {
				return nil
			}
			st, err := os.Stat(resolved)
			if err != nil || st.IsDir() {
				return nil
			}
			info = st
		} else {
			if !d.Type().IsRegular() {
				return nil
			}
			st, err := d.Info()
			if err != nil {
				if os.IsNotExist(err) {
					return nil
				}
				return err
			}
			info = st
		}

		rel, err := filepath.Rel(rootDir, p)
		if err != nil {
			return err
		}
		relSlash := filepath.ToSlash(rel)
		files = append(files, diskFile{
			relPath:       relSlash,
			absPath:       p,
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

	lines := strings.Split(rawText, "\n")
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
