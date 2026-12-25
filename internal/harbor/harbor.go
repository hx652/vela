package harbor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"

	"github.com/hx652/vela/internal/config"
	"github.com/hx652/vela/internal/infer"
	"github.com/hx652/vela/internal/kb"
)

type rosterEntry struct {
	kb      *kb.KB
	path    string
	summary string
	scope   kb.ContentScope
}

func cloneStrings(src []string) []string {
	out := make([]string, len(src))
	copy(out, src)
	return out
}

func sameStringSlice(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func sameStringSet(a, b []string) bool {
	if len(a) == 0 && len(b) == 0 {
		return true
	}
	setA := make(map[string]struct{}, len(a))
	for _, s := range a {
		setA[s] = struct{}{}
	}
	setB := make(map[string]struct{}, len(b))
	for _, s := range b {
		setB[s] = struct{}{}
	}
	if len(setA) != len(setB) {
		return false
	}
	for s := range setA {
		if _, ok := setB[s]; !ok {
			return false
		}
	}
	return true
}

type roster struct {
	entries map[string]rosterEntry
	ordered []string
}

func buildRoster(entries map[string]rosterEntry) *roster {
	ordered := make([]string, 0, len(entries))
	for name := range entries {
		ordered = append(ordered, name)
	}
	sort.Strings(ordered)
	return &roster{
		entries: entries,
		ordered: ordered,
	}
}

var emptyRoster = buildRoster(map[string]rosterEntry{})

type harborImpl struct {
	serverCfg   config.ServerConfig
	inferClient infer.Client

	roster atomic.Pointer[roster]
	closed atomic.Bool

	// gate serializes Reload and Close while honoring caller ctx cancellation.
	gate chan struct{}

	// Protected by gate: monotonic publication generation (starts at 1 for New,
	// increments on each successful Reload publication).
	pubGen uint64

	// Protected by gate: KBs whose Close or CloseAndRemove timed out and need retry.
	// pendingRemovals is keyed by clean DB path to reserve the path until cleanup finishes.
	pendingCloses   []*kb.KB
	pendingRemovals map[string]*kb.KB
}

func newHarborImpl(serverCfg config.ServerConfig, inferClient infer.Client) (*harborImpl, error) {
	// Input validation.
	if strings.TrimSpace(serverCfg.IndexDir) == "" {
		return nil, fmt.Errorf("%w: index_dir is required", ErrInvalidConfig)
	}
	if strings.TrimSpace(serverCfg.KBsFile) == "" {
		return nil, fmt.Errorf("%w: kbs_file is required", ErrInvalidConfig)
	}
	if inferClient == nil {
		return nil, fmt.Errorf("%w: infer client is required", ErrInvalidConfig)
	}

	kbsCfg, err := config.LoadKBs(serverCfg.KBsFile)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(serverCfg.IndexDir, 0o755); err != nil {
		return nil, fmt.Errorf("harbor: create index dir %q: %w", serverCfg.IndexDir, err)
	}

	entries := make(map[string]rosterEntry, len(kbsCfg.KBs))
	opened := make([]*kb.KB, 0, len(kbsCfg.KBs))
	closeOpened := func() {
		for _, okb := range opened {
			_ = okb.Close(context.Background())
		}
	}
	for _, e := range kbsCfg.KBs {
		k, err := openKB(serverCfg, inferClient, e)
		if err != nil {
			closeOpened()
			return nil, fmt.Errorf("harbor: open kb %q: %w", e.Name, err)
		}
		opened = append(opened, k)
		entries[e.Name] = rosterEntry{
			kb:      k,
			path:    e.Path,
			summary: e.Summary,
			scope: kb.ContentScope{
				Generation: 1,
				MetaFiles:  cloneStrings(e.MetaFiles),
			},
		}
	}

	for _, e := range kbsCfg.KBs {
		entry := entries[e.Name]
		if err := entry.kb.ValidateMeta(context.Background(), entry.scope); err != nil {
			closeOpened()
			return nil, fmt.Errorf("%w: kb %q: %w", ErrInvalidConfig, e.Name, err)
		}
	}

	h := &harborImpl{
		serverCfg:       serverCfg,
		inferClient:     inferClient,
		gate:            make(chan struct{}, 1),
		pubGen:          1,
		pendingRemovals: make(map[string]*kb.KB),
	}
	h.roster.Store(buildRoster(entries))
	return h, nil
}

func kbDBPath(indexDir, name string) string {
	return filepath.Clean(filepath.Join(indexDir, name+".db"))
}

func openKB(serverCfg config.ServerConfig, inferClient infer.Client, e config.KBEntry) (*kb.KB, error) {
	hostRoot, _ := config.MapToHostPath(serverCfg.PathMappings, e.Path)
	dbPath := kbDBPath(serverCfg.IndexDir, e.Name)
	return kb.Open(kb.Options{
		Name:         e.Name,
		RootPath:     e.Path,
		HostRootPath: hostRoot,
		DBPath:       dbPath,
		Infer:        inferClient,
	})
}

func (h *harborImpl) acquireGate(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case h.gate <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (h *harborImpl) releaseGate() {
	<-h.gate
}

func (h *harborImpl) lookup(kbName string) (rosterEntry, error) {
	if h.closed.Load() {
		return rosterEntry{}, ErrClosed
	}
	r := h.roster.Load()
	entry, ok := r.entries[kbName]
	if !ok {
		if h.closed.Load() {
			return rosterEntry{}, ErrClosed
		}
		return rosterEntry{}, fmt.Errorf("%w: %s", ErrKBNotFound, kbName)
	}
	return entry, nil
}

func (h *harborImpl) translateErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, kb.ErrClosed) {
		if h.closed.Load() {
			return ErrClosed
		}
		return ErrKBNotFound
	}
	return err
}

func (h *harborImpl) listKBs() []KBSummary {
	if h.closed.Load() {
		return []KBSummary{}
	}
	r := h.roster.Load()
	out := make([]KBSummary, 0, len(r.ordered))
	for _, name := range r.ordered {
		entry := r.entries[name]
		meta := entry.kb.Meta()
		out = append(out, KBSummary{
			Name:      meta.Name,
			Summary:   entry.summary,
			HostPath:  meta.HostPath,
			DocCount:  meta.DocCount,
			LastSync:  meta.LastSync,
			MetaFiles: cloneStrings(entry.scope.MetaFiles),
		})
	}
	return out
}

func (h *harborImpl) health(_ context.Context) HealthResult {
	if h.closed.Load() {
		return HealthResult{Status: "closed", KBCount: 0}
	}
	r := h.roster.Load()
	return HealthResult{Status: "ok", KBCount: len(r.entries)}
}

func (h *harborImpl) reload(ctx context.Context) (*ReloadReport, error) {
	if err := h.acquireGate(ctx); err != nil {
		return nil, err
	}
	defer h.releaseGate()

	if h.closed.Load() {
		return nil, ErrClosed
	}

	kbsCfg, err := config.LoadKBs(h.serverCfg.KBsFile)
	if err != nil {
		return nil, err
	}

	cur := h.roster.Load()

	// Upfront validation: reject same-name path changes before staging any KB.
	for _, ne := range kbsCfg.KBs {
		if old, exists := cur.entries[ne.Name]; exists && old.path != ne.Path {
			return nil, fmt.Errorf(
				"%w: kb %q path changed from %q to %q; remove the kb and reload first, then re-add with the new path",
				ErrInvalidConfig, ne.Name, old.path, ne.Path,
			)
		}
	}

	// Drain any deferred removal reserving a DB path we are about to reopen so
	// no colliding handle is opened and Harbor.Close can never delete a replacement DB.
	for _, ne := range kbsCfg.KBs {
		if _, exists := cur.entries[ne.Name]; exists {
			continue
		}
		dbPath := kbDBPath(h.serverCfg.IndexDir, ne.Name)
		if pendingKB, reserved := h.pendingRemovals[dbPath]; reserved {
			if err := pendingKB.CloseAndRemove(ctx); err != nil {
				return nil, fmt.Errorf("harbor: pending removal for kb %q not finished: %w", ne.Name, err)
			}
			delete(h.pendingRemovals, dbPath)
		}
	}

	nextGen := h.pubGen + 1
	report := &ReloadReport{
		Added:               []string{},
		Updated:             []string{},
		Removed:             []string{},
		Unchanged:           []string{},
		ContentScopeChanged: []string{},
	}
	newEntries := make(map[string]rosterEntry, len(kbsCfg.KBs))
	type stagedKB struct {
		kb            *kb.KB
		dbPath        string
		existedBefore bool
	}
	staged := make([]stagedKB, 0)
	rollbackStaged := func() {
		for _, sk := range staged {
			if !sk.existedBefore {
				_ = sk.kb.CloseAndRemove(context.Background())
			} else {
				_ = sk.kb.Close(context.Background())
			}
		}
	}

	for _, ne := range kbsCfg.KBs {
		if old, exists := cur.entries[ne.Name]; exists {
			orderChanged := !sameStringSlice(old.scope.MetaFiles, ne.MetaFiles)
			summaryChanged := old.summary != ne.Summary
			if !summaryChanged && !orderChanged {
				newEntries[ne.Name] = old
				report.Unchanged = append(report.Unchanged, ne.Name)
			} else {
				scope := old.scope
				if orderChanged {
					scope = kb.ContentScope{
						Generation: nextGen,
						MetaFiles:  cloneStrings(ne.MetaFiles),
					}
					if !sameStringSet(old.scope.MetaFiles, ne.MetaFiles) {
						report.ContentScopeChanged = append(report.ContentScopeChanged, ne.Name)
					}
				}
				newEntries[ne.Name] = rosterEntry{
					kb:      old.kb,
					path:    old.path,
					summary: ne.Summary,
					scope:   scope,
				}
				report.Updated = append(report.Updated, ne.Name)
			}
			continue
		}

		dbPath := kbDBPath(h.serverCfg.IndexDir, ne.Name)
		_, statErr := os.Stat(dbPath)
		existedBefore := statErr == nil || !errors.Is(statErr, os.ErrNotExist)

		k, err := openKB(h.serverCfg, h.inferClient, ne)
		if err != nil {
			rollbackStaged()
			return nil, fmt.Errorf("harbor: open kb %q: %w", ne.Name, err)
		}
		staged = append(staged, stagedKB{
			kb:            k,
			dbPath:        dbPath,
			existedBefore: existedBefore,
		})
		newEntries[ne.Name] = rosterEntry{
			kb:      k,
			path:    ne.Path,
			summary: ne.Summary,
			scope: kb.ContentScope{
				Generation: nextGen,
				MetaFiles:  cloneStrings(ne.MetaFiles),
			},
		}
		report.Added = append(report.Added, ne.Name)
	}

	// Validate metadata files for every KB in the target roster (including
	// unchanged KBs) before publishing.
	if err := ctx.Err(); err != nil {
		rollbackStaged()
		return nil, err
	}
	for _, ne := range kbsCfg.KBs {
		entry := newEntries[ne.Name]
		if err := entry.kb.ValidateMeta(ctx, entry.scope); err != nil {
			rollbackStaged()
			if ctxErr := ctx.Err(); ctxErr != nil && errors.Is(err, ctxErr) {
				return nil, ctxErr
			}
			return nil, fmt.Errorf("%w: kb %q: %w", ErrInvalidConfig, ne.Name, err)
		}
	}
	if err := ctx.Err(); err != nil {
		rollbackStaged()
		return nil, err
	}

	type removedKB struct {
		kb     *kb.KB
		dbPath string
	}
	removedKBs := make([]removedKB, 0)
	for _, name := range cur.ordered {
		if _, kept := newEntries[name]; !kept {
			report.Removed = append(report.Removed, name)
			removedKBs = append(removedKBs, removedKB{
				kb:     cur.entries[name].kb,
				dbPath: kbDBPath(h.serverCfg.IndexDir, name),
			})
		}
	}

	sort.Strings(report.Added)
	sort.Strings(report.Updated)
	sort.Strings(report.Removed)
	sort.Strings(report.Unchanged)
	sort.Strings(report.ContentScopeChanged)

	// Publish new roster atomically before draining and removing delisted KBs.
	h.pubGen = nextGen
	h.roster.Store(buildRoster(newEntries))

	var cleanupErrs []error
	for _, rk := range removedKBs {
		if err := rk.kb.CloseAndRemove(ctx); err != nil {
			h.pendingRemovals[rk.dbPath] = rk.kb
			cleanupErrs = append(cleanupErrs, err)
		}
	}

	return report, errors.Join(cleanupErrs...)
}

func (h *harborImpl) list(ctx context.Context, kbName string, req ListRequest) (ListResult, error) {
	if h.closed.Load() {
		return ListResult{}, ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return ListResult{}, err
	}
	entry, err := h.lookup(kbName)
	if err != nil {
		return ListResult{}, err
	}
	res, err := entry.kb.List(req)
	if err != nil {
		return ListResult{}, h.translateErr(err)
	}
	return res, nil
}

func (h *harborImpl) search(ctx context.Context, kbName string, req SearchRequest) (SearchResult, error) {
	entry, err := h.lookup(kbName)
	if err != nil {
		return SearchResult{}, err
	}
	res, err := entry.kb.Search(ctx, req)
	if err != nil {
		return SearchResult{}, h.translateErr(err)
	}
	return res, nil
}

func (h *harborImpl) getMeta(ctx context.Context, kbName string) (GetMetaResult, error) {
	entry, err := h.lookup(kbName)
	if err != nil {
		return GetMetaResult{}, err
	}
	res, err := entry.kb.GetMeta(ctx, entry.scope)
	if err != nil {
		return GetMetaResult{}, h.translateErr(err)
	}
	return res, nil
}

func (h *harborImpl) get(ctx context.Context, kbName string, req GetRequest) (GetResult, error) {
	entry, err := h.lookup(kbName)
	if err != nil {
		return GetResult{}, err
	}
	res, err := entry.kb.Get(ctx, req, entry.scope)
	if err != nil {
		return GetResult{}, h.translateErr(err)
	}
	return res, nil
}

func (h *harborImpl) status(ctx context.Context, kbName string) (StatusResult, error) {
	entry, err := h.lookup(kbName)
	if err != nil {
		return StatusResult{}, err
	}
	res, err := entry.kb.Status(ctx, entry.scope)
	if err != nil {
		return StatusResult{}, h.translateErr(err)
	}
	return StatusResult{
		StatusResult: res,
		Summary:      entry.summary,
		MetaFiles:    cloneStrings(entry.scope.MetaFiles),
	}, nil
}

func (h *harborImpl) sync(ctx context.Context, kbName string, opts SyncOptions) (SyncResult, error) {
	entry, err := h.lookup(kbName)
	if err != nil {
		return SyncResult{}, err
	}
	res, err := entry.kb.Sync(ctx, opts, entry.scope)
	if err != nil {
		return SyncResult{}, h.translateErr(err)
	}
	return res, nil
}

func (h *harborImpl) close(ctx context.Context) error {
	if err := h.acquireGate(ctx); err != nil {
		return err
	}
	defer h.releaseGate()

	h.closed.Store(true)
	old := h.roster.Swap(emptyRoster)

	toClose := append(h.pendingCloses, make([]*kb.KB, 0, len(old.ordered))...)
	for _, name := range old.ordered {
		toClose = append(toClose, old.entries[name].kb)
	}

	var errs []error
	var stillPendingCloses []*kb.KB
	for _, k := range toClose {
		if err := k.Close(ctx); err != nil {
			stillPendingCloses = append(stillPendingCloses, k)
			errs = append(errs, err)
		}
	}
	h.pendingCloses = stillPendingCloses

	pendingPaths := make([]string, 0, len(h.pendingRemovals))
	for dbPath := range h.pendingRemovals {
		pendingPaths = append(pendingPaths, dbPath)
	}
	sort.Strings(pendingPaths)
	for _, dbPath := range pendingPaths {
		rk := h.pendingRemovals[dbPath]
		if err := rk.CloseAndRemove(ctx); err != nil {
			errs = append(errs, err)
		} else {
			delete(h.pendingRemovals, dbPath)
		}
	}

	return errors.Join(errs...)
}
