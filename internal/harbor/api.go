// Package harbor is the multi-KB facade ("port") coordinating all live *kb.KB
// instances inside one vela process.
//
// Upper transport layers (MCP and plain HTTP) talk exclusively to *Harbor and
// never hold direct *kb.KB handles. Harbor owns:
//   - An immutable, atomically swapped KB roster (lock-free routing);
//   - Serialized hot reload of kbs.yaml with full upfront validation and
//     zero-impact failure semantics;
//   - Two-phase KB removal (delist from roster first, then synchronously drain
//     sync, close SQLite, and delete <kb>.db).
package harbor

import (
	"context"
	"errors"

	"github.com/hx652/vela/internal/config"
	"github.com/hx652/vela/internal/ignore"
	"github.com/hx652/vela/internal/infer"
	"github.com/hx652/vela/internal/kb"
)

// Sentinel errors exposed by Harbor so transport layers only need to import
// internal/harbor.
var (
	// ErrKBNotFound is returned when a requested kb name is not in the live
	// roster (including when a KB is concurrently removed by Reload).
	ErrKBNotFound = errors.New("harbor: knowledge base not found (call list_kbs to see available knowledge bases)")

	// ErrClosed is returned when Harbor operations are invoked after Close.
	// Takes precedence over ErrKBNotFound.
	ErrClosed = errors.New("harbor: closed")

	// Re-exported domain errors from lower layers for uniform mapping.
	ErrInvalidConfig            = config.ErrInvalidConfig
	ErrUnsupportedIgnoreSyntax  = ignore.ErrUnsupportedSyntax
	ErrDocNotFound              = kb.ErrDocNotFound
	ErrIgnored                  = kb.ErrIgnored
	ErrInvalidInput             = kb.ErrInvalidInput
	ErrMetaFile                 = kb.ErrMetaFile
	ErrMetaTooLarge             = kb.ErrMetaTooLarge
	ErrInvalidMetaFile          = kb.ErrInvalidMetaFile
	ErrEmbedFingerprintMismatch = kb.ErrEmbedFingerprintMismatch
	ErrInferDisabled            = infer.ErrDisabled
	ErrInferUnavailable         = infer.ErrUnavailable
	ErrInferInvalidResponse     = infer.ErrInvalidResponse
)

// Re-exported pure-data DTOs (including nested types) so transport and
// transport_test depend solely on internal/harbor.
type (
	ListRequest    = kb.ListRequest
	ListItem       = kb.ListItem
	ListResult     = kb.ListResult
	SearchRequest  = kb.SearchRequest
	SearchResult   = kb.SearchResult
	Hit            = kb.Hit
	OtherLocation  = kb.OtherLocation
	GetRequest     = kb.GetRequest
	AttachmentRef  = kb.AttachmentRef
	LinkRef        = kb.LinkRef
	GetResult      = kb.GetResult
	MetaFile       = kb.MetaFile
	GetMetaResult  = kb.GetMetaResult
	PendingChanges = kb.PendingChanges
	Capabilities   = kb.Capabilities
	EndpointHealth = kb.EndpointHealth
	HealthReport   = kb.HealthReport
	SyncOptions    = kb.SyncOptions
	SyncResult     = kb.SyncResult
)

// KBSummary is the lightweight descriptor returned by Harbor.ListKBs,
// composing KB-owned metadata with Harbor's roster-owned Summary and MetaFiles.
// MetaFiles is always a non-nil, caller-owned slice in declaration order.
type KBSummary struct {
	Name      string   `json:"name"`
	Summary   string   `json:"summary"`
	HostPath  string   `json:"host_path,omitempty"`
	DocCount  int      `json:"doc_count"`
	LastSync  string   `json:"last_sync,omitempty"`
	MetaFiles []string `json:"meta_files"`
}

// StatusResult is returned by Harbor.Status, composing KB-owned status metrics
// with Harbor's roster-owned Summary and MetaFiles.
// MetaFiles is always a non-nil, caller-owned slice in declaration order.
type StatusResult struct {
	kb.StatusResult
	Summary   string   `json:"summary"`
	MetaFiles []string `json:"meta_files"`
}

// HealthResult is returned by Harbor.Health.
type HealthResult struct {
	Status  string `json:"status"`
	KBCount int    `json:"kb_count"`
}

// ReloadReport summarizes the diff applied by one Harbor.Reload.
// All slices are non-nil and sorted ascending by KB name.
//
// ContentScopeChanged is always a subset of Updated containing existing KBs
// whose unordered set of declared MetaFiles changed (adding or removing a
// metadata file). Summary-only or order-only changes enter Updated but NOT
// ContentScopeChanged.
type ReloadReport struct {
	Added               []string `json:"added"`
	Updated             []string `json:"updated"`
	Removed             []string `json:"removed"`
	Unchanged           []string `json:"unchanged"`
	ContentScopeChanged []string `json:"content_scope_changed"`
}

// Harbor is an opaque, concurrency-safe facade over all loaded knowledge bases.
type Harbor struct {
	impl *harborImpl
}

// New constructs a Harbor from validated ServerConfig and shared infer.Client.
//
// Behavior:
//   - Loads and validates serverCfg.KBsFile fail-fast; ensures IndexDir exists.
//   - Opens each declared KB (loading existing SQLite snapshots without
//     triggering Sync), validates each KB's declared MetaFiles via
//     KB.ValidateMeta fail-fast (wrapping metadata validation errors with
//     ErrInvalidConfig), and stores manifest summaries and ContentScope
//     (generation 1) in the immutable roster.
//   - If any KB fails to open or fails metadata validation, closes all
//     previously opened KBs (preserving their .db files) and returns an error.
func New(serverCfg config.ServerConfig, inferClient infer.Client) (*Harbor, error) {
	impl, err := newHarborImpl(serverCfg, inferClient)
	if err != nil {
		return nil, err
	}
	return &Harbor{impl: impl}, nil
}

// ListKBs returns summaries for all currently online KBs sorted by Name
// (always non-nil; returns an empty slice after Close). Safe for concurrent use.
func (h *Harbor) ListKBs() []KBSummary {
	return h.impl.listKBs()
}

// Health returns harbor liveness ("ok" when open, "closed" after Close) and
// current online KB count. Safe for concurrent use.
func (h *Harbor) Health(ctx context.Context) HealthResult {
	return h.impl.health(ctx)
}

// Reload re-reads kbs.yaml, validates it completely, and applies an incremental
// diff to the live roster.
//
// Return semantics (publication is explicit via *ReloadReport):
//   - (non-nil, nil): new roster was published and all teardown succeeded.
//   - (non-nil, err): new roster WAS published and is active, then post-publication
//     teardown/cleanup for one or more removed KBs returned an error.
//   - (nil, err): nothing was published; live roster membership is untouched.
//
// Behavior:
//   - Shares a single lifecycle gate mutex with Close; a caller whose ctx
//     expires while waiting on the gate returns (nil, ctx.Err()) before reload begins.
//   - Same-name path change is REJECTED during upfront validation (returns
//     (nil, ErrInvalidConfig) instructing the operator to remove and reload first,
//     then re-add with the new path). This guarantees fixed <kb>.db paths and
//     zero-impact live-roster rollback on any validation/open failure.
//   - Validation or initialization failure rejects the entire reload, closes
//     any newly staged KBs (preserving pre-existing .db files while removing
//     newly created .db files from the failed staging), and returns (nil, err).
//     Rollback guarantees live roster membership is untouched, while opening a
//     pre-existing DB with a mismatched schema version may rebuild tables on disk.
//   - Validates declared MetaFiles on EVERY KB in the target roster (including
//     existing unchanged KBs) via KB.ValidateMeta before publishing. Any
//     metadata validation failure rejects the entire reload, rolls back newly
//     staged KBs, and returns (nil, err) wrapping both ErrInvalidConfig and the
//     underlying kb sentinel (including KB name and relative path). If ctx is
//     cancelled during validation, returns (nil, ctx.Err()) directly without
//     wrapping ErrInvalidConfig.
//   - Post-reload visibility (Reload never triggers Sync):
//     * Immediate: ListKBs, Status.MetaFiles, Status.Pending, GetMeta, and
//       Get's ErrMetaFile guard reflect the new roster immediately.
//     * Deferred until next Sync: List, Search, DocCount/ChunkCount/LinkCount,
//       and Get Inlinks/Outlinks continue reflecting the previous Snapshot
//       (and an in-flight Sync started before Reload may still publish its
//       captured scope). Callers wanting the updated content boundary reflected
//       in search/list should run Sync on Added and ContentScopeChanged KBs.
//   - Diff semantics:
//     * Unchanged (same name, path, summary, ordered meta_files): kept in place
//       reusing its existing ContentScope.
//     * Updated (same name, path; changed summary and/or ordered meta_files):
//       new immutable roster entry pairs the updated metadata with the existing
//       *kb.KB handle. If ordered meta_files changed, assigns the new harbor
//       publication generation to ContentScope; if the unordered set of
//       meta_files changed, also records the KB in ContentScopeChanged.
//     * Added KB: opened from <index_dir>/<kb>.db without triggering Sync,
//       assigned the new publication generation.
//       If a previous Reload deferred cleanup for that KB's DB path, Reload
//       must finish that pending CloseAndRemove under the lifecycle gate before
//       reopening; if cleanup fails again, Reload returns (nil, err) without
//       opening a colliding handle.
//     * Removed KB: delisted first by atomically publishing the new roster,
//       then synchronously drained and deleted via KB.CloseAndRemove before
//       Reload returns. If teardown/cleanup returns an error after the new
//       roster is published, Reload reserves that DB path for deferred cleanup
//       and returns both the non-nil applied *ReloadReport and the cleanup error.
//
// Failure:
//   - Returns (nil, ErrClosed) if Harbor is closed.
//   - Returns (nil, ErrInvalidConfig) if kbs.yaml fails validation, changes a
//     KB's path, or fails metadata file validation.
func (h *Harbor) Reload(ctx context.Context) (*ReloadReport, error) {
	return h.impl.reload(ctx)
}

// List delegates to the named KB's List.
// Returns ErrClosed if Harbor is closed (takes precedence), ctx.Err() if
// cancelled, or ErrKBNotFound if the KB is absent or concurrently removed.
func (h *Harbor) List(ctx context.Context, kbName string, req ListRequest) (ListResult, error) {
	return h.impl.list(ctx, kbName, req)
}

// Search delegates to the named KB's Search.
// Translates kb.ErrClosed (from concurrent removal) to ErrKBNotFound; returns
// ErrClosed if Harbor itself is closed.
func (h *Harbor) Search(ctx context.Context, kbName string, req SearchRequest) (SearchResult, error) {
	return h.impl.search(ctx, kbName, req)
}

// GetMeta reads all declared metadata/convention files live from disk for the
// named KB using the ContentScope captured from the same immutable roster lookup.
//
// Translates kb.ErrClosed (from concurrent removal) to ErrKBNotFound; returns
// ErrClosed if Harbor itself is closed; preserves underlying errors.Is
// semantics for all other errors (ErrDocNotFound, ErrIgnored, ErrMetaTooLarge,
// ErrInvalidMetaFile, ignore.ErrUnsupportedSyntax).
func (h *Harbor) GetMeta(ctx context.Context, kbName string) (GetMetaResult, error) {
	panic("not implemented: Harbor.GetMeta")
}

// Get reads a live Markdown document from disk for the named KB using the
// roster entry's ContentScope, slices the requested line range, attaches
// inlinks and outlinks from the currently published snapshot, sets Stale when
// the document is unindexed or its live content hash differs from the snapshot,
// and extracts live local Attachments (with host path mapping and disk
// existence checks).
//
// Rejects declared metadata files with ErrMetaFile. Translates kb.ErrClosed
// (from concurrent removal) to ErrKBNotFound; returns ErrClosed if Harbor
// itself is closed.
func (h *Harbor) Get(ctx context.Context, kbName string, req GetRequest) (GetResult, error) {
	return h.impl.get(ctx, kbName, req)
}

// Status delegates to the named KB's Status with the roster entry's ContentScope
// and populates StatusResult.Summary and StatusResult.MetaFiles (caller-owned
// copy) from the same immutable roster entry.
// Translates kb.ErrClosed (from concurrent removal) to ErrKBNotFound; returns
// ErrClosed if Harbor itself is closed.
func (h *Harbor) Status(ctx context.Context, kbName string) (StatusResult, error) {
	return h.impl.status(ctx, kbName)
}

// Sync delegates to the named KB's Sync with the roster entry's ContentScope.
// Translates kb.ErrClosed (from concurrent removal) to ErrKBNotFound; returns
// ErrClosed if Harbor itself is closed.
func (h *Harbor) Sync(ctx context.Context, kbName string, opts SyncOptions) (SyncResult, error) {
	return h.impl.sync(ctx, kbName, opts)
}

// Close acquires the shared lifecycle gate, marks Harbor closed (preventing
// any concurrent Reload from publishing), clears the roster, and gracefully
// closes all online KBs (preserving all .db files on disk).
// Idempotent; safe for concurrent use.
func (h *Harbor) Close(ctx context.Context) error {
	return h.impl.close(ctx)
}
