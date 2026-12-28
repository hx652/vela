// Package harbor is the multi-KB living facade that owns the roster of active
// *kb.KB instances, routes all 6 read-only operations and Sync by KB name, and
// coordinates atomic hot-reloading of kbs.yaml with two-phase synchronous
// offline cleanup on KB removal.
//
// All methods accepting ctx require ctx != nil and preserve caller
// context.Canceled / context.DeadlineExceeded as well as underlying
// kb/scope/infer/retrieval errors for errors.Is and errors.As.
package harbor

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"

	"github.com/hx652/vela/internal/config"
	"github.com/hx652/vela/internal/infer"
	"github.com/hx652/vela/internal/kb"
	"github.com/hx652/vela/internal/retrieval"
)

// Sentinel errors returned by Harbor operations.
// Callers should inspect them with errors.Is.
var (
	// ErrUnknownKB is returned when an operation references a KB name not in
	// the active roster. The formatted error message explicitly guides callers
	// to call list_kbs to discover available knowledge bases.
	ErrUnknownKB = errors.New("harbor: unknown knowledge base")

	// ErrClosed is returned when an operation is invoked after Harbor.Close.
	ErrClosed = errors.New("harbor: closed")

	// ErrReloadCleanup is returned (wrapped) by Reload when the new roster was
	// successfully published and is live, but post-publish cleanup (closing a
	// removed/replaced KB or deleting its .db/-wal/-shm files) encountered one
	// or more errors. Callers checking errors.Is(err, harbor.ErrReloadCleanup)
	// know the new configuration took effect while cleanup needs attention.
	ErrReloadCleanup = errors.New("harbor: reload published but cleanup failed")

	// ErrReloadReplace is returned (wrapped) by Reload when a same-name
	// root-path replacement took the old KB offline (and deleted its old .db)
	// but opening the replacement KB at the new root path failed. That KB
	// remains offline (other active KBs remain available), ReloadResult reports
	// the actually applied changes, and a subsequent Reload may retry.
	ErrReloadReplace = errors.New("harbor: reload root-path replacement failed after offline")
)

// Options configures a Harbor instance opened via Open.
type Options struct {
	// ServerConfig is the validated static server configuration.
	ServerConfig config.ServerConfig

	// KBsConfigPath is the filesystem path to kbs.yaml, loaded on Open and
	// re-read on Reload.
	KBsConfigPath string

	// Embedder is the shared external embedder injected into all managed KBs.
	Embedder infer.Embedder

	// Reranker is the shared external reranker injected into all managed KBs.
	Reranker infer.Reranker

	// Logger is an optional structured logger (defaults to slog.Default()).
	Logger *slog.Logger
}

// KBSummary describes one active knowledge base in ListKBsResult.
type KBSummary struct {
	Name      string   `json:"name"`
	Summary   string   `json:"summary"`
	DocCount  int      `json:"doc_count"`
	MetaFiles []string `json:"meta_files"`
}

// ListKBsResult is the output of Harbor.ListKBs.
// KBs and each KBSummary.MetaFiles are always independent, non-nil slices ([]
// when empty) on success.
type ListKBsResult struct {
	KBs []KBSummary `json:"kbs"`
}

// ReloadResult summarizes the roster changes applied by Harbor.Reload.
// All slices are non-nil ([] when empty) whenever a reload publishes.
type ReloadResult struct {
	// Added lists names of newly registered KBs.
	Added []string `json:"added"`

	// Removed lists names of KBs taken offline (unpublished, closed, and their
	// SQLite .db/-wal/-shm files deleted before Reload returns).
	Removed []string `json:"removed"`

	// Updated lists names of existing KBs whose configuration (e.g. summary,
	// meta_files, or path) changed.
	Updated []string `json:"updated"`

	// ContentScopeChanged lists names of existing KBs whose effective content
	// scope (meta_files or .velaignore rules) changed and therefore need a Sync
	// to reconcile their index.
	ContentScopeChanged []string `json:"content_scope_changed"`
}

// Harbor is the opaque living facade managing multiple *kb.KB instances.
//
// All exported methods are safe for concurrent use by multiple goroutines.
// The caller that opens Harbor via Open must call Close on shutdown.
type Harbor struct {
	serverCfg      config.ServerConfig
	kbsConfigPath  string
	hostPathMapper config.HostPathMapper
	embedder       infer.Embedder
	reranker       infer.Reranker
	logger         *slog.Logger

	roster          atomic.Pointer[roster]
	reloadMu        sync.Mutex
	pendingCleanups map[string]pendingCleanup // guarded by reloadMu
	closed          atomic.Bool
}

// Open validates options, loads KBsConfigPath, builds the HostPathMapper, and
// opens every configured *kb.KB.
//
// Behavior:
//   - Ensures ServerConfig.IndexDir exists.
//   - Opens KBs lazily (no SearchData loaded, no automatic Sync).
//   - If opening any KB fails, closes all already-opened KBs before returning
//     the error so no SQLite handles leak.
//
// Failure:
//   - Returns config.ErrInvalidConfig on invalid kbs.yaml or HostPathMap.
//   - Returns kb/scope/SQLite errors if any KB fails to open.
func Open(ctx context.Context, opts Options) (*Harbor, error) {
	return openHarbor(ctx, opts)
}

// ListKBs returns summaries, indexed document counts, and declared meta_files
// for all active knowledge bases in configured roster order.
//
// Never loads SearchData. Safe for concurrent calls.
// Returns ErrClosed if Harbor is closed.
func (h *Harbor) ListKBs(ctx context.Context) (ListKBsResult, error) {
	return h.listKBs(ctx)
}

// GetMeta routes to the named KB's GetMeta.
//
// Failure:
//   - Returns an error wrapping ErrUnknownKB (guiding the caller to call
//     list_kbs) if kbName is not in the active roster.
//   - Returns ErrClosed if Harbor is closed.
func (h *Harbor) GetMeta(ctx context.Context, kbName string) (kb.MetaResult, error) {
	return h.getMeta(ctx, kbName)
}

// List routes to the named KB's List.
//
// Failure:
//   - Returns an error wrapping ErrUnknownKB (guiding the caller to call
//     list_kbs) if kbName is not in the active roster.
//   - Returns ErrClosed if Harbor is closed.
func (h *Harbor) List(ctx context.Context, kbName string, req kb.ListRequest) (kb.ListResult, error) {
	return h.list(ctx, kbName, req)
}

// Search routes to the named KB's Search.
//
// Failure:
//   - Returns an error wrapping ErrUnknownKB (guiding the caller to call
//     list_kbs) if kbName is not in the active roster.
//   - Returns ErrClosed if Harbor is closed.
func (h *Harbor) Search(ctx context.Context, kbName string, req retrieval.SearchRequest) (retrieval.SearchResult, error) {
	return h.search(ctx, kbName, req)
}

// Get routes to the named KB's Get.
//
// Failure:
//   - Returns an error wrapping ErrUnknownKB (guiding the caller to call
//     list_kbs) if kbName is not in the active roster.
//   - Returns ErrClosed if Harbor is closed.
func (h *Harbor) Get(ctx context.Context, kbName string, req kb.GetRequest) (kb.GetResult, error) {
	return h.get(ctx, kbName, req)
}

// Status routes to the named KB's Status.
//
// Failure:
//   - Returns an error wrapping ErrUnknownKB (guiding the caller to call
//     list_kbs) if kbName is not in the active roster.
//   - Returns ErrClosed if Harbor is closed.
func (h *Harbor) Status(ctx context.Context, kbName string) (kb.StatusResult, error) {
	return h.status(ctx, kbName)
}

// Sync routes to the named KB's Sync.
//
// Failure:
//   - Returns an error wrapping ErrUnknownKB (guiding the caller to call
//     list_kbs) if kbName is not in the active roster.
//   - Returns ErrClosed if Harbor is closed.
func (h *Harbor) Sync(ctx context.Context, kbName string, opts kb.SyncOptions) (kb.SyncResult, error) {
	return h.sync(ctx, kbName, opts)
}

// Reload re-reads and strictly validates KBsConfigPath and reconciles the
// active KB roster.
//
// Behavior:
//   - Requires ctx != nil.
//   - Serialized against concurrent Reload and Close calls; a closed Harbor
//     never publishes a new roster and returns ErrClosed.
//   - Phase 1 (pre-publish validation & prep): reads and validates kbs.yaml
//     fail-fast (including .velaignore vs meta_files conflicts on any added,
//     updated, or replaced KB), prepares same-root updates via
//     KB.PrepareConfigUpdate without mutating live KBs, retries any pending
//     cleanups for KBs being re-added, and opens added KBs. If pre-publish
//     validation or preparation fails, the entire active roster and all live
//     KBs remain completely untouched (returning an error NOT wrapping
//     ErrReloadCleanup). If a KB being re-added still has a failed cleanup from
//     an earlier Reload, its dirty storage location is not reused, the active
//     roster remains untouched, and Reload returns an error wrapping
//     ErrReloadCleanup.
//   - Phase 2 (publish & synchronous offline cleanup):
//     * Updated KBs with the same root path commit their prepared updates
//       in-place via KB.ApplyConfigUpdate (recording ContentScopeChanged when
//       applicable).
//     * Removed KBs are unpublished from the active roster first (new requests
//       immediately see ErrUnknownKB), then their in-flight Sync is cancelled,
//       active operations drain, SQLite is closed, and <IndexDir>/<name>.db,
//       -wal, and -shm files are deleted on disk BEFORE Reload returns.
//     * Same-name root-path changes are handled as offline-and-reopen: the old
//       KB is unpublished, closed, and its old .db/-wal/-shm files are deleted
//       before opening and publishing the new KB at the new root path; when
//       successful, the KB is reported in both Updated and ContentScopeChanged.
//       If old KB cleanup did not complete, its storage location MUST NOT be
//       reused for the replacement KB. If the old KB was taken offline and
//       deleted but kb.Open fails on the new root path, that KB remains offline
//       (other active KBs remain available), Reload returns the actually
//       applied ReloadResult together with an error wrapping ErrReloadReplace,
//       and a subsequent Reload may retry.
//     * Added KBs opened in Phase 1 are published to the active roster.
//     * Any failed offline cleanup is tracked across subsequent Reload calls
//       (retrying opportunistically even when no roster changes occur, and
//       blocking re-add/reuse of that KB's storage location until cleanup
//       succeeds).
//   - If post-publish cleanup (or a tracked pending cleanup retry) fails,
//     Reload returns the populated ReloadResult together with an error wrapping
//     ErrReloadCleanup so callers know the new config is live while cleanup
//     requires attention.
//   - Safe for concurrent calls.
//
// Failure:
//   - Returns ErrClosed if Harbor is closed (or closes before publish).
//   - Returns pre-publish validation/open errors with the prior roster intact.
//   - Returns ReloadResult + ErrReloadReplace if a same-name root-path
//     replacement fails after taking the old KB offline.
//   - Returns ReloadResult + ErrReloadCleanup on post-publish cleanup errors.
func (h *Harbor) Reload(ctx context.Context) (ReloadResult, error) {
	return h.reload(ctx)
}

// Close performs graceful shutdown of Harbor and closes all managed *kb.KB
// instances.
//
// Behavior:
//   - Serialized with Reload so no concurrent Reload can publish a new roster
//     after Close begins.
//   - Does NOT delete any SQLite .db/-wal/-shm files on disk (unlike KB
//     removal during Reload).
//   - Idempotent: subsequent Close calls return nil.
//   - Safe for concurrent calls.
func (h *Harbor) Close() error {
	return h.close()
}
