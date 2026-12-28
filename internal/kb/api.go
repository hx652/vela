// Package kb implements the living handle for a single knowledge base.
//
// A *KB owns:
//   - Its pure SQLite index file (DSN PRAGMAs, root-path guard, transactional
//     persistence; exact internal table schema is private to this package).
//   - Live scope enforcement combining current KBConfig and current .velaignore
//     on disk.
//   - Live disk operations (GetMeta, Get with stale detection & live attachment
//     checks, Status with lightweight stat-based pending diff).
//   - SQLite-backed List and link/backlink queries.
//   - Single-writer, no-piggyback Sync with incremental vector reuse, atomic
//     vector-space consistency on full re-embed, touch-only mtime writeback,
//     and post-commit refresh of warm SearchData.
//   - Lazy-on-Search *retrieval.SearchData cache (cold List/Get/Status/Sync
//     never load SearchData; first Search builds and caches it; no TTL eviction
//     in v1).
//
// SQLite internals and internal snapshot plumbing are strictly encapsulated
// inside this package. All methods accepting ctx require ctx != nil and
// preserve caller context.Canceled / context.DeadlineExceeded as well as
// underlying scope/infer/retrieval errors for errors.Is and errors.As.
package kb

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/hx652/vela/internal/config"
	"github.com/hx652/vela/internal/infer"
	"github.com/hx652/vela/internal/markdown"
	"github.com/hx652/vela/internal/retrieval"
)

// Sentinel errors returned by KB operations.
// Callers should inspect them with errors.Is.
var (
	// ErrClosed is returned by operations invoked after KB.Close has been called.
	ErrClosed = errors.New("kb: closed")

	// ErrNotFound is returned by Get when the requested document does not exist
	// on disk.
	ErrNotFound = errors.New("kb: document not found")

	// ErrMetaFile is returned by Get when the requested path (or its symlink
	// target) is a declared meta_file; callers should use GetMeta instead.
	ErrMetaFile = errors.New("kb: path is a declared meta file; call get_meta instead")

	// ErrIgnored is returned by Get when the requested path (or its symlink
	// target) is excluded by .velaignore or built-in ignore rules.
	ErrIgnored = errors.New("kb: path is ignored")

	// ErrPathEscape is returned when a path is invalid or resolves outside the
	// canonical KB root directory.
	ErrPathEscape = errors.New("kb: path escapes knowledge base root")

	// ErrInvalidRange is returned by Get when StartLine or EndLine is out of
	// bounds or inconsistent (e.g. <= 0 or StartLine > EndLine).
	ErrInvalidRange = errors.New("kb: invalid line range")

	// ErrInvalidArgument is returned when request arguments fail validation
	// (e.g. invalid ListSort, Limit < 1, or empty path).
	ErrInvalidArgument = errors.New("kb: invalid argument")

	// ErrRootMismatch is returned by Open when an existing SQLite index file's
	// recorded root path does not match the configured KB path, or by
	// UpdateConfig when the KB root path changes.
	ErrRootMismatch = errors.New("kb: index database root path mismatch")

	// ErrNotSynced is returned by Search when the KB has never completed a
	// successful Sync.
	ErrNotSynced = errors.New("kb: knowledge base has not been synced yet")

	// ErrNeedsFullReembed is returned by Search when Embedder is enabled and
	// indexed chunks exist (>0) but stored vectors are missing or belong to a
	// different Embedder.Fingerprint(). Callers must run a Sync (full re-embed)
	// rather than silently degrading to BM25.
	ErrNeedsFullReembed = errors.New("kb: vectors missing or fingerprint mismatch; full re-embed sync required")

	// ErrSyncIncomplete is returned by Sync when a full re-embed for an
	// incompatible vector space fails before all vectors can be computed and
	// committed; SQLite remains on its previous consistent state without
	// advancing the stored fingerprint or persisting mixed vectors.
	ErrSyncIncomplete = errors.New("kb: sync incomplete; vector space not updated")

	// ErrRefreshAfterCommit is returned by Sync when the SQLite transaction
	// committed successfully (and SyncResult reflects the committed counts) but
	// refreshing an already-warm in-memory SearchData snapshot failed. In this
	// case any stale cached SearchData is cleared so subsequent Search calls
	// reload cleanly from SQLite.
	ErrRefreshAfterCommit = errors.New("kb: committed to sqlite but post-commit SearchData refresh failed")
)

// ListSort specifies the sort order for KB.List.
type ListSort string

const (
	// SortByPath sorts documents ascending by KB-relative path (default).
	SortByPath ListSort = "path"

	// SortByUpdated sorts documents descending by updated timestamp (with path
	// tie-breaker).
	SortByUpdated ListSort = "updated"

	// SortByCreated sorts documents descending by created timestamp (with path
	// tie-breaker).
	SortByCreated ListSort = "created"
)

// OpenOptions configures a single KB instance opened via Open.
type OpenOptions struct {
	// Config is the validated KBConfig for this knowledge base.
	Config config.KBConfig

	// DBPath is the full filesystem path to this KB's SQLite database file
	// (e.g. "<IndexDir>/<name>.db").
	DBPath string

	// Embedder is the shared external embedder (required; pass a disabled
	// infer.Embedder when embedding is off).
	Embedder infer.Embedder

	// Reranker is the shared external reranker (required; pass a disabled
	// infer.Reranker when reranking is off).
	Reranker infer.Reranker

	// HostPathMapper optionally translates container/runtime paths to host
	// paths for Get and Status outputs. Zero value is a valid no-op mapper.
	HostPathMapper config.HostPathMapper

	// Logger is an optional structured logger (defaults to slog.Default()).
	Logger *slog.Logger
}

// MetaFile represents one declared metadata/convention file read live from disk.
type MetaFile struct {
	// Path is the KB-relative slash-separated path of the meta file.
	Path string `json:"path"`

	// HostPath is the optional host-mapped filesystem path.
	HostPath string `json:"host_path,omitempty"`

	// Content is the file content read from disk.
	Content string `json:"content"`
}

// MetaResult is the output of KB.GetMeta.
type MetaResult struct {
	// KB is the knowledge base name.
	KB string `json:"kb"`

	// Files contains the declared meta_files in configured order (never nil;
	// empty slice if no meta_files are declared).
	Files []MetaFile `json:"files"`
}

// ListRequest specifies filter, sort, and limit parameters for KB.List.
type ListRequest struct {
	// PathPrefix optionally restricts results to documents whose KB-relative
	// path starts with this prefix.
	PathPrefix string `json:"path,omitempty"`

	// Sort specifies the sort order: "", "path", "updated", or "created".
	// Empty defaults to SortByPath.
	Sort ListSort `json:"sort,omitempty"`

	// Limit optionally caps the number of returned documents.
	// Nil means no limit; non-nil values < 1 return ErrInvalidArgument.
	Limit *int `json:"limit,omitempty"`
}

// DocSummary is one entry returned by KB.List from the last synced snapshot.
type DocSummary struct {
	Path      string   `json:"path"`
	Title     string   `json:"title"`
	Summary   string   `json:"summary,omitempty"`
	Tags      []string `json:"tags,omitempty"`
	CreatedAt string   `json:"created_at,omitempty"`
	UpdatedAt string   `json:"updated_at,omitempty"`
}

// ListResult is the output of KB.List.
// Docs is always a non-nil slice ([] when empty) on success.
type ListResult struct {
	KB    string       `json:"kb"`
	Total int          `json:"total"`
	Docs  []DocSummary `json:"docs"`
}

// GetRequest specifies a live document read in KB.Get.
type GetRequest struct {
	// Path is the required KB-relative path of the content document.
	Path string `json:"path"`

	// StartLine is an optional 1-based inclusive start line. Nil means line 1.
	StartLine *int `json:"start_line,omitempty"`

	// EndLine is an optional 1-based inclusive end line. Nil means last line.
	EndLine *int `json:"end_line,omitempty"`
}

// Backlink represents an incoming link from another synced document to the
// requested document.
type Backlink struct {
	SourcePath  string `json:"source_path"`
	SourceTitle string `json:"source_title,omitempty"`
	Text        string `json:"text"`
	Line        int    `json:"line"`
	ContextLine string `json:"context_line"`
}

// AttachmentInfo augments a live-extracted markdown.Attachment with on-disk
// existence verification and optional host path mapping.
type AttachmentInfo struct {
	TargetPath  string `json:"target_path"`
	RawTarget   string `json:"raw_target"`
	Text        string `json:"text"`
	Line        int    `json:"line"`
	ContextLine string `json:"context_line"`
	IsImage     bool   `json:"is_image"`

	// Exists reports whether the local attachment exists within the KB root on
	// disk (false if missing or escaping the KB root).
	Exists bool `json:"exists"`

	// HostPath is the host-mapped path when Exists is true and a HostPathMapper
	// is configured.
	HostPath string `json:"host_path,omitempty"`
}

// GetResult is the output of KB.Get.
// Links, Backlinks, and Attachments are always non-nil slices ([] when empty)
// on success and are always document-level (StartLine/EndLine slice Content
// only).
type GetResult struct {
	KB          string           `json:"kb"`
	Path        string           `json:"path"`
	HostPath    string           `json:"host_path,omitempty"`
	Title       string           `json:"title"`
	Content     string           `json:"content"`
	StartLine   int              `json:"start_line"`
	EndLine     int              `json:"end_line"`
	TotalLines  int              `json:"total_lines"`
	Stale       bool             `json:"stale"`
	Links       []markdown.Link  `json:"links"`
	Backlinks   []Backlink       `json:"backlinks"`
	Attachments []AttachmentInfo `json:"attachments"`
}

// PendingChanges summarizes unsynced filesystem differences detected via
// lightweight stat comparison against the SQLite snapshot.
// Added, Modified, and Deleted are always non-nil slices ([] when empty) on
// success.
type PendingChanges struct {
	Added    []string `json:"added"`
	Modified []string `json:"modified"`
	Deleted  []string `json:"deleted"`
	Total    int      `json:"total"`
}

// StatusResult is the output of KB.Status.
type StatusResult struct {
	KB               string             `json:"kb"`
	RootPath         string             `json:"root_path"`
	HostPath         string             `json:"host_path,omitempty"`
	IndexedDocs      int                `json:"indexed_docs"`
	IndexedChunks    int                `json:"indexed_chunks"`
	LastSyncedAt     *time.Time         `json:"last_synced_at,omitempty"`
	NeedsFullReembed bool               `json:"needs_full_reembed"`
	Pending          PendingChanges     `json:"pending"`
	Embedder         infer.HealthStatus `json:"embedder"`
	Reranker         infer.HealthStatus `json:"reranker"`
}

// SyncOptions controls KB.Sync behavior.
type SyncOptions struct {
	// Full forces a complete re-parse and full re-embed of all content
	// documents, bypassing incremental mtime and vector reuse shortcuts.
	Full bool `json:"full,omitempty"`
}

// SyncResult summarizes the work performed by a completed KB.Sync call.
type SyncResult struct {
	KB              string `json:"kb"`
	Added           int    `json:"added"`
	Updated         int    `json:"updated"`
	Deleted         int    `json:"deleted"`
	Touched         int    `json:"touched"`
	Unchanged       int    `json:"unchanged"`
	ReusedVectors   int    `json:"reused_vectors"`
	EmbeddedVectors int    `json:"embedded_vectors"`
	FullReembed     bool   `json:"full_reembed"`
	DurationMs      int64  `json:"duration_ms"`
}

// UpdateResult reports the outcome of KB.UpdateConfig and KB.ApplyConfigUpdate.
type UpdateResult struct {
	// ContentScopeChanged is true when the effective content scope (meta_files
	// or .velaignore rules) changed, indicating a Sync is needed to reconcile
	// indexed content documents.
	ContentScopeChanged bool
}

// PreparedConfigUpdate holds a validated, normalized configuration update
// produced by KB.PrepareConfigUpdate, ready to be committed via
// KB.ApplyConfigUpdate without performing disk I/O or fallible validation.
type PreparedConfigUpdate struct {
	target  *KB
	cfg     config.KBConfig
	scopeFP string
}

// KB is the opaque living handle for a single knowledge base.
//
// All exported methods are safe for concurrent use by multiple goroutines.
// The caller that opens a KB via Open is responsible for calling Close when
// shutting down or taking the KB offline.
type KB struct {
	mu        sync.RWMutex
	closed    bool
	closeCh   chan struct{}
	closeOnce sync.Once
	closeDone chan struct{}
	closeErr  error
	inFlight  sync.WaitGroup

	// cfg holds the current validated KBConfig (MetaFiles defensively copied).
	// Protected by mu.
	cfg config.KBConfig

	// scopeFP is the ContentScopeFingerprint of the last validated scope.
	// scopeGen increments whenever UpdateConfig changes content scope so an
	// in-flight Sync running on a superseded scope cannot commit.
	// Protected by mu.
	scopeFP  string
	scopeGen uint64

	// syncCh enforces single-writer, no-piggyback serialization for Sync while
	// allowing queued callers to abort on ctx.Done() or closeCh.
	syncCh chan struct{}

	// commitMu serializes Sync commit verification/application with
	// UpdateConfig write-authority handoff.
	commitMu sync.RWMutex

	// syncCancelMu guards activeSyncCancel so Close can cancel an in-flight Sync.
	syncCancelMu     sync.Mutex
	activeSyncCancel context.CancelFunc

	store    *store
	embedder infer.Embedder
	reranker infer.Reranker
	mapper   config.HostPathMapper
	logger   *slog.Logger

	// Lazy-on-Search snapshot cache (Wave 3). Guarded by searchMu.
	searchMu     sync.Mutex
	searchData   *retrieval.SearchData
	searchLoaded bool
	searchVer    uint64
}

// Open initializes a single KB handle, validates its scope (.velaignore vs
// meta_files), opens and migrates its SQLite index (configuring PRAGMAs via
// DSN), and verifies the SQLite root-path guard.
//
// Behavior:
//   - Requires ctx != nil.
//   - Borrows opts.Config.MetaFiles read-only and copies it defensively;
//     callers may mutate opts.Config immediately after return.
//   - Does NOT load retrieval.SearchData into memory (stays cold until first
//     Search).
//   - Does NOT run an automatic Sync.
//
// Failure:
//   - Returns an error wrapping ErrRootMismatch if an existing DB at DBPath
//     belongs to a different KB root directory.
//   - Returns scope errors (ErrInvalidIgnoreRule, ErrMetaIgnoredConflict) if
//     .velaignore is invalid or conflicts with meta_files.
//   - Returns an error if SQLite cannot be opened or migrated, or if Embedder
//     or Reranker is nil.
func Open(ctx context.Context, opts OpenOptions) (*KB, error) {
	return open(ctx, opts)
}

// Config returns an independent defensive copy of the KB's current KBConfig
// (callers may mutate returned slices safely).
// Safe for concurrent calls (even after Close, returns last known config).
func (k *KB) Config() config.KBConfig {
	return k.getConfig()
}

// DocCount returns the number of indexed content documents in SQLite without
// loading SearchData. Requires ctx != nil. Safe for concurrent calls.
//
// Failure:
//   - Returns ErrClosed if the KB has been closed.
func (k *KB) DocCount(ctx context.Context) (int, error) {
	return k.docCount(ctx)
}

// GetMeta reads all declared meta_files live from disk in their configured
// order.
//
// Behavior:
//   - Requires ctx != nil.
//   - Evaluates current KBConfig and current .velaignore on disk (not a stale
//     startup snapshot) and resolves each meta file via scope.Classifier to
//     guard against symlink escape and ignore conflicts.
//   - Returns an empty non-nil Files slice ([]) if no meta_files are declared.
//   - Never loads SearchData.
//   - Safe for concurrent calls.
//
// Failure:
//   - Returns ErrClosed if closed, ErrPathEscape on symlink escape, scope
//     errors if .velaignore is invalid or conflicts with meta_files, or an OS
//     error if a declared meta file cannot be read.
func (k *KB) GetMeta(ctx context.Context) (MetaResult, error) {
	return k.getMeta(ctx)
}

// List returns content documents from the last synced SQLite snapshot.
//
// Behavior:
//   - Requires ctx != nil.
//   - Applies optional PathPrefix filter, Sort (default SortByPath), and Limit.
//   - Returns a non-nil Docs slice ([] when empty).
//   - Never loads SearchData.
//   - Safe for concurrent calls.
//
// Failure:
//   - Returns ErrClosed if closed, or ErrInvalidArgument if Sort is unknown or
//     Limit is non-nil and < 1.
func (k *KB) List(ctx context.Context, req ListRequest) (ListResult, error) {
	return k.list(ctx, req)
}

// Search executes hybrid retrieval against the KB's cached *retrieval.SearchData.
//
// Behavior:
//   - Requires ctx != nil.
//   - Exact search readiness & vector-space matrix:
//     1. Never synced -> returns ErrNotSynced.
//     2. Synced with 0 chunks -> returns empty SearchResult (Hits: [],
//        ConfidenceCalibrated: false, LowConfidence: false) with zero inference
//        calls.
//     3. Embedder disabled -> executes BM25 (plus rerank if Reranker enabled).
//     4. Embedder enabled with missing or fingerprint-mismatched vectors (and
//        >0 chunks) -> returns ErrNeedsFullReembed (no silent fallback to BM25).
//     5. Vector dimension mismatch -> returns an error.
//     6. Enabled embedder/reranker failure -> propagates the error fail-fast.
//   - Lazily loads and caches *retrieval.SearchData from SQLite on the first
//     Search call (coalescing concurrent cold loads); subsequent Search calls
//     share the immutable snapshot lock-free. No TTL eviction in v1.
//   - Cross-method snapshot consistency guarantees with Sync and Close:
//     (1) No version regression between a concurrent cold load and a Sync commit.
//     (2) In-flight Search calls stay consistent on the *retrieval.SearchData
//         snapshot they acquired.
//     (3) Post-commit Search calls never indefinitely serve a stale pre-commit
//         cache.
//   - Safe for concurrent calls.
//
// Failure:
//   - Returns ErrClosed, ErrNotSynced, ErrNeedsFullReembed,
//     retrieval.ErrInvalidRequest, caller ctx.Err(), or upstream inference
//     errors (preserving errors.Is/errors.As).
func (k *KB) Search(ctx context.Context, req retrieval.SearchRequest) (retrieval.SearchResult, error) {
	return k.search(ctx, req)
}

// Get reads a content document (or 1-based inclusive line range) live from disk
// along with its committed links/backlinks, live attachments, and stale status.
//
// Behavior:
//   - Requires ctx != nil.
//   - Evaluates current KBConfig and current .velaignore on disk (not a stale
//     startup snapshot) via scope.Classifier: strictly rejects declared
//     meta_files with ErrMetaFile, ignored paths with ErrIgnored, and symlink
//     escapes with ErrPathEscape.
//   - Performs a single live disk read to produce Content (sliced by optional
//     1-based inclusive StartLine/EndLine via markdown.SplitLines), Stale (disk
//     content hash vs SQLite committed hash), and live Attachments (extracted
//     via markdown.ExtractReferences with on-disk os.Stat Exists check within
//     the KB root).
//   - Reads BOTH Links and Backlinks (both including ContextLine) from the same
//     SQLite committed read view (last successful sync). If the document has
//     not yet been synced, Stale is true and Links/Backlinks are empty non-nil
//     slices ([]).
//   - StartLine/EndLine slice Content only; Links, Backlinks, and Attachments
//     are always document-level and non-nil slices ([] when empty).
//   - Never loads SearchData.
//   - Safe for concurrent calls.
//
// Failure:
//   - Returns ErrClosed, ErrInvalidArgument, ErrPathEscape, ErrMetaFile,
//     ErrIgnored, ErrNotFound, ErrInvalidRange, or scope errors as appropriate.
func (k *KB) Get(ctx context.Context, req GetRequest) (GetResult, error) {
	return k.get(ctx, req)
}

// Status reports indexing counts, lightweight stat-based pending disk changes,
// vector coordinate status, and live inference health.
//
// Behavior:
//   - Requires ctx != nil.
//   - Evaluates current KBConfig and current .velaignore on disk (not a stale
//     startup snapshot) while walking the KB content scope with lightweight
//     os.Stat (mtime + size) to detect pending added/modified/deleted files
//     without reading unchanged file bodies.
//   - Never loads SearchData.
//   - Safe for concurrent calls.
//
// Failure:
//   - Returns ErrClosed if closed, or an error on scope/filesystem/SQLite
//     failure.
func (k *KB) Status(ctx context.Context) (StatusResult, error) {
	return k.status(ctx)
}

// Sync reconciles the SQLite index with the current KB filesystem content.
//
// Behavior:
//   - Requires ctx != nil.
//   - Single-writer, no-piggyback serialization: acquires the per-KB sync
//     writer lock before scanning disk, so a caller whose edits landed after an
//     earlier sync started always gets a fresh pass rather than piggybacking on
//     stale work.
//   - Evaluates current KBConfig and current .velaignore at admission and
//     verifies write authority before commit: if UpdateConfig changed content
//     scope while this Sync was running, this Sync does not commit under the
//     superseded scope.
//   - Reuses stored chunk vectors from SQLite when chunk ContentHash and
//     Embedder.Fingerprint() match.
//   - On opts.Full or an Embedder.Fingerprint() change (fullReembed), computes
//     all new vectors and commits the entire vector-space replacement atomically
//     in one SQLite transaction, or fails with ErrSyncIncomplete without
//     advancing the stored fingerprint or publishing mixed vectors.
//   - Performs touch-only mtime/size writeback when file stat metadata changed
//     but content hash is unchanged.
//   - Post-commit SearchData refresh uses context.Background() so a late client
//     cancellation cannot leave warm memory stale relative to committed SQLite.
//     If SearchData was cold, it stays cold. If SearchData was warm and the
//     post-commit refresh fails, SQLite remains committed, the stale cache is
//     cleared so subsequent Search calls reload cleanly, and Sync returns
//     SyncResult (reflecting committed counts) alongside an error wrapping
//     ErrRefreshAfterCommit.
//   - Safe for concurrent calls.
//
// Failure:
//   - Returns ErrClosed, ErrSyncIncomplete, ErrRefreshAfterCommit, caller
//     ctx.Err() (if cancelled before commit), or inference/scope/SQLite errors
//     fail-fast (preserving errors.Is/errors.As).
func (k *KB) Sync(ctx context.Context, opts SyncOptions) (SyncResult, error) {
	return k.sync(ctx, opts)
}

// PrepareConfigUpdate validates and normalizes a hot-reloadable configuration
// update (Summary, MetaFiles) against this KB and the current .velaignore on
// disk without mutating any live KB state.
//
// Behavior:
//   - Requires ctx != nil.
//   - Borrows cfg.MetaFiles read-only; callers may mutate cfg immediately after
//     return.
//   - Rejects Name changes with ErrInvalidArgument and Path changes with
//     ErrRootMismatch (harbor must offline and reopen the KB to change roots).
//   - Validates the new .velaignore + meta_files combination fail-fast and
//     computes the new content scope fingerprint.
//   - Does NOT mutate the KB's active config, scope fingerprint, or scope
//     generation; commit the result with ApplyConfigUpdate.
//   - Safe for concurrent calls.
//
// Failure:
//   - Returns ErrClosed, ErrInvalidArgument, ErrRootMismatch, or scope
//     validation errors while leaving the KB untouched.
func (k *KB) PrepareConfigUpdate(ctx context.Context, cfg config.KBConfig) (*PreparedConfigUpdate, error) {
	return k.prepareConfigUpdate(ctx, cfg)
}

// ApplyConfigUpdate atomically commits a PreparedConfigUpdate created by
// PrepareConfigUpdate on this same KB under the KB's update barrier.
//
// Behavior:
//   - Performs zero disk I/O and no fallible validation; once validated, the
//     only failure modes are a nil/mismatched PreparedConfigUpdate or a closed
//     KB.
//   - Write-authority handoff: if content scope (meta_files or scope
//     fingerprint) changed, increments the scope generation so no in-flight
//     Sync running on the previous scope may commit after the new scope takes
//     effect; queued Sync calls read the current scope when admitted.
//   - Summary-only updates do not invalidate cached SearchData.
//   - Reports ContentScopeChanged = true when the effective content scope
//     changed.
//   - Safe for concurrent calls.
//
// Failure:
//   - Returns ErrInvalidArgument if p is nil or was prepared for a different KB.
//   - Returns ErrClosed if the KB has been closed.
func (k *KB) ApplyConfigUpdate(p *PreparedConfigUpdate) (UpdateResult, error) {
	return k.applyConfigUpdate(p)
}

// UpdateConfig atomically updates this KB's hot-reloadable configuration
// (Summary, MetaFiles) and rebuilds its scope state under the KB's update
// barrier. It is a convenience wrapper calling PrepareConfigUpdate followed by
// ApplyConfigUpdate.
//
// Behavior:
//   - Requires ctx != nil.
//   - Borrows cfg.MetaFiles read-only; callers may mutate cfg immediately after
//     return.
//   - Rejects Name changes with ErrInvalidArgument and Path changes with
//     ErrRootMismatch (harbor must offline and reopen the KB to change roots).
//   - Validates the new .velaignore + meta_files combination fail-fast before
//     mutating any state.
//   - Write-authority handoff: once UpdateConfig changes content scope
//     (MetaFiles), no in-flight Sync running on the previous scope may commit
//     after the new scope takes effect; queued Sync calls read the current
//     scope when admitted.
//   - Summary-only updates do not invalidate cached SearchData.
//   - Reports ContentScopeChanged = true when the effective content scope
//     changed.
//   - Safe for concurrent calls.
//
// Failure:
//   - Returns ErrClosed, ErrInvalidArgument, ErrRootMismatch, or scope
//     validation errors while leaving the prior configuration intact.
func (k *KB) UpdateConfig(ctx context.Context, cfg config.KBConfig) (UpdateResult, error) {
	return k.updateConfig(ctx, cfg)
}

// Close cancels any in-flight Sync, coordinates with and waits for any
// in-progress SQLite commit or post-commit SearchData refresh and active
// operations to finish, closes the SQLite connection, and releases cached
// SearchData.
//
// Behavior:
//   - Does NOT delete the SQLite .db file on disk.
//   - Idempotent: calling Close multiple times returns nil after the first
//     close completes.
//   - Safe for concurrent calls.
func (k *KB) Close() error {
	return k.close()
}
