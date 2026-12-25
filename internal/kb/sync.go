package kb

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"time"

	"github.com/hx652/vela/internal/infer"
	"github.com/hx652/vela/internal/markdown"
	"github.com/hx652/vela/internal/retrieval"
	"github.com/hx652/vela/internal/store"
)

type syncOutcome struct {
	res SyncResult
	err error
}

type syncWaiter struct {
	done      chan syncOutcome
	cancelled bool
}

type syncRound struct {
	full    bool
	waiters []*syncWaiter
	active  int
	cancel  context.CancelFunc
}

type stagedUpsert struct {
	path        string
	existed     bool
	contentHash string
	mtime       int64
	size        int64
	parsed      markdown.ParsedDoc
}

func (e *engine) sync(ctx context.Context, opts SyncOptions, scope ContentScope) (SyncResult, error) {
	// Pre-cancelled callers return before entering the scheduler so they
	// never advance latestScope.
	if err := ctx.Err(); err != nil {
		return SyncResult{}, err
	}

	e.syncMu.Lock()
	if e.syncClosed {
		e.syncMu.Unlock()
		return SyncResult{}, ErrClosed
	}
	if err := ctx.Err(); err != nil {
		e.syncMu.Unlock()
		return SyncResult{}, err
	}
	if !e.hasLatestScope || scope.Generation > e.latestScope.Generation {
		e.latestScope = cloneContentScope(scope)
		e.hasLatestScope = true
	}

	w := &syncWaiter{done: make(chan syncOutcome, 1)}
	var myRound *syncRound
	if e.running == nil {
		myRound = &syncRound{
			full:    opts.Full,
			waiters: []*syncWaiter{w},
			active:  1,
		}
		e.running = myRound
		e.workerRunning = true
		e.workerDone = make(chan struct{})
		go e.syncWorkerLoop()
	} else {
		// Strict no-piggybacking: callers arriving while a round is running
		// always coalesce into the next pending round.
		if e.pending == nil {
			e.pending = &syncRound{
				full:    opts.Full,
				waiters: []*syncWaiter{w},
				active:  1,
			}
		} else {
			if opts.Full {
				e.pending.full = true
			}
			e.pending.waiters = append(e.pending.waiters, w)
			e.pending.active++
		}
		myRound = e.pending
	}
	e.syncMu.Unlock()

	select {
	case out := <-w.done:
		return out.res, out.err
	case <-ctx.Done():
		e.cancelWaiter(myRound, w)
		return SyncResult{}, ctx.Err()
	}
}

func (e *engine) cancelWaiter(r *syncRound, w *syncWaiter) {
	e.syncMu.Lock()
	defer e.syncMu.Unlock()
	if w.cancelled {
		return
	}
	w.cancelled = true
	r.active--
	if r.active > 0 {
		return
	}
	if r == e.running && r.cancel != nil {
		r.cancel()
	}
	if r == e.pending {
		e.pending = nil
	}
}

func (e *engine) beginSyncClose() chan struct{} {
	e.syncMu.Lock()
	defer e.syncMu.Unlock()

	e.syncClosed = true
	if e.running != nil && e.running.cancel != nil {
		e.running.cancel()
	}
	if e.pending != nil {
		deliverOutcome(e.pending, syncOutcome{err: ErrClosed})
		e.pending = nil
	}
	return e.workerDone
}

func deliverOutcome(r *syncRound, out syncOutcome) {
	for _, w := range r.waiters {
		if w.cancelled {
			continue
		}
		select {
		case w.done <- out:
		default:
		}
	}
}

func (e *engine) syncWorkerLoop() {
	for {
		e.syncMu.Lock()
		r := e.running
		if r == nil {
			e.workerRunning = false
			if e.workerDone != nil {
				close(e.workerDone)
				e.workerDone = nil
			}
			e.syncMu.Unlock()
			return
		}
		if e.syncClosed {
			deliverOutcome(r, syncOutcome{err: ErrClosed})
			if e.pending != nil {
				deliverOutcome(e.pending, syncOutcome{err: ErrClosed})
				e.pending = nil
			}
			e.running = nil
			e.workerRunning = false
			if e.workerDone != nil {
				close(e.workerDone)
				e.workerDone = nil
			}
			e.syncMu.Unlock()
			return
		}
		if r.active == 0 {
			// All waiters cancelled before this round started.
			if e.pending != nil {
				e.running = e.pending
				e.pending = nil
				e.syncMu.Unlock()
				continue
			}
			e.running = nil
			e.workerRunning = false
			if e.workerDone != nil {
				close(e.workerDone)
				e.workerDone = nil
			}
			e.syncMu.Unlock()
			return
		}

		roundCtx, cancel := context.WithCancel(context.Background())
		r.cancel = cancel
		full := r.full
		roundScope := e.latestScope
		e.syncMu.Unlock()

		res, err := e.runSyncRound(roundCtx, full, roundScope)
		cancel()

		e.syncMu.Lock()
		if e.syncClosed && err != nil {
			deliverOutcome(r, syncOutcome{err: ErrClosed})
		} else {
			deliverOutcome(r, syncOutcome{res: res, err: err})
		}

		if e.syncClosed {
			if e.pending != nil {
				deliverOutcome(e.pending, syncOutcome{err: ErrClosed})
				e.pending = nil
			}
			e.running = nil
			e.workerRunning = false
			if e.workerDone != nil {
				close(e.workerDone)
				e.workerDone = nil
			}
			e.syncMu.Unlock()
			return
		}

		if e.pending != nil {
			e.running = e.pending
			e.pending = nil
			e.syncMu.Unlock()
			continue
		}

		e.running = nil
		e.workerRunning = false
		if e.workerDone != nil {
			close(e.workerDone)
			e.workerDone = nil
		}
		e.syncMu.Unlock()
		return
	}
}

func (e *engine) runSyncRound(ctx context.Context, fullRequested bool, roundScope ContentScope) (SyncResult, error) {
	start := time.Now()

	matcher, err := loadIgnoreMatcher(e.rootFS)
	if err != nil {
		return SyncResult{}, err
	}
	diskFiles, err := scanDiskFiles(ctx, e.rootFS, matcher, buildMetaSet(roundScope))
	if err != nil {
		return SyncResult{}, err
	}

	persistedStats, err := e.store.ListDocumentStats(ctx)
	if err != nil {
		return SyncResult{}, err
	}

	caps := e.infer.Capabilities()
	activeFP := e.infer.VectorFingerprint()
	fpTransition := caps.Embedding && activeFP != e.persistedFP
	fullReembed := fullRequested || fpTransition

	deletes := make([]string, 0)
	for p := range persistedStats {
		if _, exists := diskFiles[p]; !exists {
			deletes = append(deletes, p)
		}
	}
	sort.Strings(deletes)

	candidates := make([]string, 0, len(diskFiles))
	for p, df := range diskFiles {
		if fullReembed {
			candidates = append(candidates, p)
			continue
		}
		ps, existed := persistedStats[p]
		if !existed || df.mtimeUnixNano != ps.MtimeUnixNano || df.size != ps.Size {
			candidates = append(candidates, p)
		}
	}
	sort.Strings(candidates)

	// Fast path when there are no disk changes and no fingerprint transition.
	if len(candidates) == 0 && len(deletes) == 0 && !fpTransition {
		if e.needsPublish {
			if err := e.publishSnapshot(); err != nil {
				return SyncResult{}, err
			}
		}
		return SyncResult{
			KB:          e.name,
			FullReembed: fullReembed,
			DurationMS:  time.Since(start).Milliseconds(),
		}, nil
	}

	// Read, hash, and parse candidate files.
	touches := make([]store.TouchDoc, 0)
	staged := make([]stagedUpsert, 0, len(candidates))
	deleteSet := make(map[string]bool, len(deletes))
	for _, p := range deletes {
		deleteSet[p] = true
	}

	for _, p := range candidates {
		if err := ctx.Err(); err != nil {
			return SyncResult{}, err
		}
		raw, st, err := readFileSafe(e.rootFS, p)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				if _, existed := persistedStats[p]; existed && !deleteSet[p] {
					deletes = append(deletes, p)
					deleteSet[p] = true
				}
				continue
			}
			return SyncResult{}, err
		}
		contentHash := sha256Hex(raw)
		ps, existed := persistedStats[p]
		if !fullReembed && existed && ps.ContentHash == contentHash {
			touches = append(touches, store.TouchDoc{
				Path:          p,
				MtimeUnixNano: st.ModTime().UnixNano(),
				Size:          st.Size(),
			})
			continue
		}
		parsed := markdown.Parse(p, raw)
		staged = append(staged, stagedUpsert{
			path:        p,
			existed:     existed,
			contentHash: contentHash,
			mtime:       st.ModTime().UnixNano(),
			size:        st.Size(),
			parsed:      parsed,
		})
	}

	// Deduplicate identical chunk texts before calling infer.Embed.
	var uniqueVecs [][]float32
	textIdx := make(map[string]int)
	if caps.Embedding && len(staged) > 0 {
		uniqueTexts := make([]string, 0)
		for _, su := range staged {
			for _, ch := range su.parsed.Chunks {
				if _, seen := textIdx[ch.IndexText]; !seen {
					textIdx[ch.IndexText] = len(uniqueTexts)
					uniqueTexts = append(uniqueTexts, ch.IndexText)
				}
			}
		}
		if len(uniqueTexts) > 0 {
			vecs, err := e.infer.Embed(ctx, infer.EmbedDocument, uniqueTexts)
			if err != nil {
				return SyncResult{}, err
			}
			if len(vecs) != len(uniqueTexts) {
				return SyncResult{}, fmt.Errorf("%w: expected %d embeddings, got %d", infer.ErrInvalidResponse, len(uniqueTexts), len(vecs))
			}
			uniqueVecs = vecs
		}
	}

	// Optimistic hash re-check before committing to SQLite.
	upserts := make([]store.UpsertDoc, 0, len(staged))
	var added, updated, skipped int
	for _, su := range staged {
		if err := ctx.Err(); err != nil {
			return SyncResult{}, err
		}
		recheckRaw, recheckSt, err := readFileSafe(e.rootFS, su.path)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				if fpTransition {
					return SyncResult{}, fmt.Errorf("kb: fingerprint transition aborted: %q vanished during sync", su.path)
				}
				skipped++
				continue
			}
			return SyncResult{}, err
		}
		if sha256Hex(recheckRaw) != su.contentHash {
			if fpTransition {
				return SyncResult{}, fmt.Errorf("kb: fingerprint transition aborted: %q modified during sync", su.path)
			}
			skipped++
			continue
		}

		chunks := make([]retrieval.Chunk, 0, len(su.parsed.Chunks))
		for _, ch := range su.parsed.Chunks {
			var vec []float32
			if caps.Embedding && len(uniqueVecs) > 0 {
				vec = uniqueVecs[textIdx[ch.IndexText]]
			}
			chunks = append(chunks, retrieval.Chunk{
				DocPath:      su.parsed.Path,
				Ordinal:      ch.Ordinal,
				StartLine:    ch.StartLine,
				EndLine:      ch.EndLine,
				HeadingChain: ch.HeadingChain,
				IsSummary:    ch.IsSummary,
				Text:         ch.Text,
				IndexText:    ch.IndexText,
				Vector:       vec,
			})
		}
		outlinks := make([]retrieval.Link, 0, len(su.parsed.Outlinks))
		for _, ol := range su.parsed.Outlinks {
			outlinks = append(outlinks, retrieval.Link{
				FromPath:    su.parsed.Path,
				ToPath:      ol.TargetPath,
				ContextLine: ol.ContextLine,
			})
		}

		upserts = append(upserts, store.UpsertDoc{
			Document: retrieval.Document{
				Path:            su.parsed.Path,
				Title:           su.parsed.Title,
				Summary:         su.parsed.Summary,
				FrontmatterJSON: su.parsed.FrontmatterJSON,
				TotalLines:      su.parsed.TotalLines,
				MtimeUnixNano:   recheckSt.ModTime().UnixNano(),
				Size:            recheckSt.Size(),
				ContentHash:     su.contentHash,
			},
			Chunks:   chunks,
			Outlinks: outlinks,
		})
		if su.existed {
			updated++
		} else {
			added++
		}
	}

	sort.Strings(deletes)
	batch := store.SyncBatch{
		Upserts:          upserts,
		Touches:          touches,
		Deletes:          deletes,
		LastSyncUnixNano: time.Now().UnixNano(),
	}
	if fpTransition {
		batch.UpdateEmbedFP = true
		batch.NewEmbedFingerprint = activeFP
	} else if !caps.Embedding && len(batch.Upserts) > 0 {
		// Clear any persisted fingerprint when committing vectorless upserts so
		// re-enabling the prior embedding model triggers a clean full re-embed.
		batch.UpdateEmbedFP = true
		batch.NewEmbedFingerprint = ""
	}

	if err := e.store.ApplySyncBatch(ctx, batch); err != nil {
		return SyncResult{}, err
	}
	if batch.UpdateEmbedFP {
		e.persistedFP = batch.NewEmbedFingerprint
	}
	e.needsPublish = true

	if err := e.publishSnapshot(); err != nil {
		return SyncResult{}, err
	}

	return SyncResult{
		KB:          e.name,
		Added:       added,
		Updated:     updated,
		Touched:     len(touches),
		Deleted:     len(deletes),
		Skipped:     skipped,
		FullReembed: fullReembed,
		DurationMS:  time.Since(start).Milliseconds(),
	}, nil
}

// publishSnapshot reloads the full snapshot from SQLite using context.Background()
// so a late caller cancellation cannot leave SQLite and memory out of sync.
func (e *engine) publishSnapshot() error {
	data, err := e.store.LoadSnapshotData(context.Background())
	if err != nil {
		e.needsPublish = true
		return fmt.Errorf("kb: reload snapshot: %w", err)
	}
	e.snap.Store(retrieval.BuildSnapshot(data))
	e.needsPublish = false
	return nil
}
