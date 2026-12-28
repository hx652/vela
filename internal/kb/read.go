package kb

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/hx652/vela/internal/config"
	"github.com/hx652/vela/internal/infer"
	"github.com/hx652/vela/internal/markdown"
	"github.com/hx652/vela/internal/scope"
)

const maxMetaTotalBytes = 256 * 1024

func open(ctx context.Context, opts OpenOptions) (*KB, error) {
	// Input validation.
	if ctx == nil {
		return nil, fmt.Errorf("%w: nil context", ErrInvalidArgument)
	}
	if opts.Embedder == nil {
		return nil, fmt.Errorf("%w: nil Embedder", ErrInvalidArgument)
	}
	if opts.Reranker == nil {
		return nil, fmt.Errorf("%w: nil Reranker", ErrInvalidArgument)
	}
	if strings.TrimSpace(opts.DBPath) == "" {
		return nil, fmt.Errorf("%w: empty DBPath", ErrInvalidArgument)
	}

	validated, err := config.ValidateKBsConfig(config.KBsConfig{KBs: []config.KBConfig{opts.Config}}, "")
	if err != nil {
		return nil, err
	}
	cfg := cloneKBConfig(validated.KBs[0])

	cls, err := scope.LoadClassifier(cfg.Path, cfg.MetaFiles)
	if err != nil {
		return nil, wrapScopeErr(err)
	}

	st, err := openStore(ctx, opts.DBPath, cfg.Path)
	if err != nil {
		return nil, err
	}

	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}

	return &KB{
		closeCh:   make(chan struct{}),
		closeDone: make(chan struct{}),
		cfg:       cfg,
		scopeFP:   cls.ContentScopeFingerprint(),
		syncCh:    make(chan struct{}, 1),
		store:     st,
		embedder:  opts.Embedder,
		reranker:  opts.Reranker,
		mapper:    opts.HostPathMapper,
		logger:    logger,
	}, nil
}

func (k *KB) beginOp() error {
	k.mu.RLock()
	if k.closed {
		k.mu.RUnlock()
		return ErrClosed
	}
	k.inFlight.Add(1)
	k.mu.RUnlock()
	return nil
}

func (k *KB) endOp() {
	k.inFlight.Done()
}

func (k *KB) getConfig() config.KBConfig {
	k.mu.RLock()
	defer k.mu.RUnlock()
	return cloneKBConfig(k.cfg)
}

func (k *KB) docCount(ctx context.Context) (int, error) {
	if ctx == nil {
		return 0, fmt.Errorf("%w: nil context", ErrInvalidArgument)
	}
	if err := k.beginOp(); err != nil {
		return 0, err
	}
	defer k.endOp()

	return k.store.docCount(ctx)
}

func (k *KB) getMeta(ctx context.Context) (MetaResult, error) {
	if ctx == nil {
		return MetaResult{}, fmt.Errorf("%w: nil context", ErrInvalidArgument)
	}
	if err := k.beginOp(); err != nil {
		return MetaResult{}, err
	}
	defer k.endOp()

	cfg := k.getConfig()
	cls, err := scope.LoadClassifier(cfg.Path, cfg.MetaFiles)
	if err != nil {
		return MetaResult{}, wrapScopeErr(err)
	}

	files := make([]MetaFile, 0, len(cfg.MetaFiles))
	totalBytes := 0
	for _, metaRel := range cfg.MetaFiles {
		if err := ctx.Err(); err != nil {
			return MetaResult{}, err
		}

		resolved, err := cls.Resolve(metaRel)
		if err != nil {
			return MetaResult{}, wrapScopeErr(err)
		}
		if resolved.Class == scope.ClassIgnored {
			return MetaResult{}, fmt.Errorf("%w: %s", scope.ErrMetaIgnoredConflict, resolved.RelPath)
		}

		// Reject symlinks and non-regular files before opening (prevents FIFO hang).
		lexicalAbs := filepath.Join(cls.Root(), filepath.FromSlash(resolved.RelPath))
		linfo, err := os.Lstat(lexicalAbs)
		if err != nil {
			return MetaResult{}, fmt.Errorf("kb: stat meta file %q: %w", resolved.RelPath, err)
		}
		if linfo.Mode()&os.ModeSymlink != 0 {
			return MetaResult{}, fmt.Errorf("%w: meta file %q must not be a symlink", ErrInvalidArgument, resolved.RelPath)
		}
		if !linfo.Mode().IsRegular() {
			return MetaResult{}, fmt.Errorf("%w: meta file %q is not a regular file", ErrInvalidArgument, resolved.RelPath)
		}

		remaining := maxMetaTotalBytes - totalBytes
		data, err := readRegularFileBounded(lexicalAbs, remaining)
		if err != nil {
			return MetaResult{}, fmt.Errorf("kb: read meta file %q: %w", resolved.RelPath, err)
		}
		if !utf8.Valid(data) {
			return MetaResult{}, fmt.Errorf("%w: meta file %q is not valid UTF-8", ErrInvalidArgument, resolved.RelPath)
		}
		totalBytes += len(data)

		files = append(files, MetaFile{
			Path:     resolved.RelPath,
			HostPath: k.mapper.Map(resolved.AbsPath),
			Content:  string(data),
		})
	}

	return MetaResult{
		KB:    cfg.Name,
		Files: files,
	}, nil
}

func (k *KB) list(ctx context.Context, req ListRequest) (ListResult, error) {
	// Input validation.
	if ctx == nil {
		return ListResult{}, fmt.Errorf("%w: nil context", ErrInvalidArgument)
	}
	sortOrder := req.Sort
	if sortOrder == "" {
		sortOrder = SortByPath
	}
	switch sortOrder {
	case SortByPath, SortByUpdated, SortByCreated:
	default:
		return ListResult{}, fmt.Errorf("%w: unknown sort %q", ErrInvalidArgument, req.Sort)
	}
	if req.Limit != nil && *req.Limit < 1 {
		return ListResult{}, fmt.Errorf("%w: limit must be >= 1, got %d", ErrInvalidArgument, *req.Limit)
	}
	if err := k.beginOp(); err != nil {
		return ListResult{}, err
	}
	defer k.endOp()

	prefix := strings.ReplaceAll(req.PathPrefix, `\`, "/")
	prefix = strings.TrimPrefix(prefix, "./")

	total, docs, err := k.store.list(ctx, req, sortOrder, prefix)
	if err != nil {
		return ListResult{}, err
	}
	return ListResult{
		KB:    k.getConfig().Name,
		Total: total,
		Docs:  docs,
	}, nil
}

func (k *KB) get(ctx context.Context, req GetRequest) (GetResult, error) {
	// Input validation.
	if ctx == nil {
		return GetResult{}, fmt.Errorf("%w: nil context", ErrInvalidArgument)
	}
	if strings.TrimSpace(req.Path) == "" {
		return GetResult{}, fmt.Errorf("%w: empty path", ErrInvalidArgument)
	}
	if err := k.beginOp(); err != nil {
		return GetResult{}, err
	}
	defer k.endOp()

	cfg := k.getConfig()
	cls, err := scope.LoadClassifier(cfg.Path, cfg.MetaFiles)
	if err != nil {
		return GetResult{}, wrapScopeErr(err)
	}

	normRel, err := scope.NormalizeRelPath(req.Path)
	if err != nil {
		return GetResult{}, wrapScopeErr(err)
	}

	lexClass, err := cls.ClassifyPath(normRel, false)
	if err != nil {
		return GetResult{}, wrapScopeErr(err)
	}
	if lexClass == scope.ClassIgnored {
		return GetResult{}, fmt.Errorf("%w: %s", ErrIgnored, normRel)
	}
	if lexClass == scope.ClassMeta {
		return GetResult{}, fmt.Errorf("%w: %s", ErrMetaFile, normRel)
	}

	resolved, err := cls.Resolve(normRel)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return GetResult{}, fmt.Errorf("%w: %s", ErrNotFound, normRel)
		}
		return GetResult{}, wrapScopeErr(err)
	}
	if resolved.Class == scope.ClassIgnored {
		return GetResult{}, fmt.Errorf("%w: %s", ErrIgnored, normRel)
	}
	if resolved.Class == scope.ClassMeta {
		return GetResult{}, fmt.Errorf("%w: %s", ErrMetaFile, normRel)
	}

	if !strings.EqualFold(filepath.Ext(resolved.RelPath), ".md") || !strings.EqualFold(filepath.Ext(resolved.TargetRelPath), ".md") {
		return GetResult{}, fmt.Errorf("%w: only .md documents are readable via get: %s", ErrInvalidArgument, normRel)
	}

	// Stat before Open so FIFOs/devices cannot block.
	st, err := os.Stat(resolved.AbsPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return GetResult{}, fmt.Errorf("%w: %s", ErrNotFound, normRel)
		}
		return GetResult{}, fmt.Errorf("kb: stat %q: %w", normRel, err)
	}
	if !st.Mode().IsRegular() {
		return GetResult{}, fmt.Errorf("%w: path is not a regular file: %s", ErrInvalidArgument, normRel)
	}

	data, err := readRegularFile(resolved.AbsPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return GetResult{}, fmt.Errorf("%w: %s", ErrNotFound, normRel)
		}
		return GetResult{}, fmt.Errorf("kb: read %q: %w", normRel, err)
	}

	lines := markdown.SplitLines(data)
	totalLines := len(lines)
	startLine, endLine, content, err := sliceLines(lines, req.StartLine, req.EndLine)
	if err != nil {
		return GetResult{}, err
	}

	diskHash := contentHash(data)
	parsed := markdown.Parse(resolved.RelPath, data)

	attachments := make([]AttachmentInfo, 0, len(parsed.Attachments))
	for _, att := range parsed.Attachments {
		info := AttachmentInfo{
			TargetPath:  att.TargetPath,
			RawTarget:   att.RawTarget,
			Text:        att.Text,
			Line:        att.Line,
			ContextLine: att.ContextLine,
			IsImage:     att.IsImage,
		}
		if res, rerr := cls.Resolve(att.TargetPath); rerr == nil {
			if ast, serr := os.Stat(res.AbsPath); serr == nil && ast.Mode().IsRegular() {
				info.Exists = true
				info.HostPath = k.mapper.Map(res.AbsPath)
			}
		}
		attachments = append(attachments, info)
	}

	snap, err := k.store.getSnapshot(ctx, resolved.RelPath)
	if err != nil {
		return GetResult{}, err
	}

	stale := true
	if snap.found {
		stale = snap.contentHash != diskHash
	}

	return GetResult{
		KB:          cfg.Name,
		Path:        resolved.RelPath,
		HostPath:    k.mapper.Map(resolved.AbsPath),
		Title:       parsed.Title,
		Content:     content,
		StartLine:   startLine,
		EndLine:     endLine,
		TotalLines:  totalLines,
		Stale:       stale,
		Links:       snap.links,
		Backlinks:   snap.backlinks,
		Attachments: attachments,
	}, nil
}

func (k *KB) status(ctx context.Context) (StatusResult, error) {
	if ctx == nil {
		return StatusResult{}, fmt.Errorf("%w: nil context", ErrInvalidArgument)
	}
	if err := k.beginOp(); err != nil {
		return StatusResult{}, err
	}
	defer k.endOp()

	cfg := k.getConfig()
	cls, err := scope.LoadClassifier(cfg.Path, cfg.MetaFiles)
	if err != nil {
		return StatusResult{}, wrapScopeErr(err)
	}

	base, err := k.store.statusBaseline(ctx)
	if err != nil {
		return StatusResult{}, err
	}

	added := make([]string, 0)
	modified := make([]string, 0)
	deleted := make([]string, 0)
	seen := make(map[string]struct{}, len(base.files))

	root := cls.Root()
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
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
			info, err = os.Stat(res.AbsPath)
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

		seen[rel] = struct{}{}
		prev, ok := base.files[rel]
		if !ok {
			added = append(added, rel)
			return nil
		}
		if info.ModTime().UnixNano() != prev.mtimeNano || info.Size() != prev.size {
			modified = append(modified, rel)
		}
		return nil
	})
	if err != nil {
		return StatusResult{}, err
	}

	for rel := range base.files {
		if _, ok := seen[rel]; !ok {
			deleted = append(deleted, rel)
		}
	}
	slices.Sort(added)
	slices.Sort(modified)
	slices.Sort(deleted)

	var embHealth, rerHealth infer.HealthStatus
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		embHealth = k.embedder.Health(ctx)
	}()
	go func() {
		defer wg.Done()
		rerHealth = k.reranker.Health(ctx)
	}()
	wg.Wait()

	needsFullReembed := k.embedder.Enabled() && base.chunkCount > 0 &&
		(base.vectorDim <= 0 || base.missingVectorCount > 0 || base.embedFingerprint != k.embedder.Fingerprint())

	return StatusResult{
		KB:               cfg.Name,
		RootPath:         root,
		HostPath:         k.mapper.Map(root),
		IndexedDocs:      base.docCount,
		IndexedChunks:    base.chunkCount,
		LastSyncedAt:     base.lastSyncedAt,
		NeedsFullReembed: needsFullReembed,
		Pending: PendingChanges{
			Added:    added,
			Modified: modified,
			Deleted:  deleted,
			Total:    len(added) + len(modified) + len(deleted),
		},
		Embedder: embHealth,
		Reranker: rerHealth,
	}, nil
}

func (k *KB) prepareConfigUpdate(ctx context.Context, cfg config.KBConfig) (*PreparedConfigUpdate, error) {
	// Input validation.
	if ctx == nil {
		return nil, fmt.Errorf("%w: nil context", ErrInvalidArgument)
	}
	if err := k.beginOp(); err != nil {
		return nil, err
	}
	defer k.endOp()

	cur := k.getConfig()
	if cfg.Name != cur.Name {
		return nil, fmt.Errorf("%w: cannot change KB name from %q to %q", ErrInvalidArgument, cur.Name, cfg.Name)
	}
	canonPath, err := canonicalizeDir(cfg.Path)
	if err != nil || canonPath != cur.Path {
		return nil, fmt.Errorf("%w: cannot change KB root path from %q to %q", ErrRootMismatch, cur.Path, cfg.Path)
	}

	validated, err := config.ValidateKBsConfig(config.KBsConfig{KBs: []config.KBConfig{{
		Name:      cur.Name,
		Path:      cur.Path,
		Summary:   cfg.Summary,
		MetaFiles: cfg.MetaFiles,
	}}}, "")
	if err != nil {
		return nil, err
	}
	newCfg := cloneKBConfig(validated.KBs[0])

	cls, err := scope.LoadClassifier(cur.Path, newCfg.MetaFiles)
	if err != nil {
		return nil, wrapScopeErr(err)
	}
	return &PreparedConfigUpdate{
		target:  k,
		cfg:     newCfg,
		scopeFP: cls.ContentScopeFingerprint(),
	}, nil
}

func (k *KB) applyConfigUpdate(p *PreparedConfigUpdate) (UpdateResult, error) {
	// Input validation.
	if p == nil || p.target != k {
		return UpdateResult{}, fmt.Errorf("%w: invalid prepared config update", ErrInvalidArgument)
	}
	if err := k.beginOp(); err != nil {
		return UpdateResult{}, err
	}
	defer k.endOp()

	k.commitMu.Lock()
	defer k.commitMu.Unlock()

	k.mu.Lock()
	defer k.mu.Unlock()
	if k.closed {
		return UpdateResult{}, ErrClosed
	}

	contentScopeChanged := !slices.Equal(k.cfg.MetaFiles, p.cfg.MetaFiles) || k.scopeFP != p.scopeFP
	k.cfg = cloneKBConfig(p.cfg)
	k.scopeFP = p.scopeFP
	if contentScopeChanged {
		k.scopeGen++
	}
	return UpdateResult{ContentScopeChanged: contentScopeChanged}, nil
}

func (k *KB) updateConfig(ctx context.Context, cfg config.KBConfig) (UpdateResult, error) {
	prepared, err := k.prepareConfigUpdate(ctx, cfg)
	if err != nil {
		return UpdateResult{}, err
	}
	return k.applyConfigUpdate(prepared)
}

func (k *KB) close() error {
	var first bool
	k.closeOnce.Do(func() {
		first = true

		k.mu.Lock()
		k.closed = true
		close(k.closeCh)
		k.syncCancelMu.Lock()
		cancel := k.activeSyncCancel
		k.syncCancelMu.Unlock()
		k.mu.Unlock()

		if cancel != nil {
			cancel()
		}
		k.inFlight.Wait()

		k.searchMu.Lock()
		k.searchData = nil
		k.searchLoaded = false
		k.searchMu.Unlock()

		k.closeErr = k.store.close()
		close(k.closeDone)
	})
	<-k.closeDone
	if first {
		return k.closeErr
	}
	return nil
}

func sliceLines(lines []string, startPtr, endPtr *int) (startLine, endLine int, content string, err error) {
	total := len(lines)
	if total == 0 {
		if startPtr != nil || endPtr != nil {
			return 0, 0, "", fmt.Errorf("%w: document is empty (0 lines)", ErrInvalidRange)
		}
		return 0, 0, "", nil
	}

	startLine = 1
	if startPtr != nil {
		startLine = *startPtr
	}
	endLine = total
	if endPtr != nil {
		endLine = *endPtr
	}
	if startLine < 1 || endLine < 1 || startLine > endLine || startLine > total || endLine > total {
		return 0, 0, "", fmt.Errorf("%w: requested [%d,%d] for %d-line document", ErrInvalidRange, startLine, endLine, total)
	}
	return startLine, endLine, strings.Join(lines[startLine-1:endLine], "\n"), nil
}

func readRegularFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: not a regular file", ErrInvalidArgument)
	}
	return io.ReadAll(f)
}

func readRegularFileBounded(path string, maxBytes int) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: not a regular file", ErrInvalidArgument)
	}

	limit := int64(maxBytes) + 1
	if limit < 1 {
		limit = 1
	}
	data, err := io.ReadAll(io.LimitReader(f, limit))
	if err != nil {
		return nil, err
	}
	if len(data) > maxBytes {
		return nil, fmt.Errorf("%w: total meta_files size exceeds %d bytes", ErrInvalidArgument, maxMetaTotalBytes)
	}
	return data, nil
}

func canonicalizeDir(dir string) (string, error) {
	if strings.TrimSpace(dir) == "" {
		return "", fmt.Errorf("empty path")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	canon, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(canon)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("not a directory: %s", canon)
	}
	return canon, nil
}

func cloneKBConfig(cfg config.KBConfig) config.KBConfig {
	out := cfg
	if cfg.MetaFiles != nil {
		out.MetaFiles = make([]string, len(cfg.MetaFiles))
		copy(out.MetaFiles, cfg.MetaFiles)
	}
	return out
}

func contentHash(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func wrapScopeErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, scope.ErrPathEscape) {
		return fmt.Errorf("%w: %w", ErrPathEscape, err)
	}
	return err
}
