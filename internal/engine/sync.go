package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"time"

	"github.com/hx652/vela/internal/markdown"
	"github.com/hx652/vela/internal/model"
	"github.com/hx652/vela/internal/store"
)

type syncBatch struct {
	done    chan struct{}
	result  model.SyncResult
	err     error
	waiters int
	cancel  context.CancelFunc
}

// Sync runs an incremental (or full re-embed) synchronization pass from RootDir
// into SQLite and atomically swaps the in-memory index.Snapshot.
//
// Only one sync pass executes at a time. If Sync is called while pass N is
// already running, the caller waits for a coalesced pass N+1 that starts
// strictly after this caller arrived (linearizability). Multiple callers
// arriving during pass N share pass N+1.
func (e *Engine) Sync(ctx context.Context) (model.SyncResult, error) {
	if err := ctx.Err(); err != nil {
		return model.SyncResult{}, err
	}

	e.syncMu.Lock()
	if e.closing {
		e.syncMu.Unlock()
		return model.SyncResult{}, ErrClosed
	}
	var batch *syncBatch
	if e.running == nil {
		passCtx, cancel := context.WithCancel(e.runCtx)
		batch = &syncBatch{
			done:    make(chan struct{}),
			waiters: 1,
			cancel:  cancel,
		}
		e.running = batch
		e.syncWG.Add(1)
		go e.runSyncLoop(batch, passCtx)
	} else {
		if e.pending == nil {
			e.pending = &syncBatch{
				done:    make(chan struct{}),
				waiters: 1,
			}
		} else {
			e.pending.waiters++
		}
		batch = e.pending
	}
	e.syncMu.Unlock()

	select {
	case <-batch.done:
		return batch.result, batch.err
	case <-ctx.Done():
		e.leaveSyncBatch(batch)
		return model.SyncResult{}, ctx.Err()
	}
}

func (e *Engine) leaveSyncBatch(batch *syncBatch) {
	e.syncMu.Lock()
	batch.waiters--
	if batch.waiters == 0 && batch.cancel != nil {
		batch.cancel()
	}
	e.syncMu.Unlock()
}

func (e *Engine) runSyncLoop(batch *syncBatch, passCtx context.Context) {
	defer e.syncWG.Done()

	for {
		res, err := e.executeSyncPass(passCtx)
		if batch.cancel != nil {
			batch.cancel()
		}
		if err == nil {
			e.setLastSyncErr(nil)
		}
		batch.result = res
		batch.err = err
		close(batch.done)

		e.syncMu.Lock()
		if e.closing {
			if e.pending != nil {
				stale := e.pending
				e.pending = nil
				stale.err = ErrClosed
				close(stale.done)
			}
			e.running = nil
			e.syncMu.Unlock()
			return
		}
		for e.pending != nil && e.pending.waiters == 0 {
			stale := e.pending
			e.pending = nil
			stale.err = context.Canceled
			close(stale.done)
		}
		if e.pending == nil {
			e.running = nil
			e.syncMu.Unlock()
			return
		}
		next := e.pending
		e.pending = nil
		nextCtx, cancel := context.WithCancel(e.runCtx)
		next.cancel = cancel
		e.running = next
		e.syncMu.Unlock()

		batch = next
		passCtx = nextCtx
	}
}

type parsedFile struct {
	doc     model.Document
	chunks  []model.Chunk
	links   []model.Link
	rawHash string
	isNew   bool
}

func (e *Engine) executeSyncPass(ctx context.Context) (model.SyncResult, error) {
	start := time.Now()
	if err := ctx.Err(); err != nil {
		return model.SyncResult{}, err
	}

	curSnap := e.snap.Load()
	curMeta := curSnap.Meta()

	matcher, err := e.loadIgnoreMatcher()
	if err != nil {
		return model.SyncResult{}, fmt.Errorf("engine: sync load ignore rules: %w", err)
	}
	diskFiles, err := scanDiskFiles(ctx, e.rootReal, matcher)
	if err != nil {
		return model.SyncResult{}, fmt.Errorf("engine: sync scan: %w", err)
	}
	sort.Slice(diskFiles, func(i, j int) bool {
		return diskFiles[i].relPath < diskFiles[j].relPath
	})

	var embedFingerprint string
	var fullReembed bool
	if e.embedder != nil {
		embedFingerprint = e.embedder.Fingerprint()
		if curMeta.EmbedFingerprint != embedFingerprint {
			fullReembed = true
		}
	}

	existingDocs := curSnap.AllDocuments()
	existingByPath := make(map[string]model.Document, len(existingDocs))
	for _, doc := range existingDocs {
		existingByPath[doc.Path] = doc
	}

	diskByPath := make(map[string]diskFile, len(diskFiles))
	for _, df := range diskFiles {
		diskByPath[df.relPath] = df
	}

	deleteSet := make(map[string]struct{})
	for _, doc := range existingDocs {
		if _, ok := diskByPath[doc.Path]; !ok {
			deleteSet[doc.Path] = struct{}{}
		}
	}

	var (
		parsed        []parsedFile
		touchedDocs   []model.Document
		unchanged     int
	)

	for _, df := range diskFiles {
		if err := ctx.Err(); err != nil {
			return model.SyncResult{}, err
		}

		raw, err := e.readRegularFile(df.relPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				if _, existed := existingByPath[df.relPath]; existed {
					deleteSet[df.relPath] = struct{}{}
				}
				continue
			}
			return model.SyncResult{}, fmt.Errorf("engine: read %q: %w", df.relPath, err)
		}

		contentHash := model.SHA256Hex(raw)
		oldDoc, existed := existingByPath[df.relPath]
		if existed && !fullReembed && oldDoc.ContentHash == contentHash {
			unchanged++
			if oldDoc.MtimeUnixNano != df.mtimeUnixNano || oldDoc.Size != df.size {
				updated := oldDoc
				updated.MtimeUnixNano = df.mtimeUnixNano
				updated.Size = df.size
				touchedDocs = append(touchedDocs, updated)
			}
			continue
		}

		doc, chunks, links, err := markdown.Parse(df.relPath, raw, df.mtimeUnixNano, embedFingerprint)
		if err != nil {
			return model.SyncResult{}, fmt.Errorf("engine: parse %q: %w", df.relPath, err)
		}
		parsed = append(parsed, parsedFile{
			doc:     doc,
			chunks:  chunks,
			links:   links,
			rawHash: contentHash,
			isNew:   !existed,
		})
	}

	// Embed missing chunks strictly outside any SQLite transaction.
	var chunksEmbedded, chunksReused int
	if e.embedder != nil && len(parsed) > 0 {
		type chunkRef struct {
			fileIdx  int
			chunkIdx int
		}
		missingOrder := make([]string, 0)
		missingTexts := make([]string, 0)
		missingRefs := make(map[string][]chunkRef)

		for fi := range parsed {
			for ci := range parsed[fi].chunks {
				c := &parsed[fi].chunks[ci]
				if !fullReembed && c.CacheKey != "" {
					if vec, ok := e.vecCache[c.CacheKey]; ok && len(vec) > 0 {
						cp := make([]float32, len(vec))
						copy(cp, vec)
						c.Embedding = cp
						chunksReused++
						continue
					}
				}
				if _, queued := missingRefs[c.CacheKey]; !queued {
					missingOrder = append(missingOrder, c.CacheKey)
					missingTexts = append(missingTexts, c.IndexText)
				}
				missingRefs[c.CacheKey] = append(missingRefs[c.CacheKey], chunkRef{fileIdx: fi, chunkIdx: ci})
			}
		}

		if len(missingTexts) > 0 {
			vecs, err := e.embedder.EmbedDocuments(ctx, missingTexts)
			if err != nil {
				return model.SyncResult{}, fmt.Errorf("engine: embed documents: %w", err)
			}
			if len(vecs) != len(missingTexts) {
				return model.SyncResult{}, fmt.Errorf("engine: embedder returned %d vectors for %d chunks", len(vecs), len(missingTexts))
			}
			for i, key := range missingOrder {
				vec := vecs[i]
				if len(vec) == 0 {
					return model.SyncResult{}, fmt.Errorf("engine: embedder returned empty vector for chunk index %d", i)
				}
				for _, ref := range missingRefs[key] {
					cp := make([]float32, len(vec))
					copy(cp, vec)
					parsed[ref.fileIdx].chunks[ref.chunkIdx].Embedding = cp
					chunksEmbedded++
				}
			}
		}
	}

	// Optimistic concurrency re-verification before committing to SQLite.
	var (
		added            int
		modified         int
		skippedMidFlight bool
	)
	upsertDocs := make([]model.Document, 0, len(parsed)+len(touchedDocs))
	upsertDocs = append(upsertDocs, touchedDocs...)
	upsertChunks := make(map[string][]model.Chunk, len(parsed))
	upsertLinks := make(map[string][]model.Link, len(parsed))

	for _, pf := range parsed {
		if err := ctx.Err(); err != nil {
			return model.SyncResult{}, err
		}
		rawNow, err := e.readRegularFile(pf.doc.Path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				if !pf.isNew {
					deleteSet[pf.doc.Path] = struct{}{}
				}
				continue
			}
			return model.SyncResult{}, fmt.Errorf("engine: re-verify %q: %w", pf.doc.Path, err)
		}
		if model.SHA256Hex(rawNow) != pf.rawHash {
			// File changed mid-flight; skip to guarantee stale data is never committed.
			skippedMidFlight = true
			continue
		}

		upsertDocs = append(upsertDocs, pf.doc)
		upsertChunks[pf.doc.Path] = pf.chunks
		upsertLinks[pf.doc.Path] = pf.links
		if pf.isNew {
			added++
		} else {
			modified++
		}
	}

	deletePaths := make([]string, 0, len(deleteSet))
	for p := range deleteSet {
		deletePaths = append(deletePaths, p)
	}
	sort.Strings(deletePaths)

	metaEmbedFingerprint := embedFingerprint
	if fullReembed && skippedMidFlight {
		metaEmbedFingerprint = curMeta.EmbedFingerprint
	}

	now := time.Now().UTC()
	diff := store.Diff{
		UpsertDocs:   upsertDocs,
		UpsertChunks: upsertChunks,
		UpsertLinks:  upsertLinks,
		DeletePaths:  deletePaths,
		Meta: model.Meta{
			SchemaVersion:    store.SchemaVersion,
			VaultRoot:        e.rootReal,
			EmbedFingerprint: metaEmbedFingerprint,
			LastSyncAt:       &now,
		},
	}

	if err := e.store.ApplyDiff(ctx, diff); err != nil {
		return model.SyncResult{}, fmt.Errorf("engine: apply diff: %w", err)
	}

	// Reload with context.Background() so a committed SQLite transaction is
	// always published to memory even if ctx was canceled right after commit.
	newSnap, newVecCache, err := e.loadSnapshotFromStore(context.Background())
	if err != nil {
		return model.SyncResult{}, err
	}
	e.vecCache = newVecCache
	e.snap.Store(newSnap)

	return model.SyncResult{
		Added:          added,
		Modified:       modified,
		Deleted:        len(deletePaths),
		Unchanged:      unchanged,
		ChunksTotal:    newSnap.ChunkCount(),
		ChunksEmbedded: chunksEmbedded,
		ChunksReused:   chunksReused,
		FullReembed:    fullReembed,
		DurationMs:     time.Since(start).Milliseconds(),
	}, nil
}
