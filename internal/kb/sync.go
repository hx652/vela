package kb

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/hx652/vela/internal/markdown"
	"github.com/hx652/vela/internal/retrieval"
	"github.com/hx652/vela/internal/scope"
)

type scannedDiskFile struct {
	rel       string
	absPath   string
	mtimeNano int64
	size      int64
}

type syncCandidate struct {
	doc   syncDocUpsert
	isNew bool
}

func (k *KB) acquireSync(ctx context.Context) error {
	select {
	case <-k.closeCh:
		return ErrClosed
	default:
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	select {
	case k.syncCh <- struct{}{}:
		return nil
	case <-k.closeCh:
		return ErrClosed
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (k *KB) releaseSync() {
	<-k.syncCh
}

// syncCanceledErr prefers caller context errors, then ErrClosed if Close
// triggered cancellation of syncCtx.
func (k *KB) syncCanceledErr(callerCtx, syncCtx context.Context) error {
	if err := callerCtx.Err(); err != nil {
		return err
	}
	select {
	case <-k.closeCh:
		return ErrClosed
	default:
	}
	if err := syncCtx.Err(); err != nil {
		return err
	}
	return ErrClosed
}

func (k *KB) sync(ctx context.Context, opts SyncOptions) (SyncResult, error) {
	// Input validation.
	if ctx == nil {
		return SyncResult{}, fmt.Errorf("%w: nil context", ErrInvalidArgument)
	}
	if err := k.beginOp(); err != nil {
		return SyncResult{}, err
	}
	defer k.endOp()

	start := time.Now()

	// Single-writer, strictly no-piggyback serialization.
	if err := k.acquireSync(ctx); err != nil {
		return SyncResult{}, err
	}
	defer k.releaseSync()

	// Admission: snapshot (cfg, scopeGen) and register activeSyncCancel under
	// mu.RLock so Close cannot miss cancelling this in-flight sync.
	// Lock order: syncCh -> mu -> syncCancelMu.
	syncCtx, cancelSync := context.WithCancel(ctx)
	k.mu.RLock()
	if k.closed {
		k.mu.RUnlock()
		cancelSync()
		return SyncResult{}, ErrClosed
	}
	cfg := cloneKBConfig(k.cfg)
	admittedScopeGen := k.scopeGen
	k.syncCancelMu.Lock()
	k.activeSyncCancel = cancelSync
	k.syncCancelMu.Unlock()
	k.mu.RUnlock()
	defer func() {
		k.syncCancelMu.Lock()
		k.activeSyncCancel = nil
		k.syncCancelMu.Unlock()
		cancelSync()
	}()

	cls, err := scope.LoadClassifier(cfg.Path, cfg.MetaFiles)
	if err != nil {
		return SyncResult{}, wrapScopeErr(err)
	}

	base, err := k.store.loadSyncBaseline(syncCtx)
	if err != nil {
		if syncCtx.Err() != nil {
			return SyncResult{}, k.syncCanceledErr(ctx, syncCtx)
		}
		return SyncResult{}, err
	}

	embedEnabled := k.embedder.Enabled()
	embedFP := ""
	if embedEnabled {
		embedFP = k.embedder.Fingerprint()
	}

	// Determine whether a full vector-space replacement is required.
	vectorSpaceMismatch := embedEnabled && base.chunkCount > 0 &&
		(base.vectorDim <= 0 || base.missingVectorCount > 0 || base.embedFingerprint != embedFP)
	fpChanged := embedEnabled && base.embedFingerprint != "" && base.embedFingerprint != embedFP
	forceReparse := opts.Full || vectorSpaceMismatch || fpChanged
	fullReembed := forceReparse && embedEnabled
	mustStayAtomic := vectorSpaceMismatch || fpChanged

	// Walk KB content scope on disk.
	diskFiles, err := walkContentFiles(syncCtx, cls)
	if err != nil {
		if syncCtx.Err() != nil {
			return SyncResult{}, k.syncCanceledErr(ctx, syncCtx)
		}
		return SyncResult{}, err
	}

	// Classify deleted, added, modified, touch-only, and unchanged files.
	deletedSet := make(map[string]struct{})
	for rel := range base.docs {
		if _, ok := diskFiles[rel]; !ok {
			deletedSet[rel] = struct{}{}
		}
	}

	relPaths := make([]string, 0, len(diskFiles))
	for rel := range diskFiles {
		relPaths = append(relPaths, rel)
	}
	slices.Sort(relPaths)

	var (
		touches        []syncTouch
		candidates     []syncCandidate
		unchangedCount int
	)

	for _, rel := range relPaths {
		if syncCtx.Err() != nil {
			return SyncResult{}, k.syncCanceledErr(ctx, syncCtx)
		}
		df := diskFiles[rel]
		prev, exists := base.docs[rel]

		if !forceReparse && exists && df.mtimeNano == prev.mtimeNano && df.size == prev.size {
			unchangedCount++
			continue
		}

		data, rerr := readRegularFile(df.absPath)
		if rerr != nil {
			if errors.Is(rerr, fs.ErrNotExist) {
				if exists {
					deletedSet[rel] = struct{}{}
				}
				continue
			}
			err := fmt.Errorf("kb: read %q: %w", rel, rerr)
			if mustStayAtomic {
				return SyncResult{}, fmt.Errorf("%w: %w", ErrSyncIncomplete, err)
			}
			return SyncResult{}, err
		}

		hash := contentHash(data)
		if !forceReparse && exists && hash == prev.contentHash {
			touches = append(touches, syncTouch{
				path:      rel,
				mtimeNano: df.mtimeNano,
				size:      df.size,
			})
			continue
		}

		doc := parseSyncDoc(rel, data, hash, df.mtimeNano, df.size)
		candidates = append(candidates, syncCandidate{
			doc:   doc,
			isNew: !exists,
		})
	}

	deletes := make([]string, 0, len(deletedSet))
	for rel := range deletedSet {
		deletes = append(deletes, rel)
	}
	slices.Sort(deletes)

	// Out-of-transaction incremental vector reuse and batch embedding.
	var (
		vecByHash       map[string][]float32
		reusedHashSet   map[string]struct{}
		embeddedHashSet map[string]struct{}
		newVectorDim    int
	)

	if embedEnabled && len(candidates) > 0 {
		vecByHash = make(map[string][]float32)
		reusedHashSet = make(map[string]struct{})
		embeddedHashSet = make(map[string]struct{})

		allHashes := collectUniqueChunkHashes(candidates)

		// Reuse existing vectors only when staying in the exact same vector space.
		if !fullReembed && base.embedFingerprint == embedFP && base.vectorDim > 0 && len(allHashes) > 0 {
			reused, err := k.store.lookupVectorsByHash(syncCtx, allHashes)
			if err != nil {
				if syncCtx.Err() != nil {
					return SyncResult{}, k.syncCanceledErr(ctx, syncCtx)
				}
				return SyncResult{}, err
			}
			for h, vec := range reused {
				if len(vec) == base.vectorDim {
					vecByHash[h] = vec
					reusedHashSet[h] = struct{}{}
				}
			}
		}

		// Gather unique chunk texts missing vectors in deterministic order.
		var missingHashes []string
		var missingTexts []string
		seenMissing := make(map[string]struct{})
		for _, cand := range candidates {
			for _, ch := range cand.doc.chunks {
				if _, have := vecByHash[ch.contentHash]; have {
					continue
				}
				if _, queued := seenMissing[ch.contentHash]; queued {
					continue
				}
				seenMissing[ch.contentHash] = struct{}{}
				missingHashes = append(missingHashes, ch.contentHash)
				missingTexts = append(missingTexts, ch.text)
			}
		}

		if len(missingTexts) > 0 {
			embedded, err := k.embedder.EmbedBatch(syncCtx, missingTexts)
			if err != nil {
				if syncCtx.Err() != nil {
					return SyncResult{}, k.syncCanceledErr(ctx, syncCtx)
				}
				if mustStayAtomic {
					return SyncResult{}, fmt.Errorf("%w: %w", ErrSyncIncomplete, err)
				}
				return SyncResult{}, err
			}
			if len(embedded) != len(missingTexts) {
				err := fmt.Errorf("kb: embedder returned %d vectors for %d texts", len(embedded), len(missingTexts))
				if mustStayAtomic {
					return SyncResult{}, fmt.Errorf("%w: %w", ErrSyncIncomplete, err)
				}
				return SyncResult{}, err
			}

			expectedDim := 0
			if !fullReembed && base.chunkCount > 0 && base.vectorDim > 0 {
				expectedDim = base.vectorDim
			} else {
				expectedDim = len(embedded[0])
			}
			if expectedDim <= 0 {
				err := fmt.Errorf("kb: embedder returned empty vector")
				if mustStayAtomic {
					return SyncResult{}, fmt.Errorf("%w: %w", ErrSyncIncomplete, err)
				}
				return SyncResult{}, err
			}

			for i, vec := range embedded {
				if len(vec) != expectedDim {
					err := fmt.Errorf("kb: vector dimension mismatch (got %d, expected %d)", len(vec), expectedDim)
					return SyncResult{}, fmt.Errorf("%w: %w", ErrSyncIncomplete, err)
				}
				h := missingHashes[i]
				vecByHash[h] = vec
				embeddedHashSet[h] = struct{}{}
			}
			newVectorDim = expectedDim
		} else if !fullReembed && base.vectorDim > 0 {
			newVectorDim = base.vectorDim
		}

		for i := range candidates {
			for j := range candidates[i].doc.chunks {
				h := candidates[i].doc.chunks[j].contentHash
				candidates[i].doc.chunks[j].vector = vecByHash[h]
			}
		}
	}

	// Optimistic re-verification before committing: reload live .velaignore and
	// re-stat/re-hash modified/added files so mid-sync edits are never committed
	// with stale parsed content or vectors.
	liveCls, err := scope.LoadClassifier(cfg.Path, cfg.MetaFiles)
	if err != nil {
		if mustStayAtomic {
			return SyncResult{}, fmt.Errorf("%w: %w", ErrSyncIncomplete, wrapScopeErr(err))
		}
		return SyncResult{}, wrapScopeErr(err)
	}
	if syncCtx.Err() != nil {
		return SyncResult{}, k.syncCanceledErr(ctx, syncCtx)
	}

	var (
		finalUpserts      []syncDocUpsert
		addedCount        int
		updatedCount      int
		skippedCount      int
		reusedVectors     int
		embeddedUsedSet   = make(map[string]struct{})
		hasUpsertedChunks bool
	)

	for _, cand := range candidates {
		updatedTouch, ok := verifyCandidateLive(liveCls, &cand.doc)
		if !ok {
			skippedCount++
			k.logger.Debug("kb sync skipped file modified mid-sync", "kb", cfg.Name, "path", cand.doc.path)
			continue
		}
		if updatedTouch != nil {
			cand.doc.mtimeNano = updatedTouch.mtimeNano
			cand.doc.size = updatedTouch.size
		}
		if len(cand.doc.chunks) > 0 {
			hasUpsertedChunks = true
		}
		if embedEnabled {
			for _, ch := range cand.doc.chunks {
				if _, ok := reusedHashSet[ch.contentHash]; ok {
					reusedVectors++
				} else if _, ok := embeddedHashSet[ch.contentHash]; ok {
					embeddedUsedSet[ch.contentHash] = struct{}{}
				}
			}
		}
		finalUpserts = append(finalUpserts, cand.doc)
		if cand.isNew {
			addedCount++
		} else {
			updatedCount++
		}
	}

	// Hard fullReembed invariant: never commit a mixed vector space or advance
	// embed_fingerprint when an incompatible vector-space rebuild was incomplete.
	dimChangedOnFull := fullReembed && newVectorDim > 0 && base.vectorDim > 0 && newVectorDim != base.vectorDim
	if (mustStayAtomic || dimChangedOnFull) && skippedCount > 0 {
		return SyncResult{}, fmt.Errorf("%w: %d file(s) changed during full re-embed", ErrSyncIncomplete, skippedCount)
	}

	finalTouches := make([]syncTouch, 0, len(touches))
	for _, t := range touches {
		if verifyTouchLive(liveCls, t) {
			finalTouches = append(finalTouches, t)
		}
	}

	updateVectorMeta := false
	commitVectorDim := 0
	if embedEnabled {
		if fullReembed {
			if skippedCount == 0 {
				updateVectorMeta = true
				if hasUpsertedChunks {
					commitVectorDim = newVectorDim
				}
			}
		} else if embedFP != base.embedFingerprint {
			updateVectorMeta = true
			commitVectorDim = newVectorDim
		} else if base.vectorDim == 0 && newVectorDim > 0 {
			updateVectorMeta = true
			commitVectorDim = newVectorDim
		}
	}

	contentChanged := len(deletes) > 0 || len(finalUpserts) > 0 || updateVectorMeta

	commit := syncCommit{
		touches:          finalTouches,
		deletes:          deletes,
		upserts:          finalUpserts,
		updateVectorMeta: updateVectorMeta,
		embedFingerprint: embedFP,
		vectorDim:        commitVectorDim,
		syncedAt:         time.Now().UTC(),
	}

	// Serialize commit and post-commit SearchData publish against UpdateConfig
	// and cold-load Search calls. Lock order: syncCh -> commitMu -> mu -> searchMu.
	k.commitMu.Lock()
	defer k.commitMu.Unlock()

	k.mu.RLock()
	closed := k.closed
	curScopeGen := k.scopeGen
	k.mu.RUnlock()
	if closed {
		return SyncResult{}, ErrClosed
	}
	if curScopeGen != admittedScopeGen {
		return SyncResult{}, fmt.Errorf("%w: KB content scope changed during sync; retry sync", ErrSyncIncomplete)
	}
	if syncCtx.Err() != nil {
		return SyncResult{}, k.syncCanceledErr(ctx, syncCtx)
	}

	newVer, err := k.store.applySync(syncCtx, commit)
	if err != nil {
		if syncCtx.Err() != nil {
			return SyncResult{}, k.syncCanceledErr(ctx, syncCtx)
		}
		return SyncResult{}, err
	}

	res := SyncResult{
		KB:              cfg.Name,
		Added:           addedCount,
		Updated:         updatedCount,
		Deleted:         len(deletes),
		Touched:         len(finalTouches),
		Unchanged:       unchangedCount,
		ReusedVectors:   reusedVectors,
		EmbeddedVectors: len(embeddedUsedSet),
		FullReembed:     fullReembed,
		DurationMs:      time.Since(start).Milliseconds(),
	}

	// M4 post-commit hot-cache coordination:
	//   - Cold KB stays cold (do NOT build SearchData).
	//   - Touch-only warm KB stays warm without rebuilding (advance version).
	//   - Warm KB with content/vector changes rebuilds using context.Background()
	//     so caller cancellation cannot leave warm memory stale after commit.
	k.searchMu.Lock()
	wasLoaded := k.searchLoaded
	if wasLoaded && !contentChanged && newVer > k.searchVer {
		k.searchVer = newVer
	}
	k.searchMu.Unlock()

	if !wasLoaded || !contentChanged {
		return res, nil
	}

	refreshed, rerr := k.buildSearchDataFromStore(context.Background())
	if rerr != nil {
		// Clear stale snapshot so subsequent Search calls reload cleanly.
		k.searchMu.Lock()
		k.searchData = nil
		k.searchLoaded = false
		k.searchMu.Unlock()
		return res, fmt.Errorf("%w: %w", ErrRefreshAfterCommit, rerr)
	}

	k.searchMu.Lock()
	if refreshed.ver >= k.searchVer {
		k.searchData = refreshed.data
		k.searchLoaded = true
		k.searchVer = refreshed.ver
	}
	k.searchMu.Unlock()

	return res, nil
}

func walkContentFiles(ctx context.Context, cls *scope.Classifier) (map[string]scannedDiskFile, error) {
	files := make(map[string]scannedDiskFile)
	root := cls.Root()

	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			if errors.Is(walkErr, fs.ErrNotExist) && path != root {
				return nil
			}
			return fmt.Errorf("kb: walk %q: %w", path, walkErr)
		}
		if path == root {
			return nil
		}

		relOS, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel := filepath.ToSlash(relOS)

		if d.IsDir() {
			if cls.IsIgnored(rel, true) {
				return filepath.SkipDir
			}
			return nil
		}

		if !strings.EqualFold(filepath.Ext(rel), ".md") {
			return nil
		}
		class, err := cls.ClassifyPath(rel, false)
		if err != nil {
			return wrapScopeErr(err)
		}
		if class != scope.ClassContent {
			return nil
		}

		absPath := path
		var info fs.FileInfo
		if d.Type()&os.ModeSymlink != 0 {
			res, rerr := cls.Resolve(rel)
			if rerr != nil {
				if errors.Is(rerr, fs.ErrNotExist) {
					return nil
				}
				return wrapScopeErr(rerr)
			}
			if res.Class != scope.ClassContent {
				return nil
			}
			absPath = res.AbsPath
			info, err = os.Stat(absPath)
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					return nil
				}
				return fmt.Errorf("kb: stat %q: %w", rel, err)
			}
		} else {
			info, err = d.Info()
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					return nil
				}
				return fmt.Errorf("kb: stat %q: %w", rel, err)
			}
		}
		if !info.Mode().IsRegular() {
			return nil
		}

		files[rel] = scannedDiskFile{
			rel:       rel,
			absPath:   absPath,
			mtimeNano: info.ModTime().UnixNano(),
			size:      info.Size(),
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return files, nil
}

func parseSyncDoc(rel string, data []byte, hash string, mtimeNano, size int64) syncDocUpsert {
	parsed := markdown.Parse(rel, data)
	chunks := make([]syncChunkWrite, 0, len(parsed.BodyChunks)+1)
	if parsed.SummaryChunk != nil {
		chunks = append(chunks, syncChunkWrite{
			isSummary:   true,
			ordinal:     0,
			text:        parsed.SummaryChunk.Text,
			contentHash: parsed.SummaryChunk.ContentHash,
		})
	}
	for _, bc := range parsed.BodyChunks {
		chunks = append(chunks, syncChunkWrite{
			isSummary:   false,
			ordinal:     bc.Ordinal,
			headingPath: bc.HeadingPath,
			startLine:   bc.StartLine,
			endLine:     bc.EndLine,
			text:        bc.Text,
			contentHash: bc.ContentHash,
		})
	}
	return syncDocUpsert{
		path:        rel,
		title:       parsed.Title,
		summary:     parsed.Summary,
		tags:        parsed.Tags,
		createdAt:   parsed.CreatedAt,
		updatedAt:   parsed.UpdatedAt,
		contentHash: hash,
		mtimeNano:   mtimeNano,
		size:        size,
		lineCount:   parsed.LineCount,
		chunks:      chunks,
		links:       parsed.Links,
	}
}

func collectUniqueChunkHashes(candidates []syncCandidate) []string {
	seen := make(map[string]struct{})
	var out []string
	for _, cand := range candidates {
		for _, ch := range cand.doc.chunks {
			if _, ok := seen[ch.contentHash]; ok {
				continue
			}
			seen[ch.contentHash] = struct{}{}
			out = append(out, ch.contentHash)
		}
	}
	return out
}

func verifyCandidateLive(cls *scope.Classifier, doc *syncDocUpsert) (*syncTouch, bool) {
	lexClass, err := cls.ClassifyPath(doc.path, false)
	if err != nil || lexClass != scope.ClassContent {
		return nil, false
	}
	res, err := cls.Resolve(doc.path)
	if err != nil || res.Class != scope.ClassContent {
		return nil, false
	}
	st, err := os.Stat(res.AbsPath)
	if err != nil || !st.Mode().IsRegular() {
		return nil, false
	}
	curMtime := st.ModTime().UnixNano()
	curSize := st.Size()
	if curMtime == doc.mtimeNano && curSize == doc.size {
		return nil, true
	}
	data, err := readRegularFile(res.AbsPath)
	if err != nil || contentHash(data) != doc.contentHash {
		return nil, false
	}
	return &syncTouch{
		path:      doc.path,
		mtimeNano: curMtime,
		size:      curSize,
	}, true
}

func verifyTouchLive(cls *scope.Classifier, t syncTouch) bool {
	lexClass, err := cls.ClassifyPath(t.path, false)
	if err != nil || lexClass != scope.ClassContent {
		return false
	}
	res, err := cls.Resolve(t.path)
	if err != nil || res.Class != scope.ClassContent {
		return false
	}
	st, err := os.Stat(res.AbsPath)
	if err != nil || !st.Mode().IsRegular() {
		return false
	}
	return st.ModTime().UnixNano() == t.mtimeNano && st.Size() == t.size
}

type loadedSearchSnapshot struct {
	data *retrieval.SearchData
	ver  uint64
}

func (k *KB) buildSearchDataFromStore(ctx context.Context) (loadedSearchSnapshot, error) {
	embedEnabled := k.embedder.Enabled()
	res, err := k.store.loadSearchInput(ctx, embedEnabled)
	if err != nil {
		return loadedSearchSnapshot{}, err
	}
	if !res.synced || res.syncVersion == 0 {
		return loadedSearchSnapshot{}, ErrNotSynced
	}
	if embedEnabled && res.chunkCount > 0 {
		if res.vectorDim <= 0 || res.missingVectorCount > 0 || res.embedFingerprint != k.embedder.Fingerprint() {
			return loadedSearchSnapshot{}, ErrNeedsFullReembed
		}
	}
	data, err := retrieval.BuildSearchData(res.buildInput)
	if err != nil {
		return loadedSearchSnapshot{}, err
	}
	return loadedSearchSnapshot{
		data: data,
		ver:  res.syncVersion,
	}, nil
}
