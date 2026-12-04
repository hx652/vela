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
	ErrEmbedFingerprintMismatch = kb.ErrEmbedFingerprintMismatch
	ErrInferDisabled            = infer.ErrDisabled
	ErrInferUnavailable         = infer.ErrUnavailable
	ErrInferInvalidResponse     = infer.ErrInvalidResponse
)

// Re-exported pure-data DTOs (including nested types) so transport and
// transport_test depend solely on internal/harbor.
type (
	KBSummary      = kb.Summary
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
	PendingChanges = kb.PendingChanges
	StatusResult   = kb.StatusResult
	Capabilities   = kb.Capabilities
	EndpointHealth = kb.EndpointHealth
	HealthReport   = kb.HealthReport
	SyncOptions    = kb.SyncOptions
	SyncResult     = kb.SyncResult
)

// HealthResult is returned by Harbor.Health.
type HealthResult struct {
	Status  string `json:"status"`
	KBCount int    `json:"kb_count"`
}

// ReloadReport summarizes the diff applied by one Harbor.Reload.
// All slices are non-nil and sorted ascending by KB name.
type ReloadReport struct {
	Added     []string `json:"added"`
	Updated   []string `json:"updated"`
	Removed   []string `json:"removed"`
	Unchanged []string `json:"unchanged"`
}

// Harbor is an opaque, concurrency-safe facade over all loaded knowledge bases.
type Harbor struct {
	_ struct{}
}

// New constructs a Harbor from validated ServerConfig and shared infer.Client.
//
// Behavior:
//   - Loads and validates serverCfg.KBsFile fail-fast; ensures IndexDir exists.
//   - Opens each declared KB (loading existing SQLite snapshots without
//     triggering Sync) and stores manifest summaries in the immutable roster.
//   - If any KB fails to open, closes all previously opened KBs (preserving
//     their .db files) and returns an error.
func New(serverCfg config.ServerConfig, inferClient infer.Client) (*Harbor, error) {
	panic("not implemented: harbor.New")
}

// ListKBs returns summaries for all currently online KBs sorted by Name
// (always non-nil; returns an empty slice after Close). Safe for concurrent use.
func (h *Harbor) ListKBs() []KBSummary {
	panic("not implemented: harbor.Harbor.ListKBs")
}

// Health returns harbor liveness ("ok" when open, "closed" after Close) and
// current online KB count. Safe for concurrent use.
func (h *Harbor) Health(ctx context.Context) HealthResult {
	panic("not implemented: harbor.Harbor.Health")
}

// Reload re-reads kbs.yaml, validates it completely, and applies an incremental
// diff to the live roster.
//
// Behavior:
//   - Shares a single lifecycle gate mutex with Close; a caller whose ctx
//     expires while waiting on the gate returns ctx.Err() before reload begins.
//   - Same-name path change is REJECTED during upfront validation (returns
//     ErrInvalidConfig instructing the operator to remove and reload first,
//     then re-add with the new path). This guarantees fixed <kb>.db paths and
//     zero-impact rollback on any validation/open failure.
//   - Validation or initialization failure rejects the entire reload, closes
//     any newly staged KBs (preserving existing .db files), and leaves the live
//     roster untouched.
//   - Diff semantics:
//     * Unchanged (same name, path, summary): kept in place untouched.
//     * Summary-only change: new immutable roster entry pairs the new summary
//       with the existing *kb.KB handle, published atomically with the roster.
//     * Added KB: opened from <index_dir>/<kb>.db without triggering Sync.
//     * Removed KB: delisted first by atomically publishing the new roster,
//       then synchronously drained and deleted via KB.CloseAndRemove before
//       Reload returns. If teardown/cleanup returns an error after the new
//       roster is published, Reload returns both the applied ReloadReport and
//       the cleanup error.
//
// Failure:
//   - Returns ErrClosed if Harbor is closed.
//   - Returns ErrInvalidConfig if kbs.yaml fails validation or changes a KB's path.
func (h *Harbor) Reload(ctx context.Context) (ReloadReport, error) {
	panic("not implemented: harbor.Harbor.Reload")
}

// List delegates to the named KB's List.
// Returns ErrClosed if Harbor is closed (takes precedence), ctx.Err() if
// cancelled, or ErrKBNotFound if the KB is absent or concurrently removed.
func (h *Harbor) List(ctx context.Context, kbName, filterPath string) (ListResult, error) {
	panic("not implemented: harbor.Harbor.List")
}

// Search delegates to the named KB's Search.
// Translates kb.ErrClosed (from concurrent removal) to ErrKBNotFound; returns
// ErrClosed if Harbor itself is closed.
func (h *Harbor) Search(ctx context.Context, kbName string, req SearchRequest) (SearchResult, error) {
	panic("not implemented: harbor.Harbor.Search")
}

// Get delegates to the named KB's Get.
// Translates kb.ErrClosed (from concurrent removal) to ErrKBNotFound; returns
// ErrClosed if Harbor itself is closed.
func (h *Harbor) Get(ctx context.Context, kbName string, req GetRequest) (GetResult, error) {
	panic("not implemented: harbor.Harbor.Get")
}

// Status delegates to the named KB's Status and populates StatusResult.Summary
// from the immutable roster entry.
// Translates kb.ErrClosed (from concurrent removal) to ErrKBNotFound; returns
// ErrClosed if Harbor itself is closed.
func (h *Harbor) Status(ctx context.Context, kbName string) (StatusResult, error) {
	panic("not implemented: harbor.Harbor.Status")
}

// Sync delegates to the named KB's Sync.
// Translates kb.ErrClosed (from concurrent removal) to ErrKBNotFound; returns
// ErrClosed if Harbor itself is closed.
func (h *Harbor) Sync(ctx context.Context, kbName string, opts SyncOptions) (SyncResult, error) {
	panic("not implemented: harbor.Harbor.Sync")
}

// Close acquires the shared lifecycle gate, marks Harbor closed (preventing
// any concurrent Reload from publishing), clears the roster, and gracefully
// closes all online KBs (preserving all .db files on disk).
// Idempotent; safe for concurrent use.
func (h *Harbor) Close(ctx context.Context) error {
	panic("not implemented: harbor.Harbor.Close")
}
