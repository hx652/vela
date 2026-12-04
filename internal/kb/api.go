// Package kb implements the runtime engine for a single knowledge base ("ship").
//
// Each *KB instance owns:
//   - An atomic pointer to an immutable retrieval.Snapshot (lock-free reads);
//   - A single-writer sync scheduler (coalescing, no piggybacking, cancellable);
//   - Its own *store.Store SQLite connection;
//   - Static KB metadata (name, summary, container root, optional host root).
//
// Multiple *KB instances in a harbor are completely isolated from each other
// and may run Sync concurrently.
package kb

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/hx652/vela/internal/infer"
	"github.com/hx652/vela/internal/retrieval"
)

// Sentinel errors returned by KB operations.
var (
	// ErrClosed is returned when Sync or a lifecycle operation is invoked on a
	// KB that has been closed or removed.
	ErrClosed = errors.New("kb: closed")

	// ErrDocNotFound is returned by Get when the requested document does not
	// exist on disk or in the KB.
	ErrDocNotFound = errors.New("kb: document not found")

	// ErrIgnored is returned by Get when the requested path is excluded by
	// .velaignore or built-in ignore rules.
	ErrIgnored = errors.New("kb: path is ignored")

	// ErrInvalidInput is returned for invalid paths (empty, absolute, escaping
	// root, non-.md, Windows drive prefix) or invalid line ranges / limits.
	ErrInvalidInput = errors.New("kb: invalid input")

	// ErrEmbedFingerprintMismatch is returned by Search when embedding is
	// enabled, the KB is non-empty, and the snapshot's embedding fingerprint
	// does not match the active infer.Client (caller must run sync first).
	ErrEmbedFingerprintMismatch = errors.New("kb: embedding fingerprint mismatch; sync required")
)

// Summary is the lightweight descriptor returned by list_kbs and Meta.
type Summary struct {
	Name             string `json:"name"`
	Summary          string `json:"summary"`
	HostPath         string `json:"host_path,omitempty"`
	DocCount         int    `json:"doc_count"`
	LastSyncUnixNano int64  `json:"last_sync_unix_nano,omitempty"`
}

// ListItem describes one indexed Markdown document in ListResult.
type ListItem struct {
	Path          string          `json:"path"`
	Title         string          `json:"title"`
	Summary       string          `json:"summary,omitempty"`
	TotalLines    int             `json:"total_lines"`
	MtimeUnixNano int64           `json:"mtime_unix_nano"`
	Size          int64           `json:"size"`
	Frontmatter   json.RawMessage `json:"frontmatter,omitempty"`
}

// ListResult is returned by KB.List.
type ListResult struct {
	KB    string     `json:"kb"`
	Count int        `json:"count"`
	Items []ListItem `json:"items"`
}

// SearchRequest holds parameters for KB.Search.
type SearchRequest struct {
	Question string   `json:"question"`
	Keywords []string `json:"keywords,omitempty"`
	Limit    *int     `json:"limit,omitempty"`
}

// SearchResult is returned by KB.Search.
type SearchResult struct {
	KB                   string             `json:"kb"`
	Hits                 []retrieval.Hit    `json:"hits"`
	ConfidenceCalibrated bool               `json:"confidence_calibrated"`
	LowConfidence        bool               `json:"low_confidence"`
	Capabilities         infer.Capabilities `json:"capabilities"`
}

// GetRequest holds parameters for KB.Get.
type GetRequest struct {
	Path      string `json:"path"`
	StartLine *int   `json:"start_line,omitempty"`
	EndLine   *int   `json:"end_line,omitempty"`
}

// AttachmentRef describes a local non-Markdown file referenced by a document.
type AttachmentRef struct {
	// Path is the normalized KB-relative path.
	Path string `json:"path"`
	// HostPath is populated when host path prefix mapping is configured.
	HostPath string `json:"host_path,omitempty"`
	// Exists reports whether the referenced file currently exists on disk.
	Exists bool `json:"exists"`
}

// GetResult is returned by KB.Get.
type GetResult struct {
	KB          string              `json:"kb"`
	Path        string              `json:"path"`
	Title       string              `json:"title"`
	Content     string              `json:"content"`
	TotalLines  int                 `json:"total_lines"`
	StartLine   int                 `json:"start_line"`
	EndLine     int                 `json:"end_line"`
	Stale       bool                `json:"stale"`
	Inlinks     []retrieval.LinkRef `json:"inlinks"`
	Outlinks    []retrieval.LinkRef `json:"outlinks"`
	Attachments []AttachmentRef     `json:"attachments"`
}

// PendingChanges summarizes lightweight stat-based drift between disk and index.
type PendingChanges struct {
	Added    int `json:"added"`
	Modified int `json:"modified"`
	Deleted  int `json:"deleted"`
}

// StatusResult is returned by KB.Status.
type StatusResult struct {
	KB                        string             `json:"kb"`
	Summary                   string             `json:"summary"`
	HostPath                  string             `json:"host_path,omitempty"`
	DocCount                  int                `json:"doc_count"`
	ChunkCount                int                `json:"chunk_count"`
	LinkCount                 int                `json:"link_count"`
	LastSyncUnixNano          int64              `json:"last_sync_unix_nano,omitempty"`
	EmbedFingerprint          string             `json:"embed_fingerprint,omitempty"`
	EmbedFingerprintMatch     bool               `json:"embed_fingerprint_match"`
	Pending                   PendingChanges     `json:"pending"`
	Capabilities              infer.Capabilities `json:"capabilities"`
	InferenceHealth           infer.HealthReport `json:"inference_health"`
}

// SyncOptions configures a single KB.Sync invocation.
type SyncOptions struct {
	// Full forces re-parsing and re-embedding all documents even if mtime/hash
	// matches the persisted index.
	Full bool `json:"full,omitempty"`
}

// SyncResult summarizes the outcome of one completed sync round.
type SyncResult struct {
	KB           string `json:"kb"`
	Added        int    `json:"added"`
	Updated      int    `json:"updated"`
	Touched      int    `json:"touched"`
	Deleted      int    `json:"deleted"`
	Skipped      int    `json:"skipped"`
	FullReembed  bool   `json:"full_reembed"`
	DurationMS   int64  `json:"duration_ms"`
}

// Options configures Open for one KB instance.
type Options struct {
	Name         string
	Summary      string
	RootPath     string       // resolved, symlink-evaluated absolute directory
	HostRootPath string       // optional mapped host root directory
	DBPath       string       // absolute path to <index_dir>/<kb>.db
	Infer        infer.Client // required shared inference client
}

// KB is an opaque, concurrency-safe handle to a single knowledge base instance.
type KB struct {
	_ struct{}
}

// Open initializes a KB instance by opening its SQLite store and loading the
// initial immutable Snapshot into memory.
//
// Behavior:
//   - Purely local: does NOT trigger Sync and does NOT require external
//     inference services to be reachable.
//   - Enforces store.ErrRootMismatch fail-fast if an existing DB belongs to a
//     different RootPath.
//
// Failure:
//   - Returns an error if options are invalid, RootPath cannot be opened as a
//     directory root, or store initialization/loading fails.
func Open(opts Options) (*KB, error) {
	panic("not implemented: kb.Open")
}

// Meta returns the KB's current summary metadata. Safe for concurrent use.
func (k *KB) Meta() Summary {
	panic("not implemented: kb.KB.Meta")
}

// UpdateSummary atomically updates the KB's summary description in place
// without disturbing the active snapshot, SQLite connection, or running sync.
// Safe for concurrent use.
func (k *KB) UpdateSummary(summary string) {
	panic("not implemented: kb.KB.UpdateSummary")
}

// List returns indexed documents matching filterPath from the current immutable
// Snapshot without touching disk or SQLite. Safe for concurrent use.
func (k *KB) List(filterPath string) (ListResult, error) {
	panic("not implemented: kb.KB.List")
}

// Search executes hybrid retrieval against the current immutable Snapshot.
//
// Behavior:
//   - Lock-free against concurrent Sync; validates req.Question non-empty and
//     optional req.Limit >= 1.
//   - When embedding is enabled and the KB has DocCount > 0, checks
//     snap.Meta().EmbedFingerprint == infer.VectorFingerprint() before querying.
//   - Safe for concurrent use.
//
// Failure:
//   - Returns ErrInvalidInput for invalid parameters.
//   - Returns ErrEmbedFingerprintMismatch if vector coordinates do not match.
//   - Propagates infer.ErrUnavailable / infer.ErrInvalidResponse / ctx errors.
func (k *KB) Search(ctx context.Context, req SearchRequest) (SearchResult, error) {
	panic("not implemented: kb.KB.Search")
}

// Get reads a Markdown document from disk (respecting .velaignore and root
// confinement), slices requested lines using markdown.SplitLines, attaches
// snapshot inlinks/outlinks, and extracts local attachments with host path
// mapping and live os.Stat existence checks.
//
// Behavior:
//   - end_line > total_lines is clamped to total_lines (not an error).
//   - 0-line empty files return ("", 0, 0, 0) for any valid line request.
//   - Safe for concurrent use.
//
// Failure:
//   - Returns ErrInvalidInput for invalid paths or invalid line ranges
//     (start_line <= 0, end_line <= 0, start_line > end_line, or
//     start_line > total_lines on non-empty files).
//   - Returns ErrIgnored if path matches .velaignore or built-in exclusions.
//   - Returns ErrDocNotFound if the file does not exist.
func (k *KB) Get(ctx context.Context, req GetRequest) (GetResult, error) {
	panic("not implemented: kb.KB.Get")
}

// Status reports index counts, lightweight stat-based pending disk changes,
// capability flags, and live inference health. Safe for concurrent use.
func (k *KB) Status(ctx context.Context) (StatusResult, error) {
	panic("not implemented: kb.KB.Status")
}

// Sync runs or schedules an incremental (or Full) synchronization round.
//
// Behavior:
//   - Single-writer per KB with coalescing and strict no-piggybacking: a call
//     arriving while a round is already running waits for a subsequent round so
//     changes persisted before the call are guaranteed to be observed.
//   - If multiple callers share one pending round, cancelling one caller's ctx
//     only decrements its waiter count; the round cancels only when all waiters
//     cancel (or the KB closes).
//   - All disk scanning, hashing, Markdown parsing, and embedding calls happen
//     outside SQLite transactions; mid-flight file edits are skipped via
//     optimistic hash re-check (and prevent fingerprint promotion on full
//     re-embed). After commit, Snapshot reload uses context.Background().
//   - Safe for concurrent use.
//
// Failure:
//   - Returns ErrClosed if KB is closed before or while waiting.
//   - Returns an error if disk walk encounters non-ErrNotExist I/O/permission
//     errors, .velaignore has unsupported syntax, inference fails, or SQLite
//     commit fails.
func (k *KB) Sync(ctx context.Context, opts SyncOptions) (SyncResult, error) {
	panic("not implemented: kb.KB.Sync")
}

// Close cancels any running or queued Sync, waits for the active sync worker
// to exit cleanly, and closes SQLite while preserving the .db file on disk.
// Idempotent; safe for concurrent use.
func (k *KB) Close(ctx context.Context) error {
	panic("not implemented: kb.KB.Close")
}

// CloseAndRemove performs Close and, once SQLite is closed, deletes the .db
// file along with any WAL sidecars ("-wal", "-shm"). Used when a KB is removed
// or repointed during Harbor.Reload.
func (k *KB) CloseAndRemove(ctx context.Context) error {
	panic("not implemented: kb.KB.CloseAndRemove")
}
