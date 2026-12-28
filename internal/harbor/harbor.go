package harbor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"

	"github.com/hx652/vela/internal/config"
	"github.com/hx652/vela/internal/kb"
	"github.com/hx652/vela/internal/retrieval"
	"github.com/hx652/vela/internal/scope"
)

// roster and rosterEntry are immutable after publication via Harbor.roster.
type roster struct {
	order   []string
	entries map[string]*rosterEntry
}

type rosterEntry struct {
	name      string
	rootPath  string
	summary   string
	metaFiles []string
	kb        *kb.KB
}

type reloadPlan struct {
	removed         []*rosterEntry
	added           []config.KBConfig
	sameRootUpdated []sameRootUpdate
	replaced        []rootReplacement
	unchanged       map[string]*rosterEntry
	newOrder        []string
}

type sameRootUpdate struct {
	old *rosterEntry
	cfg config.KBConfig
}

type rootReplacement struct {
	old *rosterEntry
	cfg config.KBConfig
}

type preparedUpdate struct {
	old      *rosterEntry
	cfg      config.KBConfig
	prepared *kb.PreparedConfigUpdate
}

type pendingCleanup struct {
	name        string
	kb          *kb.KB // nil once Close has been attempted (succeeded or failed)
	dbPath      string
	closeFailed bool
	closeErr    error
}

type openedKB struct {
	name      string
	dbPath    string
	isNewFile bool
	kb        *kb.KB
}

func (p *reloadPlan) hasChanges() bool {
	return len(p.removed) > 0 || len(p.added) > 0 || len(p.sameRootUpdated) > 0 || len(p.replaced) > 0
}

func openHarbor(ctx context.Context, opts Options) (*Harbor, error) {
	// Input validation.
	if ctx == nil {
		return nil, errors.New("harbor: nil context")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if opts.ServerConfig.IndexDir == "" {
		return nil, fmt.Errorf("%w: index_dir must not be empty", config.ErrInvalidConfig)
	}
	if opts.KBsConfigPath == "" {
		return nil, fmt.Errorf("%w: kbs config path must not be empty", config.ErrInvalidConfig)
	}

	mapper, err := config.NewHostPathMapper(opts.ServerConfig.HostPathMap)
	if err != nil {
		return nil, err
	}
	kbsCfg, err := config.LoadKBsConfig(opts.KBsConfigPath)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(opts.ServerConfig.IndexDir, 0o755); err != nil {
		return nil, fmt.Errorf("harbor: create index dir %q: %w", opts.ServerConfig.IndexDir, err)
	}

	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}

	h := &Harbor{
		serverCfg:       opts.ServerConfig,
		kbsConfigPath:   opts.KBsConfigPath,
		hostPathMapper:  mapper,
		embedder:        opts.Embedder,
		reranker:        opts.Reranker,
		logger:          logger,
		pendingCleanups: make(map[string]pendingCleanup),
	}

	entries := make(map[string]*rosterEntry, len(kbsCfg.KBs))
	order := make([]string, 0, len(kbsCfg.KBs))
	opened := make([]*kb.KB, 0, len(kbsCfg.KBs))

	for _, kbCfg := range kbsCfg.KBs {
		handle, err := h.openKB(ctx, kbCfg)
		if err != nil {
			for _, prev := range opened {
				_ = prev.Close()
			}
			return nil, fmt.Errorf("harbor: open kb %q: %w", kbCfg.Name, err)
		}
		opened = append(opened, handle)
		order = append(order, kbCfg.Name)
		entries[kbCfg.Name] = newRosterEntry(kbCfg, handle)
	}

	h.roster.Store(&roster{
		order:   order,
		entries: entries,
	})
	return h, nil
}

func (h *Harbor) openKB(ctx context.Context, cfg config.KBConfig) (*kb.KB, error) {
	return kb.Open(ctx, kb.OpenOptions{
		Config:         cfg,
		DBPath:         h.dbPath(cfg.Name),
		Embedder:       h.embedder,
		Reranker:       h.reranker,
		HostPathMapper: h.hostPathMapper,
		Logger:         h.logger,
	})
}

func (h *Harbor) dbPath(kbName string) string {
	return filepath.Join(h.serverCfg.IndexDir, kbName+".db")
}

func (h *Harbor) activeRoster() (*roster, error) {
	if h.closed.Load() {
		return nil, ErrClosed
	}
	r := h.roster.Load()
	if r == nil {
		return nil, ErrClosed
	}
	return r, nil
}

func (h *Harbor) lookupKB(ctx context.Context, kbName string) (*kb.KB, error) {
	if ctx == nil {
		return nil, errors.New("harbor: nil context")
	}
	r, err := h.activeRoster()
	if err != nil {
		return nil, err
	}
	entry, ok := r.entries[kbName]
	if !ok {
		return nil, fmt.Errorf("%w: %q (call list_kbs to discover available knowledge bases)", ErrUnknownKB, kbName)
	}
	return entry.kb, nil
}

func (h *Harbor) listKBs(ctx context.Context) (ListKBsResult, error) {
	if ctx == nil {
		return ListKBsResult{}, errors.New("harbor: nil context")
	}
	for {
		r, err := h.activeRoster()
		if err != nil {
			return ListKBsResult{}, err
		}
		kbs := make([]KBSummary, 0, len(r.order))
		retry := false
		for _, name := range r.order {
			entry := r.entries[name]
			count, err := entry.kb.DocCount(ctx)
			if err != nil {
				if errors.Is(err, kb.ErrClosed) {
					if h.closed.Load() {
						return ListKBsResult{}, ErrClosed
					}
					retry = true
					break
				}
				return ListKBsResult{}, err
			}
			kbs = append(kbs, KBSummary{
				Name:      entry.name,
				Summary:   entry.summary,
				DocCount:  count,
				MetaFiles: cloneStrings(entry.metaFiles),
			})
		}
		if !retry {
			return ListKBsResult{KBs: kbs}, nil
		}
		if h.roster.Load() == r {
			if h.closed.Load() {
				return ListKBsResult{}, ErrClosed
			}
			return ListKBsResult{}, kb.ErrClosed
		}
	}
}

func (h *Harbor) getMeta(ctx context.Context, kbName string) (kb.MetaResult, error) {
	handle, err := h.lookupKB(ctx, kbName)
	if err != nil {
		return kb.MetaResult{}, err
	}
	return handle.GetMeta(ctx)
}

func (h *Harbor) list(ctx context.Context, kbName string, req kb.ListRequest) (kb.ListResult, error) {
	handle, err := h.lookupKB(ctx, kbName)
	if err != nil {
		return kb.ListResult{}, err
	}
	return handle.List(ctx, req)
}

func (h *Harbor) search(ctx context.Context, kbName string, req retrieval.SearchRequest) (retrieval.SearchResult, error) {
	handle, err := h.lookupKB(ctx, kbName)
	if err != nil {
		return retrieval.SearchResult{}, err
	}
	return handle.Search(ctx, req)
}

func (h *Harbor) get(ctx context.Context, kbName string, req kb.GetRequest) (kb.GetResult, error) {
	handle, err := h.lookupKB(ctx, kbName)
	if err != nil {
		return kb.GetResult{}, err
	}
	return handle.Get(ctx, req)
}

func (h *Harbor) status(ctx context.Context, kbName string) (kb.StatusResult, error) {
	handle, err := h.lookupKB(ctx, kbName)
	if err != nil {
		return kb.StatusResult{}, err
	}
	return handle.Status(ctx)
}

func (h *Harbor) sync(ctx context.Context, kbName string, opts kb.SyncOptions) (kb.SyncResult, error) {
	handle, err := h.lookupKB(ctx, kbName)
	if err != nil {
		return kb.SyncResult{}, err
	}
	return handle.Sync(ctx, opts)
}

func (h *Harbor) reload(ctx context.Context) (ReloadResult, error) {
	if ctx == nil {
		return ReloadResult{}, errors.New("harbor: nil context")
	}

	h.reloadMu.Lock()
	defer h.reloadMu.Unlock()

	if h.closed.Load() {
		return ReloadResult{}, ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return ReloadResult{}, err
	}

	oldRoster := h.roster.Load()
	if oldRoster == nil {
		return ReloadResult{}, ErrClosed
	}

	// Phase 1: pre-publish validation and preparation. Any failure here leaves
	// the active roster untouched and never wraps ErrReloadCleanup.
	newCfg, err := config.LoadKBsConfig(h.kbsConfigPath)
	if err != nil {
		return ReloadResult{}, err
	}

	plan := buildReloadPlan(oldRoster, newCfg)
	if !plan.hasChanges() {
		if !slices.Equal(oldRoster.order, plan.newOrder) {
			h.roster.Store(buildRosterFromEntries(plan.newOrder, plan.unchanged))
		}
		if errs := h.retryPendingCleanups(nil); len(errs) > 0 {
			return emptyReloadResult(), fmt.Errorf("%w: %w", ErrReloadCleanup, errors.Join(errs...))
		}
		return emptyReloadResult(), nil
	}

	// Validate .velaignore vs meta_files for all added and replaced KBs and
	// prepare all same-root updates before retrying cleanups, opening any DBs,
	// or mutating any live KBs.
	for _, cfg := range plan.added {
		if _, err := scope.LoadClassifier(cfg.Path, cfg.MetaFiles); err != nil {
			return ReloadResult{}, fmt.Errorf("harbor: validate kb %q scope: %w", cfg.Name, err)
		}
	}
	preparedUpdates := make([]preparedUpdate, 0, len(plan.sameRootUpdated))
	for _, upd := range plan.sameRootUpdated {
		prepared, err := upd.old.kb.PrepareConfigUpdate(ctx, upd.cfg)
		if err != nil {
			return ReloadResult{}, fmt.Errorf("harbor: prepare kb %q update: %w", upd.cfg.Name, err)
		}
		preparedUpdates = append(preparedUpdates, preparedUpdate{
			old:      upd.old,
			cfg:      upd.cfg,
			prepared: prepared,
		})
	}
	for _, rep := range plan.replaced {
		if _, err := scope.LoadClassifier(rep.cfg.Path, rep.cfg.MetaFiles); err != nil {
			return ReloadResult{}, fmt.Errorf("harbor: validate kb %q scope: %w", rep.cfg.Name, err)
		}
	}

	// Retry any pending cleanups for KBs being re-added before opening fresh
	// DBs; if cleanup still fails, refuse to reuse the dirty storage location.
	triedCleanups := make(map[string]bool)
	var blockedCleanupErrs []error
	for _, cfg := range plan.added {
		if _, pending := h.pendingCleanups[cfg.Name]; !pending {
			continue
		}
		triedCleanups[cfg.Name] = true
		if err := h.retryPendingCleanup(cfg.Name); err != nil {
			blockedCleanupErrs = append(blockedCleanupErrs, err)
		}
	}
	if len(blockedCleanupErrs) > 0 {
		return emptyReloadResult(), fmt.Errorf("%w: %w", ErrReloadCleanup, errors.Join(blockedCleanupErrs...))
	}

	if len(plan.added) > 0 {
		if err := os.MkdirAll(h.serverCfg.IndexDir, 0o755); err != nil {
			return ReloadResult{}, fmt.Errorf("harbor: create index dir %q: %w", h.serverCfg.IndexDir, err)
		}
	}

	openedAdded := make([]openedKB, 0, len(plan.added))
	addedEntries := make(map[string]*rosterEntry, len(plan.added))
	for _, cfg := range plan.added {
		dbPath := h.dbPath(cfg.Name)
		isNewFile := !fileExists(dbPath)
		handle, err := h.openKB(ctx, cfg)
		if err != nil {
			h.rollbackOpened(openedAdded)
			return ReloadResult{}, fmt.Errorf("harbor: open added kb %q: %w", cfg.Name, err)
		}
		openedAdded = append(openedAdded, openedKB{
			name:      cfg.Name,
			dbPath:    dbPath,
			isNewFile: isNewFile,
			kb:        handle,
		})
		addedEntries[cfg.Name] = newRosterEntry(cfg, handle)
	}

	// Phase 2: apply prepared updates (infallible once KB is open), publish
	// roster, and execute synchronous offline cleanup.
	updatedEntries := make(map[string]*rosterEntry, len(preparedUpdates))
	scopeChangedSet := make(map[string]bool, len(preparedUpdates))
	for _, upd := range preparedUpdates {
		res, err := upd.old.kb.ApplyConfigUpdate(upd.prepared)
		if err != nil {
			h.logger.Warn("harbor: failed to apply prepared kb config update", "kb", upd.cfg.Name, "error", err)
			continue
		}
		updatedEntries[upd.cfg.Name] = newRosterEntry(upd.cfg, upd.old.kb)
		if res.ContentScopeChanged {
			scopeChangedSet[upd.cfg.Name] = true
		}
	}

	result := ReloadResult{
		Added:               make([]string, 0, len(plan.added)),
		Removed:             make([]string, 0, len(plan.removed)+len(plan.replaced)),
		Updated:             make([]string, 0, len(preparedUpdates)+len(plan.replaced)),
		ContentScopeChanged: make([]string, 0, len(preparedUpdates)+len(plan.replaced)),
	}

	baseEntries := make(map[string]*rosterEntry, len(plan.newOrder))
	for name, entry := range plan.unchanged {
		baseEntries[name] = entry
	}
	for name, entry := range updatedEntries {
		baseEntries[name] = entry
	}
	for name, entry := range addedEntries {
		baseEntries[name] = entry
	}

	// Publish roster excluding all removed and replaced KBs first so new
	// requests immediately observe ErrUnknownKB before synchronous teardown.
	midRoster := buildRosterFromEntries(plan.newOrder, baseEntries)
	h.roster.Store(midRoster)

	var cleanupErrs []error
	var replaceErrs []error

	for _, oldEntry := range plan.removed {
		triedCleanups[oldEntry.name] = true
		result.Removed = append(result.Removed, oldEntry.name)
		if err := h.offlineAndDeleteKB(oldEntry); err != nil {
			cleanupErrs = append(cleanupErrs, err)
		}
	}

	replacedEntries := make(map[string]*rosterEntry, len(plan.replaced))
	replacedSucceeded := make(map[string]bool, len(plan.replaced))
	for _, rep := range plan.replaced {
		triedCleanups[rep.old.name] = true
		if err := h.offlineAndDeleteKB(rep.old); err != nil {
			// Cleanup did not complete: do not reuse the storage location.
			result.Removed = append(result.Removed, rep.old.name)
			cleanupErrs = append(cleanupErrs, err)
			continue
		}
		handle, err := h.openKB(ctx, rep.cfg)
		if err != nil {
			// Old KB is offline and deleted; keep it offline so other active
			// KBs remain available and a subsequent Reload may retry.
			result.Removed = append(result.Removed, rep.old.name)
			replaceErrs = append(replaceErrs, fmt.Errorf("harbor: reopen kb %q at %q: %w", rep.cfg.Name, rep.cfg.Path, err))
			continue
		}
		replacedEntries[rep.cfg.Name] = newRosterEntry(rep.cfg, handle)
		replacedSucceeded[rep.cfg.Name] = true
	}

	if len(replacedEntries) > 0 {
		for name, entry := range replacedEntries {
			baseEntries[name] = entry
		}
		h.roster.Store(buildRosterFromEntries(plan.newOrder, baseEntries))
	}

	// Opportunistically retry any remaining tracked cleanups.
	cleanupErrs = append(cleanupErrs, h.retryPendingCleanups(triedCleanups)...)

	for _, cfg := range plan.added {
		result.Added = append(result.Added, cfg.Name)
	}
	for _, name := range plan.newOrder {
		if _, isUpdated := updatedEntries[name]; isUpdated {
			result.Updated = append(result.Updated, name)
			if scopeChangedSet[name] {
				result.ContentScopeChanged = append(result.ContentScopeChanged, name)
			}
		} else if replacedSucceeded[name] {
			result.Updated = append(result.Updated, name)
			result.ContentScopeChanged = append(result.ContentScopeChanged, name)
		}
	}

	if len(cleanupErrs) > 0 && len(replaceErrs) > 0 {
		allErrs := make([]error, 0, len(cleanupErrs)+len(replaceErrs))
		allErrs = append(allErrs, cleanupErrs...)
		allErrs = append(allErrs, replaceErrs...)
		return result, fmt.Errorf("%w: %w", errors.Join(ErrReloadCleanup, ErrReloadReplace), errors.Join(allErrs...))
	}
	if len(replaceErrs) > 0 {
		return result, fmt.Errorf("%w: %w", ErrReloadReplace, errors.Join(replaceErrs...))
	}
	if len(cleanupErrs) > 0 {
		return result, fmt.Errorf("%w: %w", ErrReloadCleanup, errors.Join(cleanupErrs...))
	}
	return result, nil
}

func (h *Harbor) offlineAndDeleteKB(entry *rosterEntry) error {
	pc := pendingCleanup{
		name:   entry.name,
		kb:     entry.kb,
		dbPath: h.dbPath(entry.name),
	}
	if err := h.runCleanup(&pc); err != nil {
		h.pendingCleanups[entry.name] = pc
		return err
	}
	delete(h.pendingCleanups, entry.name)
	return nil
}

func (h *Harbor) retryPendingCleanup(name string) error {
	pc, ok := h.pendingCleanups[name]
	if !ok {
		return nil
	}
	if err := h.runCleanup(&pc); err != nil {
		h.pendingCleanups[name] = pc
		return err
	}
	delete(h.pendingCleanups, name)
	return nil
}

func (h *Harbor) retryPendingCleanups(skip map[string]bool) []error {
	if len(h.pendingCleanups) == 0 {
		return nil
	}
	names := make([]string, 0, len(h.pendingCleanups))
	for name := range h.pendingCleanups {
		if !skip[name] {
			names = append(names, name)
		}
	}
	slices.Sort(names)

	var errs []error
	for _, name := range names {
		if err := h.retryPendingCleanup(name); err != nil {
			errs = append(errs, err)
		}
	}
	return errs
}

func (h *Harbor) runCleanup(pc *pendingCleanup) error {
	if pc.closeFailed {
		return pc.closeErr
	}
	if pc.kb != nil {
		if err := pc.kb.Close(); err != nil {
			pc.closeFailed = true
			pc.closeErr = fmt.Errorf("harbor: close kb %q: %w", pc.name, err)
			pc.kb = nil
			return pc.closeErr
		}
		pc.kb = nil
	}
	if err := removeDBFiles(pc.dbPath); err != nil {
		return fmt.Errorf("harbor: delete db files for kb %q: %w", pc.name, err)
	}
	return nil
}

func (h *Harbor) rollbackOpened(opened []openedKB) {
	for i := len(opened) - 1; i >= 0; i-- {
		item := opened[i]
		if err := item.kb.Close(); err != nil {
			h.logger.Warn("harbor: failed to close rolled-back kb", "kb", item.name, "error", err)
			if item.isNewFile {
				h.pendingCleanups[item.name] = pendingCleanup{
					name:        item.name,
					dbPath:      item.dbPath,
					closeFailed: true,
					closeErr:    fmt.Errorf("harbor: close kb %q: %w", item.name, err),
				}
			}
			continue
		}
		if item.isNewFile {
			if err := removeDBFiles(item.dbPath); err != nil {
				h.logger.Warn("harbor: failed to remove rolled-back kb db files", "kb", item.name, "error", err)
				h.pendingCleanups[item.name] = pendingCleanup{
					name:   item.name,
					dbPath: item.dbPath,
				}
			}
		}
	}
}

func (h *Harbor) close() error {
	h.reloadMu.Lock()
	defer h.reloadMu.Unlock()

	if h.closed.Load() {
		return nil
	}
	h.closed.Store(true)

	r := h.roster.Swap(nil)
	if r == nil {
		return nil
	}

	var errs []error
	for _, name := range r.order {
		entry := r.entries[name]
		if err := entry.kb.Close(); err != nil {
			errs = append(errs, fmt.Errorf("harbor: close kb %q: %w", name, err))
		}
	}
	for name, pc := range h.pendingCleanups {
		if pc.kb != nil {
			if err := pc.kb.Close(); err != nil {
				errs = append(errs, fmt.Errorf("harbor: close pending cleanup kb %q: %w", name, err))
			}
			pc.kb = nil
			h.pendingCleanups[name] = pc
		}
	}
	return errors.Join(errs...)
}

func buildReloadPlan(oldRoster *roster, newCfg config.KBsConfig) reloadPlan {
	plan := reloadPlan{
		unchanged: make(map[string]*rosterEntry, len(newCfg.KBs)),
		newOrder:  make([]string, 0, len(newCfg.KBs)),
	}

	seen := make(map[string]bool, len(newCfg.KBs))
	for _, cfg := range newCfg.KBs {
		seen[cfg.Name] = true
		plan.newOrder = append(plan.newOrder, cfg.Name)

		oldEntry, exists := oldRoster.entries[cfg.Name]
		if !exists {
			plan.added = append(plan.added, cfg)
			continue
		}
		if oldEntry.rootPath != cfg.Path {
			plan.replaced = append(plan.replaced, rootReplacement{
				old: oldEntry,
				cfg: cfg,
			})
			continue
		}
		if oldEntry.summary != cfg.Summary || !slices.Equal(oldEntry.metaFiles, cfg.MetaFiles) {
			plan.sameRootUpdated = append(plan.sameRootUpdated, sameRootUpdate{
				old: oldEntry,
				cfg: cfg,
			})
			continue
		}
		plan.unchanged[cfg.Name] = oldEntry
	}

	for _, name := range oldRoster.order {
		if !seen[name] {
			plan.removed = append(plan.removed, oldRoster.entries[name])
		}
	}
	return plan
}

func buildRosterFromEntries(newOrder []string, entries map[string]*rosterEntry) *roster {
	order := make([]string, 0, len(entries))
	copied := make(map[string]*rosterEntry, len(entries))
	for _, name := range newOrder {
		entry, ok := entries[name]
		if !ok {
			continue
		}
		order = append(order, name)
		copied[name] = entry
	}
	return &roster{
		order:   order,
		entries: copied,
	}
}

func newRosterEntry(cfg config.KBConfig, handle *kb.KB) *rosterEntry {
	return &rosterEntry{
		name:      cfg.Name,
		rootPath:  cfg.Path,
		summary:   cfg.Summary,
		metaFiles: cloneStrings(cfg.MetaFiles),
		kb:        handle,
	}
}

func emptyReloadResult() ReloadResult {
	return ReloadResult{
		Added:               make([]string, 0),
		Removed:             make([]string, 0),
		Updated:             make([]string, 0),
		ContentScopeChanged: make([]string, 0),
	}
}

func cloneStrings(src []string) []string {
	out := make([]string, len(src))
	copy(out, src)
	return out
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func removeDBFiles(dbPath string) error {
	var errs []error
	for _, p := range []string{dbPath, dbPath + "-wal", dbPath + "-shm"} {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
