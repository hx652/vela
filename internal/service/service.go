// Package service implements Vela's transport-agnostic knowledge base
// indexing, synchronization, search, and document retrieval core.
package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/hx652/vela/internal/bm25"
	"github.com/hx652/vela/internal/httpapi"
	"github.com/hx652/vela/internal/markdown"
	"github.com/hx652/vela/internal/model"
	"github.com/hx652/vela/internal/store"
)

const (
	defaultSnippetRunes = 240
	maxSyncPasses       = 2
)

var _ httpapi.Backend = (*Service)(nil)

type syncBatch struct {
	done    chan struct{}
	ctx     context.Context
	cancel  context.CancelFunc
	waiters int
	res     model.SyncResult
	err     error
}

type indexSnapshot struct {
	idx        *bm25.Index
	hashes     map[string]string
	lastSyncAt string
}

// Service implements httpapi.Backend over a local Markdown directory, a SQLite
// store, and an atomically swapped in-memory BM25 index snapshot.
type Service struct {
	rootDir    string
	store      *store.Store
	opts       markdown.Options
	snapshot   atomic.Pointer[indexSnapshot]
	indexDirty atomic.Bool

	syncMu      sync.Mutex
	syncRunning bool
	nextBatch   *syncBatch

	// Test-only hooks for deterministic concurrency and reload testing.
	beforeCommitHook func()
	afterCommitHook  func()
	testBeforeReload func() error
}

// New constructs a Service rooted at rootDir using st for persistence and opts
// for Markdown parsing and chunking.
//
// Responsibilities & behavior:
//   - Resolves rootDir via filepath.Abs and filepath.EvalSymlinks and verifies
//     that it exists and is a directory.
//   - Loads existing chunks, titles, document hashes, and last_sync_at from st
//     to build the initial atomic BM25 snapshot.
//
// Failure modes:
//   - Returns an error if rootDir is empty, does not exist, or is not a directory.
//   - Returns an error if st is nil or loading initial snapshot data fails.
func New(rootDir string, st *store.Store, opts markdown.Options) (*Service, error) {
	// Input validation
	if strings.TrimSpace(rootDir) == "" {
		return nil, errors.New("service: rootDir must not be empty")
	}
	if st == nil {
		return nil, errors.New("service: store must not be nil")
	}

	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return nil, fmt.Errorf("service: resolve rootDir %q: %w", rootDir, err)
	}
	resolvedRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return nil, fmt.Errorf("service: evaluate symlinks for rootDir %q: %w", rootDir, err)
	}
	info, err := os.Stat(resolvedRoot)
	if err != nil {
		return nil, fmt.Errorf("service: stat rootDir %q: %w", resolvedRoot, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("service: rootDir %q is not a directory", resolvedRoot)
	}

	svc := &Service{
		rootDir: resolvedRoot,
		store:   st,
		opts:    opts,
	}
	snap, err := svc.loadSnapshot(context.Background())
	if err != nil {
		return nil, fmt.Errorf("service: load initial index: %w", err)
	}
	svc.snapshot.Store(snap)
	return svc, nil
}

// Sync incrementally synchronizes Markdown files under the knowledge base root
// into SQLite and atomically swaps the in-memory BM25 index.
//
// Responsibilities & behavior:
//   - Enforces single-writer execution with request coalescing: if a sync pass is
//     already in progress, concurrent callers wait for a follow-up pass that
//     starts after their arrival, coalescing all waiting callers into at most
//     one queued follow-up pass. Waiting respects ctx.Done().
//   - Scans .md files outside SQLite write transactions, ignoring hidden entries
//     (names starting with '.') and symlinks resolving outside rootDir.
//   - Applies optimistic concurrency before DB commit by re-resolving each parsed
//     logical path from rootDir (verifying eligibility, target, and hash) and
//     skipping stale/disappeared/ineligible bundles, running at most one bounded
//     follow-up re-check pass when mid-flight changes occur.
//   - Persists changes via store.ApplySync in one short transaction, then reloads
//     the atomic index snapshot using context.Background() (tracking dirty state
//     for recovery if a reload fails).
func (s *Service) Sync(ctx context.Context) (model.SyncResult, error) {
	if err := ctx.Err(); err != nil {
		return model.SyncResult{}, err
	}

	s.syncMu.Lock()
	if !s.syncRunning {
		s.syncRunning = true
		s.syncMu.Unlock()

		res, err := s.runSyncWithRecheck(ctx)

		s.syncMu.Lock()
		batch := s.nextBatch
		s.nextBatch = nil
		if batch == nil {
			s.syncRunning = false
			s.syncMu.Unlock()
			return res, err
		}
		go s.drainNextBatches(batch)
		s.syncMu.Unlock()
		return res, err
	}

	if s.nextBatch == nil {
		bCtx, bCancel := context.WithCancel(context.Background())
		s.nextBatch = &syncBatch{
			done:   make(chan struct{}),
			ctx:    bCtx,
			cancel: bCancel,
		}
	}
	batch := s.nextBatch
	batch.waiters++
	s.syncMu.Unlock()

	select {
	case <-batch.done:
		return batch.res, batch.err
	case <-ctx.Done():
		s.syncMu.Lock()
		batch.waiters--
		noWaiters := batch.waiters == 0
		if noWaiters && s.nextBatch == batch {
			s.nextBatch = nil
		}
		s.syncMu.Unlock()
		if noWaiters {
			batch.cancel()
		}
		return model.SyncResult{}, ctx.Err()
	}
}

func (s *Service) drainNextBatches(batch *syncBatch) {
	for batch != nil {
		res, err := s.runSyncWithRecheck(batch.ctx)
		batch.cancel()
		batch.res = res
		batch.err = err
		close(batch.done)

		s.syncMu.Lock()
		batch = s.nextBatch
		s.nextBatch = nil
		if batch == nil {
			s.syncRunning = false
			s.syncMu.Unlock()
			return
		}
		s.syncMu.Unlock()
	}
}

func (s *Service) runSyncWithRecheck(ctx context.Context) (model.SyncResult, error) {
	var total model.SyncResult
	committedInRun := make(map[string]struct{})

	for pass := 0; pass < maxSyncPasses; pass++ {
		passRes, needRecheck, committedPaths, unchangedPaths, err := s.executeSyncPass(ctx)
		if err != nil {
			return model.SyncResult{}, err
		}

		total.Added += passRes.Added
		total.Updated += passRes.Updated
		total.Deleted += passRes.Deleted
		total.SyncedAt = passRes.SyncedAt

		unchanged := 0
		for _, p := range unchangedPaths {
			if _, committedEarlier := committedInRun[p]; !committedEarlier {
				unchanged++
			}
		}
		total.Unchanged = unchanged

		for _, p := range committedPaths {
			committedInRun[p] = struct{}{}
		}

		if !needRecheck {
			break
		}
	}

	return total, nil
}

type parsedCandidate struct {
	relPath  string
	fullPath string
	isNew    bool
	bundle   model.DocumentBundle
}

func (s *Service) executeSyncPass(ctx context.Context) (model.SyncResult, bool, []string, []string, error) {
	diskFiles, err := s.scanMarkdownFiles(ctx)
	if err != nil {
		return model.SyncResult{}, false, nil, nil, err
	}

	dbHashes, err := s.store.GetDocumentHashes(ctx)
	if err != nil {
		return model.SyncResult{}, false, nil, nil, err
	}

	var toParse []struct {
		entry diskEntry
		isNew bool
	}
	var candidateDeletes []string
	var unchangedPaths []string

	for relPath, entry := range diskFiles {
		dbHash, exists := dbHashes[relPath]
		if !exists {
			toParse = append(toParse, struct {
				entry diskEntry
				isNew bool
			}{entry: entry, isNew: true})
			continue
		}
		if dbHash != entry.hash {
			toParse = append(toParse, struct {
				entry diskEntry
				isNew bool
			}{entry: entry, isNew: false})
			continue
		}
		unchangedPaths = append(unchangedPaths, relPath)
	}

	for relPath := range dbHashes {
		if _, exists := diskFiles[relPath]; !exists {
			candidateDeletes = append(candidateDeletes, relPath)
		}
	}

	sort.Slice(toParse, func(i, j int) bool {
		return toParse[i].entry.relPath < toParse[j].entry.relPath
	})
	sort.Strings(candidateDeletes)

	candidates := make([]parsedCandidate, 0, len(toParse))
	needRecheck := false

	for _, item := range toParse {
		if err := ctx.Err(); err != nil {
			return model.SyncResult{}, false, nil, nil, err
		}
		raw, err := os.ReadFile(item.entry.fullPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				needRecheck = true
				continue
			}
			return model.SyncResult{}, false, nil, nil, fmt.Errorf("service: read %q: %w", item.entry.relPath, err)
		}
		bundle, err := markdown.Parse(item.entry.relPath, raw, s.opts)
		if err != nil {
			return model.SyncResult{}, false, nil, nil, fmt.Errorf("service: parse %q: %w", item.entry.relPath, err)
		}
		candidates = append(candidates, parsedCandidate{
			relPath:  item.entry.relPath,
			fullPath: item.entry.fullPath,
			isNew:    item.isNew,
			bundle:   bundle,
		})
	}

	if s.beforeCommitHook != nil {
		s.beforeCommitHook()
	}

	// Optimistic concurrency check: re-resolve each candidate from rootDir before committing.
	var root *os.Root
	if len(candidates) > 0 || len(candidateDeletes) > 0 {
		root, err = os.OpenRoot(s.rootDir)
		if err != nil {
			return model.SyncResult{}, false, nil, nil, fmt.Errorf("service: open root %q: %w", s.rootDir, err)
		}
		defer root.Close()
	}

	var upserts []model.DocumentBundle
	var committedPaths []string
	addedCount := 0
	updatedCount := 0

	for _, cand := range candidates {
		if err := ctx.Err(); err != nil {
			return model.SyncResult{}, false, nil, nil, err
		}
		resolved, currentHash, eligible, err := s.checkEligibleMarkdownFile(root, cand.relPath, true)
		if err != nil {
			return model.SyncResult{}, false, nil, nil, fmt.Errorf("service: verify %q: %w", cand.relPath, err)
		}
		if !eligible || resolved != cand.fullPath || currentHash != cand.bundle.Document.ContentHash {
			needRecheck = true
			continue
		}
		upserts = append(upserts, cand.bundle)
		committedPaths = append(committedPaths, cand.relPath)
		if cand.isNew {
			addedCount++
		} else {
			updatedCount++
		}
	}

	var deletes []string
	for _, relPath := range candidateDeletes {
		if err := ctx.Err(); err != nil {
			return model.SyncResult{}, false, nil, nil, err
		}
		_, _, eligible, err := s.checkEligibleMarkdownFile(root, relPath, false)
		if err != nil {
			return model.SyncResult{}, false, nil, nil, fmt.Errorf("service: check deleted %q: %w", relPath, err)
		}
		if eligible {
			// File reappeared as an eligible Markdown note mid-flight; skip deletion and re-check.
			needRecheck = true
			continue
		}
		deletes = append(deletes, relPath)
	}

	syncedAt := time.Now().UTC()
	if err := s.store.ApplySync(ctx, upserts, deletes, syncedAt); err != nil {
		return model.SyncResult{}, false, nil, nil, err
	}
	if s.afterCommitHook != nil {
		s.afterCommitHook()
	}

	if err := s.reloadSnapshot(len(upserts) > 0 || len(deletes) > 0, syncedAt); err != nil {
		return model.SyncResult{}, false, nil, nil, err
	}

	return model.SyncResult{
		Added:     addedCount,
		Updated:   updatedCount,
		Deleted:   len(deletes),
		Unchanged: len(unchangedPaths),
		SyncedAt:  syncedAt,
	}, needRecheck, committedPaths, unchangedPaths, nil
}

func (s *Service) reloadSnapshot(changed bool, syncedAt time.Time) error {
	if !changed && !s.indexDirty.Load() {
		if prev := s.snapshot.Load(); prev != nil {
			s.snapshot.Store(&indexSnapshot{
				idx:        prev.idx,
				hashes:     prev.hashes,
				lastSyncAt: syncedAt.UTC().Format(time.RFC3339),
			})
			return nil
		}
	}

	snap, err := s.loadSnapshot(context.Background())
	if err != nil {
		s.indexDirty.Store(true)
		return err
	}
	s.snapshot.Store(snap)
	s.indexDirty.Store(false)
	return nil
}

func (s *Service) loadSnapshot(ctx context.Context) (*indexSnapshot, error) {
	if s.testBeforeReload != nil {
		if err := s.testBeforeReload(); err != nil {
			return nil, err
		}
	}
	chunks, titles, err := s.store.LoadAllChunksAndTitles(ctx)
	if err != nil {
		return nil, err
	}
	hashes, err := s.store.GetDocumentHashes(ctx)
	if err != nil {
		return nil, err
	}
	_, _, lastSyncAt, err := s.store.GetStats(ctx)
	if err != nil {
		return nil, err
	}
	return &indexSnapshot{
		idx:        bm25.Build(chunks, titles),
		hashes:     hashes,
		lastSyncAt: lastSyncAt,
	}, nil
}

// Status returns current index statistics, enabled capabilities, and real-time
// pending filesystem changes relative to the SQLite index.
func (s *Service) Status(ctx context.Context) (model.StatusResponse, error) {
	dbHashes, err := s.store.GetDocumentHashes(ctx)
	if err != nil {
		return model.StatusResponse{}, err
	}
	pending, err := s.computePendingAgainstHashes(ctx, dbHashes)
	if err != nil {
		return model.StatusResponse{}, err
	}
	docCount, chunkCount, lastSyncAt, err := s.store.GetStats(ctx)
	if err != nil {
		return model.StatusResponse{}, err
	}

	return model.StatusResponse{
		Root:       s.rootDir,
		DocCount:   docCount,
		ChunkCount: chunkCount,
		LastSyncAt: lastSyncAt,
		Capabilities: model.Capabilities{
			BM25:      true,
			Embedding: false,
			Rerank:    false,
		},
		Pending: pending,
	}, nil
}

// List returns indexed document metadata and link relations, optionally filtered
// by a path prefix.
func (s *Service) List(ctx context.Context, filter string) (model.ListResponse, error) {
	items, err := s.store.ListDocuments(ctx, filter)
	if err != nil {
		return model.ListResponse{}, err
	}
	if items == nil {
		items = []model.ListItem{}
	}
	return model.ListResponse{Items: items}, nil
}

// Search executes a BM25 search over the current atomic in-memory index
// snapshot and attaches sync coverage metadata from the same generation.
//
// Failure modes:
//   - Returns an error wrapping httpapi.ErrInvalidInput if both req.Question
//     and all req.Keywords are empty/whitespace, or if req.Limit < 0.
func (s *Service) Search(ctx context.Context, req model.SearchRequest) (model.SearchResponse, error) {
	// Input validation
	if req.Limit < 0 {
		return model.SearchResponse{}, fmt.Errorf("%w: limit must be >= 0", httpapi.ErrInvalidInput)
	}
	if !hasSearchQuery(req) {
		return model.SearchResponse{}, fmt.Errorf("%w: question or keywords must be provided", httpapi.ErrInvalidInput)
	}

	snap := s.snapshot.Load()
	bm25Res := snap.idx.Search(req.Question, req.Keywords, req.Limit)

	hits := make([]model.SearchHit, 0, len(bm25Res.Hits))
	for _, hit := range bm25Res.Hits {
		hits = append(hits, model.SearchHit{
			Path:        hit.Chunk.DocPath,
			Title:       hit.Title,
			HeadingPath: hit.Chunk.HeadingPath,
			StartLine:   hit.Chunk.StartLine,
			EndLine:     hit.Chunk.EndLine,
			Snippet:     bm25.BuildSnippet(hit.Chunk.Content, hit.MatchedTerms, defaultSnippetRunes),
			Score:       hit.Score,
		})
	}

	pending, err := s.computePendingAgainstHashes(ctx, snap.hashes)
	if err != nil {
		return model.SearchResponse{}, err
	}

	return model.SearchResponse{
		Hits:              hits,
		LowConfidence:     bm25Res.LowConfidence,
		LowConfidenceHint: bm25Res.LowConfidenceHint,
		SyncCoverage: model.SyncCoverage{
			LastSyncAt: snap.lastSyncAt,
			Pending:    pending,
		},
	}, nil
}

// Get reads raw lines [startLine, endLine] (1-based inclusive) directly from a
// file inside the knowledge base root via os.OpenRoot and checks whether the
// file is stale relative to the SQLite index.
//
// Responsibilities & behavior:
//   - Rejects empty paths, absolute paths, backslashes, ".." traversal,
//     non-regular files or directories, and symlinks resolving outside rootDir
//     with httpapi.ErrInvalidInput.
//   - Returns httpapi.ErrNotFound if the target file does not exist.
//   - Normalizes \r\n to \n; defaults startLine <= 0 to 1 and endLine <= 0 to
//     totalLines, clamping endLine to totalLines.
//   - Marks Stale=true when the file is absent from the index or its current
//     SHA-256 differs from the indexed content hash.
func (s *Service) Get(ctx context.Context, relPath string, startLine, endLine int) (model.GetResult, error) {
	// Input validation
	cleanRel, err := validateCleanRelPath(relPath)
	if err != nil {
		return model.GetResult{}, err
	}

	root, err := os.OpenRoot(s.rootDir)
	if err != nil {
		return model.GetResult{}, fmt.Errorf("service: open root %q: %w", s.rootDir, err)
	}
	defer root.Close()

	f, err := root.Open(cleanRel)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return model.GetResult{}, fmt.Errorf("%w: %s", httpapi.ErrNotFound, cleanRel)
		}
		if isRootInvalidPathError(err) {
			return model.GetResult{}, fmt.Errorf("%w: %v", httpapi.ErrInvalidInput, err)
		}
		return model.GetResult{}, fmt.Errorf("service: open %q: %w", cleanRel, err)
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return model.GetResult{}, fmt.Errorf("service: stat %q: %w", cleanRel, err)
	}
	if !info.Mode().IsRegular() {
		return model.GetResult{}, fmt.Errorf("%w: path is not a regular file", httpapi.ErrInvalidInput)
	}

	raw, err := io.ReadAll(f)
	if err != nil {
		return model.GetResult{}, fmt.Errorf("service: read %q: %w", cleanRel, err)
	}

	currentHash := sha256Hex(raw)
	lines := splitLines(raw)
	totalLines := len(lines)

	var content string
	if totalLines == 0 {
		if startLine > 1 || (endLine > 0 && startLine > endLine) {
			return model.GetResult{}, fmt.Errorf("%w: invalid line range [%d, %d] for empty file", httpapi.ErrInvalidInput, startLine, endLine)
		}
		startLine = 0
		endLine = 0
	} else {
		if startLine <= 0 {
			startLine = 1
		}
		if endLine <= 0 {
			endLine = totalLines
		}
		if endLine > totalLines {
			endLine = totalLines
		}
		if startLine > totalLines || endLine < startLine {
			return model.GetResult{}, fmt.Errorf("%w: invalid line range [%d, %d] for %d-line file", httpapi.ErrInvalidInput, startLine, endLine, totalLines)
		}
		content = strings.Join(lines[startLine-1:endLine], "\n")
	}

	dbHash, found, err := s.store.GetDocumentHash(ctx, cleanRel)
	if err != nil {
		return model.GetResult{}, err
	}

	return model.GetResult{
		Path:       cleanRel,
		StartLine:  startLine,
		EndLine:    endLine,
		TotalLines: totalLines,
		Content:    content,
		Stale:      !found || dbHash != currentHash,
	}, nil
}

func validateCleanRelPath(relPath string) (string, error) {
	trimmed := strings.TrimSpace(relPath)
	if trimmed == "" {
		return "", fmt.Errorf("%w: path must not be empty", httpapi.ErrInvalidInput)
	}
	if strings.Contains(trimmed, "\\") {
		return "", fmt.Errorf("%w: backslashes are not allowed", httpapi.ErrInvalidInput)
	}
	if filepath.IsAbs(trimmed) || strings.HasPrefix(trimmed, "/") || filepath.VolumeName(trimmed) != "" {
		return "", fmt.Errorf("%w: path must be relative", httpapi.ErrInvalidInput)
	}
	for _, seg := range strings.Split(trimmed, "/") {
		if seg == ".." {
			return "", fmt.Errorf("%w: path traversal is not allowed", httpapi.ErrInvalidInput)
		}
	}
	cleanRel := path.Clean(trimmed)
	if cleanRel == "." || cleanRel == ".." || strings.HasPrefix(cleanRel, "../") || strings.HasPrefix(cleanRel, "/") {
		return "", fmt.Errorf("%w: invalid relative path", httpapi.ErrInvalidInput)
	}
	return cleanRel, nil
}

func (s *Service) checkEligibleMarkdownFile(root *os.Root, relPath string, computeHash bool) (string, string, bool, error) {
	cleanRel, err := validateCleanRelPath(relPath)
	if err != nil {
		return "", "", false, nil
	}
	if !strings.EqualFold(path.Ext(cleanRel), ".md") {
		return "", "", false, nil
	}
	segs := strings.Split(cleanRel, "/")
	for _, seg := range segs {
		if strings.HasPrefix(seg, ".") {
			return "", "", false, nil
		}
	}
	// Match WalkDir traversal rules: intermediate directories must be real directories, not symlinks.
	for i := 0; i < len(segs)-1; i++ {
		dirRel := strings.Join(segs[:i+1], "/")
		dinfo, err := root.Lstat(dirRel)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) || isRootInvalidPathError(err) {
				return "", "", false, nil
			}
			return "", "", false, err
		}
		if dinfo.Mode()&fs.ModeSymlink != 0 || !dinfo.IsDir() {
			return "", "", false, nil
		}
	}

	linfo, err := root.Lstat(cleanRel)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || isRootInvalidPathError(err) {
			return "", "", false, nil
		}
		return "", "", false, err
	}

	joined := filepath.Join(s.rootDir, filepath.FromSlash(cleanRel))
	resolved := joined
	openTarget := cleanRel
	if linfo.Mode()&fs.ModeSymlink != 0 {
		r, err := filepath.EvalSymlinks(joined)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) || isRootInvalidPathError(err) {
				return "", "", false, nil
			}
			return "", "", false, err
		}
		if !isPathWithinRoot(s.rootDir, r) || r == s.rootDir || hasHiddenRelSegment(s.rootDir, r) {
			return "", "", false, nil
		}
		relTarget, err := filepath.Rel(s.rootDir, r)
		if err != nil {
			return "", "", false, nil
		}
		resolved = r
		openTarget = filepath.ToSlash(relTarget)
	} else if !linfo.Mode().IsRegular() {
		return "", "", false, nil
	}

	f, err := root.Open(openTarget)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || isRootInvalidPathError(err) {
			return "", "", false, nil
		}
		return "", "", false, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return "", "", false, err
	}
	if !info.Mode().IsRegular() {
		return "", "", false, nil
	}

	var hash string
	if computeHash {
		hash, err = hashReader(f)
		if err != nil {
			return "", "", false, err
		}
	}
	return resolved, hash, true, nil
}

func isRootInvalidPathError(err error) bool {
	if errors.Is(err, os.ErrInvalid) || errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENOTDIR) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "escapes") ||
		strings.Contains(msg, "too many symlinks") ||
		strings.Contains(msg, "not a directory")
}

type diskEntry struct {
	relPath  string
	fullPath string
	hash     string
}

func (s *Service) scanMarkdownFiles(ctx context.Context) (map[string]diskEntry, error) {
	files := make(map[string]diskEntry)

	err := filepath.WalkDir(s.rootDir, func(p string, d fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			if p == s.rootDir {
				return walkErr
			}
			if errors.Is(walkErr, os.ErrNotExist) {
				return nil
			}
			return walkErr
		}

		name := d.Name()
		if p != s.rootDir && strings.HasPrefix(name, ".") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}

		if d.IsDir() {
			return nil
		}

		resolved := p
		if d.Type()&fs.ModeSymlink != 0 {
			r, err := filepath.EvalSymlinks(p)
			if err != nil {
				return nil
			}
			if !isPathWithinRoot(s.rootDir, r) || r == s.rootDir || hasHiddenRelSegment(s.rootDir, r) {
				return nil
			}
			info, err := os.Stat(r)
			if err != nil || !info.Mode().IsRegular() {
				return nil
			}
			resolved = r
		} else if !d.Type().IsRegular() {
			return nil
		}

		if !strings.EqualFold(filepath.Ext(name), ".md") {
			return nil
		}

		relOS, err := filepath.Rel(s.rootDir, p)
		if err != nil {
			return err
		}
		relSlash := filepath.ToSlash(relOS)

		hash, err := hashFile(resolved)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return fmt.Errorf("service: hash %q: %w", relSlash, err)
		}

		files[relSlash] = diskEntry{
			relPath:  relSlash,
			fullPath: resolved,
			hash:     hash,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	return files, nil
}

func (s *Service) computePendingAgainstHashes(ctx context.Context, knownHashes map[string]string) (model.PendingChanges, error) {
	diskFiles, err := s.scanMarkdownFiles(ctx)
	if err != nil {
		return model.PendingChanges{}, err
	}

	var pending model.PendingChanges
	for relPath, entry := range diskFiles {
		knownHash, exists := knownHashes[relPath]
		if !exists {
			pending.Added++
		} else if knownHash != entry.hash {
			pending.Modified++
		}
	}
	for relPath := range knownHashes {
		if _, exists := diskFiles[relPath]; !exists {
			pending.Deleted++
		}
	}
	pending.Stale = pending.Added > 0 || pending.Modified > 0 || pending.Deleted > 0
	return pending, nil
}

func isPathWithinRoot(rootDir, target string) bool {
	rel, err := filepath.Rel(rootDir, target)
	if err != nil {
		return false
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return false
	}
	return true
}

func hasHiddenRelSegment(rootDir, target string) bool {
	rel, err := filepath.Rel(rootDir, target)
	if err != nil {
		return true
	}
	for _, seg := range strings.Split(filepath.ToSlash(rel), "/") {
		if strings.HasPrefix(seg, ".") {
			return true
		}
	}
	return false
}

func hasSearchQuery(req model.SearchRequest) bool {
	if strings.TrimSpace(req.Question) != "" {
		return true
	}
	for _, kw := range req.Keywords {
		if strings.TrimSpace(kw) != "" {
			return true
		}
	}
	return false
}

func splitLines(raw []byte) []string {
	if len(raw) == 0 {
		return nil
	}
	s := strings.ReplaceAll(string(raw), "\r\n", "\n")
	s = strings.TrimPrefix(s, "\uFEFF")
	s = strings.TrimSuffix(s, "\n")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

func hashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()

	return hashReader(f)
}

func hashReader(r io.Reader) (string, error) {
	h := sha256.New()
	if _, err := io.Copy(h, r); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
