package kb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/hx652/vela/internal/infer"
	"github.com/hx652/vela/internal/markdown"
	"github.com/hx652/vela/internal/retrieval"
	"github.com/hx652/vela/internal/store"
)

type engine struct {
	name         string
	rootPath     string
	hostRootPath string
	dbPath       string

	rootFS *os.Root
	store  *store.Store
	infer  infer.Client

	snap atomic.Pointer[retrieval.Snapshot]

	// opMu tracks in-flight routed operations and close state.
	opMu       sync.Mutex
	closing    bool
	closed     bool
	inFlight   int
	opsDrained chan struct{}

	// syncMu coordinates the single-writer sync scheduler.
	syncMu        sync.Mutex
	syncClosed    bool
	running       *syncRound
	pending       *syncRound
	workerRunning bool
	workerDone    chan struct{}

	// persistedFP and needsPublish are accessed exclusively by the single sync worker.
	persistedFP  string
	needsPublish bool
}

func openEngine(opts Options) (*engine, error) {
	// Input validation.
	if strings.TrimSpace(opts.Name) == "" {
		return nil, fmt.Errorf("%w: kb name is required", ErrInvalidInput)
	}
	if strings.TrimSpace(opts.RootPath) == "" {
		return nil, fmt.Errorf("%w: root path is required", ErrInvalidInput)
	}
	if strings.TrimSpace(opts.DBPath) == "" {
		return nil, fmt.Errorf("%w: db path is required", ErrInvalidInput)
	}
	if opts.Infer == nil {
		return nil, fmt.Errorf("%w: infer client is required", ErrInvalidInput)
	}

	absRoot, err := filepath.Abs(opts.RootPath)
	if err != nil {
		return nil, fmt.Errorf("kb: resolve root path %q: %w", opts.RootPath, err)
	}
	resolvedRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return nil, fmt.Errorf("kb: eval symlinks for root %q: %w", absRoot, err)
	}
	resolvedRoot = filepath.Clean(resolvedRoot)

	rootFS, err := os.OpenRoot(resolvedRoot)
	if err != nil {
		return nil, fmt.Errorf("kb: open root %q: %w", resolvedRoot, err)
	}

	st, err := store.Open(opts.DBPath, resolvedRoot)
	if err != nil {
		_ = rootFS.Close()
		return nil, err
	}

	data, err := st.LoadSnapshotData(context.Background())
	if err != nil {
		_ = st.Close()
		_ = rootFS.Close()
		return nil, fmt.Errorf("kb: load initial snapshot: %w", err)
	}

	hostRoot := ""
	if opts.HostRootPath != "" {
		hostRoot = filepath.Clean(opts.HostRootPath)
	}

	e := &engine{
		name:         opts.Name,
		rootPath:     resolvedRoot,
		hostRootPath: hostRoot,
		dbPath:       opts.DBPath,
		rootFS:       rootFS,
		store:        st,
		infer:        opts.Infer,
		persistedFP:  data.Meta.EmbedFingerprint,
	}
	e.snap.Store(retrieval.BuildSnapshot(data))
	return e, nil
}

func (e *engine) beginOp() bool {
	e.opMu.Lock()
	defer e.opMu.Unlock()
	if e.closing {
		return false
	}
	e.inFlight++
	return true
}

func (e *engine) endOp() {
	e.opMu.Lock()
	e.inFlight--
	if e.closing && e.inFlight == 0 && e.opsDrained != nil {
		close(e.opsDrained)
		e.opsDrained = nil
	}
	e.opMu.Unlock()
}

func (e *engine) meta() Summary {
	snap := e.snap.Load()
	docCount, _, _ := snap.Counts()
	meta := snap.Meta()
	return Summary{
		Name:             e.name,
		HostPath:         e.hostRootPath,
		DocCount:         docCount,
		LastSyncUnixNano: meta.LastSyncUnixNano,
	}
}

func (e *engine) list(filterPath string) (ListResult, error) {
	if !e.beginOp() {
		return ListResult{}, ErrClosed
	}
	defer e.endOp()

	normFilter, err := validateFilterPath(filterPath)
	if err != nil {
		return ListResult{}, err
	}

	snap := e.snap.Load()
	docs := snap.ListDocuments(normFilter)
	items := make([]ListItem, 0, len(docs))
	for _, doc := range docs {
		var fm json.RawMessage
		if doc.FrontmatterJSON != "" && doc.FrontmatterJSON != "{}" {
			fm = json.RawMessage(doc.FrontmatterJSON)
		}
		items = append(items, ListItem{
			Path:          doc.Path,
			Title:         doc.Title,
			Summary:       doc.Summary,
			TotalLines:    doc.TotalLines,
			MtimeUnixNano: doc.MtimeUnixNano,
			Size:          doc.Size,
			Frontmatter:   fm,
		})
	}
	return ListResult{
		KB:    e.name,
		Count: len(items),
		Items: items,
	}, nil
}

func (e *engine) search(ctx context.Context, req SearchRequest) (SearchResult, error) {
	if !e.beginOp() {
		return SearchResult{}, ErrClosed
	}
	defer e.endOp()

	if err := ctx.Err(); err != nil {
		return SearchResult{}, err
	}

	// Input validation.
	if strings.TrimSpace(req.Question) == "" {
		return SearchResult{}, fmt.Errorf("%w: question must not be empty", ErrInvalidInput)
	}
	limit := retrieval.DefaultSearchLimit
	if req.Limit != nil {
		if *req.Limit < 1 {
			return SearchResult{}, fmt.Errorf("%w: limit must be >= 1", ErrInvalidInput)
		}
		limit = *req.Limit
		if limit > retrieval.MaxSearchLimit {
			limit = retrieval.MaxSearchLimit
		}
	}

	snap := e.snap.Load()
	caps := e.infer.Capabilities()
	docCount, _, _ := snap.Counts()
	if docCount == 0 {
		calibrated := caps.Rerank && caps.RerankCalibrated
		return SearchResult{
			KB:                   e.name,
			Hits:                 []retrieval.Hit{},
			ConfidenceCalibrated: calibrated,
			LowConfidence:        calibrated,
			Capabilities:         caps,
		}, nil
	}

	if caps.Embedding && snap.Meta().EmbedFingerprint != e.infer.VectorFingerprint() {
		return SearchResult{}, ErrEmbedFingerprintMismatch
	}

	var queryVec []float32
	if caps.Embedding {
		vecs, err := e.infer.Embed(ctx, infer.EmbedQuery, []string{req.Question})
		if err != nil {
			return SearchResult{}, err
		}
		if len(vecs) != 1 {
			return SearchResult{}, fmt.Errorf("%w: expected 1 query embedding, got %d", infer.ErrInvalidResponse, len(vecs))
		}
		queryVec = vecs[0]
	}

	var rerankFn retrieval.RerankFunc
	if caps.Rerank {
		rerankFn = e.infer.Rerank
	}

	out, err := snap.Search(ctx, retrieval.SearchParams{
		Question:               req.Question,
		Keywords:               req.Keywords,
		Limit:                  limit,
		QueryVector:            queryVec,
		Rerank:                 rerankFn,
		RerankCalibrated:       caps.RerankCalibrated,
		LowConfidenceThreshold: caps.LowConfidenceThreshold,
	})
	if err != nil {
		return SearchResult{}, err
	}

	return SearchResult{
		KB:                   e.name,
		Hits:                 out.Hits,
		ConfidenceCalibrated: out.ConfidenceCalibrated,
		LowConfidence:        out.LowConfidence,
		Capabilities:         caps,
	}, nil
}

func (e *engine) get(ctx context.Context, req GetRequest) (GetResult, error) {
	if !e.beginOp() {
		return GetResult{}, ErrClosed
	}
	defer e.endOp()

	if err := ctx.Err(); err != nil {
		return GetResult{}, err
	}

	// Input validation.
	relPath, err := validateDocPath(req.Path)
	if err != nil {
		return GetResult{}, err
	}
	if req.StartLine != nil && *req.StartLine <= 0 {
		return GetResult{}, fmt.Errorf("%w: start_line must be >= 1", ErrInvalidInput)
	}
	if req.EndLine != nil && *req.EndLine <= 0 {
		return GetResult{}, fmt.Errorf("%w: end_line must be >= 1", ErrInvalidInput)
	}
	if req.StartLine != nil && req.EndLine != nil && *req.StartLine > *req.EndLine {
		return GetResult{}, fmt.Errorf("%w: start_line (%d) > end_line (%d)", ErrInvalidInput, *req.StartLine, *req.EndLine)
	}

	matcher, err := loadIgnoreMatcher(e.rootFS)
	if err != nil {
		return GetResult{}, err
	}
	if matcher.Match(relPath, false) {
		return GetResult{}, fmt.Errorf("%w: %s", ErrIgnored, relPath)
	}

	targetRel, targetInfo, hadSymlink, err := resolveInRootPath(e.rootFS, relPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return GetResult{}, fmt.Errorf("%w: %s", ErrDocNotFound, relPath)
		}
		return GetResult{}, err
	}
	if hadSymlink {
		if targetRel != "" && matcher.Match(targetRel, targetInfo.IsDir()) {
			return GetResult{}, fmt.Errorf("%w: %s", ErrIgnored, relPath)
		}
		if !targetInfo.Mode().IsRegular() {
			return GetResult{}, fmt.Errorf("%w: %s", ErrDocNotFound, relPath)
		}
		if !isMarkdownPath(targetRel) {
			return GetResult{}, fmt.Errorf("%w: symlink %q resolves to non-markdown target %q", ErrInvalidInput, relPath, targetRel)
		}
	}

	raw, _, err := readFileSafe(e.rootFS, targetRel)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, errNotRegularFile) {
			return GetResult{}, fmt.Errorf("%w: %s", ErrDocNotFound, relPath)
		}
		return GetResult{}, err
	}

	lines := markdown.SplitLines(raw)
	totalLines := len(lines)

	var content string
	var startLine, endLine int
	if totalLines == 0 {
		content = ""
		startLine = 0
		endLine = 0
	} else {
		startLine = 1
		if req.StartLine != nil {
			startLine = *req.StartLine
		}
		endLine = totalLines
		if req.EndLine != nil {
			endLine = *req.EndLine
		}
		if startLine > totalLines {
			return GetResult{}, fmt.Errorf("%w: start_line (%d) exceeds total_lines (%d)", ErrInvalidInput, startLine, totalLines)
		}
		if endLine > totalLines {
			endLine = totalLines
		}
		if startLine > endLine {
			return GetResult{}, fmt.Errorf("%w: start_line (%d) > end_line (%d)", ErrInvalidInput, startLine, endLine)
		}
		content = strings.Join(lines[startLine-1:endLine], "\n")
	}

	snap := e.snap.Load()
	hash := sha256Hex(raw)
	doc, indexed := snap.Document(relPath)
	stale := !indexed || doc.ContentHash != hash

	title := doc.Title
	if stale {
		title = markdown.Parse(relPath, raw).Title
	}
	inlinks, outlinks := snap.LinksFor(relPath)

	attPaths := markdown.ExtractAttachments(relPath, raw)
	attachments := make([]AttachmentRef, 0, len(attPaths))
	for _, ap := range attPaths {
		hostPath := ""
		if e.hostRootPath != "" {
			hostPath = filepath.Join(e.hostRootPath, filepath.FromSlash(ap))
		}
		_, statErr := e.rootFS.Stat(ap)
		attachments = append(attachments, AttachmentRef{
			Path:     ap,
			HostPath: hostPath,
			Exists:   statErr == nil,
		})
	}

	return GetResult{
		KB:          e.name,
		Path:        relPath,
		Title:       title,
		Content:     content,
		TotalLines:  totalLines,
		StartLine:   startLine,
		EndLine:     endLine,
		Stale:       stale,
		Inlinks:     inlinks,
		Outlinks:    outlinks,
		Attachments: attachments,
	}, nil
}

func (e *engine) status(ctx context.Context) (StatusResult, error) {
	if !e.beginOp() {
		return StatusResult{}, ErrClosed
	}
	defer e.endOp()

	if err := ctx.Err(); err != nil {
		return StatusResult{}, err
	}

	matcher, err := loadIgnoreMatcher(e.rootFS)
	if err != nil {
		return StatusResult{}, err
	}
	diskFiles, err := scanDiskFiles(ctx, e.rootFS, matcher)
	if err != nil {
		return StatusResult{}, err
	}

	snap := e.snap.Load()
	snapDocs := snap.ListDocuments("")
	var pending PendingChanges
	for _, doc := range snapDocs {
		df, exists := diskFiles[doc.Path]
		if !exists {
			pending.Deleted++
			continue
		}
		if df.mtimeUnixNano != doc.MtimeUnixNano || df.size != doc.Size {
			pending.Modified++
		}
	}
	for p := range diskFiles {
		if _, exists := snap.Document(p); !exists {
			pending.Added++
		}
	}

	docCount, chunkCount, linkCount := snap.Counts()
	meta := snap.Meta()
	caps := e.infer.Capabilities()
	fpMatch := !caps.Embedding || docCount == 0 || meta.EmbedFingerprint == e.infer.VectorFingerprint()
	health := e.infer.Health(ctx)

	return StatusResult{
		KB:                    e.name,
		HostPath:              e.hostRootPath,
		DocCount:              docCount,
		ChunkCount:            chunkCount,
		LinkCount:             linkCount,
		LastSyncUnixNano:      meta.LastSyncUnixNano,
		EmbedFingerprint:      meta.EmbedFingerprint,
		EmbedFingerprintMatch: fpMatch,
		Pending:               pending,
		Capabilities:          caps,
		InferenceHealth:       health,
	}, nil
}

func (e *engine) close(ctx context.Context) error {
	// Mark closing so no new routed ops can start, and obtain drain channel if needed.
	e.opMu.Lock()
	if e.closed {
		e.opMu.Unlock()
		return nil
	}
	e.closing = true
	var opsDone chan struct{}
	if e.inFlight > 0 {
		if e.opsDrained == nil {
			e.opsDrained = make(chan struct{})
		}
		opsDone = e.opsDrained
	}
	e.opMu.Unlock()

	// Stop accepting new Sync calls, cancel active round, and wake queued waiters.
	workerDone := e.beginSyncClose()

	// Wait for in-flight routed operations to drain.
	if opsDone != nil {
		select {
		case <-opsDone:
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	// Wait for sync worker to exit.
	if workerDone != nil {
		select {
		case <-workerDone:
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	// Safe to close SQLite and rootFS now that all workers and ops have exited.
	e.opMu.Lock()
	defer e.opMu.Unlock()
	if e.closed {
		return nil
	}
	e.closed = true
	storeErr := e.store.Close()
	rootErr := e.rootFS.Close()
	return errors.Join(storeErr, rootErr)
}

func (e *engine) closeAndRemove(ctx context.Context) error {
	if err := e.close(ctx); err != nil {
		return err
	}
	return store.RemoveFiles(e.dbPath)
}
