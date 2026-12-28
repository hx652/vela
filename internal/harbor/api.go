// Package harbor is the multi-KB living facade that owns the roster of active
// *kb.KB instances, routes all 6 read-only operations and Sync by KB name, and
// coordinates atomic hot-reloading of kbs.yaml with two-phase synchronous
// offline cleanup on KB removal.
package harbor

import (
	"context"
	"errors"
	"log/slog"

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
type ListKBsResult struct {
	KBs []KBSummary `json:"kbs"`
}

// ReloadResult summarizes the roster changes applied by Harbor.Reload.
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
	impl any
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
	panic("not implemented: harbor.Open")
}

// ListKBs returns summaries, indexed document counts, and declared meta_files
// for all active knowledge bases in configured roster order.
//
// Never loads SearchData. Safe for concurrent calls.
// Returns ErrClosed if Harbor is closed.
func (h *Harbor) ListKBs(ctx context.Context) (ListKBsResult, error) {
	panic("not implemented: Harbor.ListKBs")
}

// GetMeta routes to the named KB's GetMeta.
//
// Failure:
//   - Returns an error wrapping ErrUnknownKB (guiding the caller to call
//     list_kbs) if kbName is not in the active roster.
//   - Returns ErrClosed if Harbor is closed.
func (h *Harbor) GetMeta(ctx context.Context, kbName string) (kb.MetaResult, error) {
	panic("not implemented: Harbor.GetMeta")
}

// List routes to the named KB's List.
//
// Failure:
//   - Returns an error wrapping ErrUnknownKB (guiding the caller to call
//     list_kbs) if kbName is not in the active roster.
//   - Returns ErrClosed if Harbor is closed.
func (h *Harbor) List(ctx context.Context, kbName string, req kb.ListRequest) (kb.ListResult, error) {
	panic("not implemented: Harbor.List")
}

// Search routes to the named KB's Search.
//
// Failure:
//   - Returns an error wrapping ErrUnknownKB (guiding the caller to call
//     list_kbs) if kbName is not in the active roster.
//   - Returns ErrClosed if Harbor is closed.
func (h *Harbor) Search(ctx context.Context, kbName string, req retrieval.SearchRequest) (retrieval.SearchResult, error) {
	panic("not implemented: Harbor.Search")
}

// Get routes to the named KB's Get.
//
// Failure:
//   - Returns an error wrapping ErrUnknownKB (guiding the caller to call
//     list_kbs) if kbName is not in the active roster.
//   - Returns ErrClosed if Harbor is closed.
func (h *Harbor) Get(ctx context.Context, kbName string, req kb.GetRequest) (kb.GetResult, error) {
	panic("not implemented: Harbor.Get")
}

// Status routes to the named KB's Status.
//
// Failure:
//   - Returns an error wrapping ErrUnknownKB (guiding the caller to call
//     list_kbs) if kbName is not in the active roster.
//   - Returns ErrClosed if Harbor is closed.
func (h *Harbor) Status(ctx context.Context, kbName string) (kb.StatusResult, error) {
	panic("not implemented: Harbor.Status")
}

// Sync routes to the named KB's Sync.
//
// Failure:
//   - Returns an error wrapping ErrUnknownKB (guiding the caller to call
//     list_kbs) if kbName is not in the active roster.
//   - Returns ErrClosed if Harbor is closed.
func (h *Harbor) Sync(ctx context.Context, kbName string, opts kb.SyncOptions) (kb.SyncResult, error) {
	panic("not implemented: Harbor.Sync")
}

// Reload re-reads and strictly validates KBsConfigPath and reconciles the
// active KB roster.
//
// Behavior:
//   - Serialized so concurrent Reload calls never race.
//   - Strict fail-fast validation: if kbs.yaml cannot be read or fails
//     validation (including .velaignore vs meta_files conflicts on any added or
//     updated KB), the entire active roster remains completely untouched and an
//     error is returned.
//   - Removed KBs undergo two-phase synchronous offline BEFORE Reload returns:
//     (1) unpublish from the active roster so new requests immediately see
//     ErrUnknownKB; (2) cancel any in-flight Sync, wait for drain, Close()
//     SQLite, and delete <IndexDir>/<name>.db, -wal, and -shm files on disk.
//   - Added KBs are opened and published to the active roster.
//   - Updated KBs with the same root path update in-place via KB.UpdateConfig
//     (recording ContentScopeChanged when applicable); if a KB's root path
//     changed, it is taken offline (same two-phase cleanup) and reopened at the
//     new root path, and reported in both Updated and ContentScopeChanged.
//   - Safe for concurrent calls.
//
// Failure:
//   - Returns ErrClosed if Harbor is closed.
//   - Returns validation or open errors without partially corrupting the roster.
func (h *Harbor) Reload(ctx context.Context) (ReloadResult, error) {
	panic("not implemented: Harbor.Reload")
}

// Close shuts down Harbor and closes all managed *kb.KB instances.
//
// Behavior:
//   - Idempotent: subsequent Close calls return nil.
//   - Safe for concurrent calls.
func (h *Harbor) Close() error {
	panic("not implemented: Harbor.Close")
}
