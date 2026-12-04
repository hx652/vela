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
	Name     string `json:"name"`
	Summary  string `json:"summary"`
	HostPath string `json:"host_path,omitempty"`
	DocCount int    `json:"doc_count"`
	LastSync string `json:"last_sync,omitempty"`
}

// ListRequest holds parameters for KB.List.
type ListRequest struct {
	// Path is an optional path prefix filter. A trailing '/' restricts
	// matches to documents under that directory.
	Path string `json:"path,omitempty"`
	// Sort controls ordering: "" or "path" (default, ascending by Path),
	// "updated" (newest updated first), or "created" (newest created first).
	Sort string `json:"sort,omitempty"`
	// Limit optionally caps the number of returned items (must be >= 1).
	Limit *int `json:"limit,omitempty"`
}

// ListItem describes one indexed Markdown document in ListResult.
type ListItem struct {
	Path        string          `json:"path"`
	Title       string          `json:"title"`
	Summary     string          `json:"summary,omitempty"`
	Created     string          `json:"created,omitempty"`
	Updated     string          `json:"updated,omitempty"`
	Mtime       string          `json:"mtime,omitempty"`
	TotalLines  int             `json:"total_lines"`
	Frontmatter json.RawMessage `json:"frontmatter,omitempty"`
}

// ListResult is returned by KB.List.
type ListResult struct {
	KB    string     `json:"kb"`
	Total int        `json:"total"`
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
	LastSync                  string             `json:"last_sync,omitempty"`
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

// Re-exported nested types so harbor can expose them cleanly under the DAG.
type (
	Hit             = retrieval.Hit
	OtherLocation   = retrieval.OtherLocation
	LinkRef         = retrieval.LinkRef
	Capabilities    = infer.Capabilities
	EndpointHealth  = infer.EndpointHealth
	HealthReport    = infer.HealthReport
)

// Options configures Open for one KB instance.
type Options struct {
	Name         string
	RootPath     string       // resolved, symlink-evaluated absolute directory
	HostRootPath string       // optional mapped host root directory
	DBPath       string       // absolute path to <index_dir>/<kb>.db
	Infer        infer.Client // required shared inference client
}

// KB is an opaque, concurrency-safe handle to a single knowledge base instance.
// Note: KB does not store the mutable manifest Summary description; Harbor owns
// Summary inside its immutable roster entries so reload updates are atomic.
type KB struct {
	eng *engine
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
	eng, err := openEngine(opts)
	if err != nil {
		return nil, err
	}
	return &KB{eng: eng}, nil
}

// Meta returns the KB's current metadata (Name, HostPath, DocCount, LastSync).
// LastSync is formatted as an RFC3339 UTC timestamp (empty when never synced).
// Summary is left empty for Harbor to populate from its immutable roster entry.
// Safe for concurrent use.
func (k *KB) Meta() Summary {
	return k.eng.meta()
}

// List returns indexed documents matching req from the current immutable
// Snapshot without touching disk or SQLite.
//
// Behavior:
//   - Preserves a trailing '/' on req.Path so directory-only filtering works.
//   - Promotes frontmatter "created" and "updated" (case-insensitive) to
//     top-level ListItem fields, formatting midnight-UTC timestamps (such as
//     YAML dates parsed as "2026-12-04T00:00:00Z") compactly as "2026-12-04"
//     and otherwise preserving a clean RFC3339 or raw string date.
//   - Strips promoted keys ("title", "summary", "created", "updated",
//     case-insensitive) from ListItem.Frontmatter; sets Frontmatter to nil
//     (omitted in JSON) when no extra custom keys remain.
//   - Formats Mtime as an RFC3339 UTC timestamp (omitted if <= 0).
//   - Orders matched documents according to req.Sort:
//     * "" or "path" (default): Path ascending.
//     * "updated": updated timestamp (fallback created, fallback file mtime)
//       descending, tie-broken by file mtime descending then Path ascending.
//     * "created": created timestamp (fallback file mtime) descending,
//       tie-broken by file mtime descending then Path ascending.
//   - Sets ListResult.Total to the total number of matched documents before
//     applying req.Limit, and ListResult.Count to len(Items).
//   - Safe for concurrent use; after Close, returns ErrClosed.
//
// Failure:
//   - Returns ErrClosed if KB is closed.
//   - Returns ErrInvalidInput if req.Path is invalid (absolute, contains "..",
//     or starts with a Windows drive prefix), req.Sort is not "", "path",
//     "updated", or "created", or req.Limit is non-nil and <= 0.
func (k *KB) List(req ListRequest) (ListResult, error) {
	return k.eng.list(req)
}

// Search executes hybrid retrieval against the current immutable Snapshot.
//
// Behavior:
//   - Lock-free against concurrent Sync; validates trimmed req.Question is
//     non-empty and optional req.Limit >= 1 (values > MaxSearchLimit are clamped).
//   - On an empty KB (DocCount == 0), returns an empty Hits slice immediately
//     without calling infer.Embed or infer.Rerank; ConfidenceCalibrated and
//     LowConfidence match retrieval.Search's zero-hit behavior (both true when
//     caps.Rerank && caps.RerankCalibrated).
//   - When embedding is enabled and DocCount > 0, checks
//     snap.Meta().EmbedFingerprint == infer.VectorFingerprint() before querying.
//   - Propagates infer.Capabilities().RerankCalibrated into retrieval.Search.
//   - Safe for concurrent use.
//
// Failure:
//   - Returns ErrClosed if KB is closed.
//   - Returns ErrInvalidInput for invalid parameters.
//   - Returns ErrEmbedFingerprintMismatch if vector coordinates do not match.
//   - Propagates infer errors and caller ctx errors.
func (k *KB) Search(ctx context.Context, req SearchRequest) (SearchResult, error) {
	return k.eng.search(ctx, req)
}

// Get reads a Markdown document from disk (respecting .velaignore and root
// confinement), slices requested lines using markdown.SplitLines, attaches
// snapshot inlinks/outlinks, and extracts local attachments with host path
// mapping and live os.Stat existence checks.
//
// Behavior:
//   - Readable non-ignored .md files on disk succeed even if not yet indexed
//     in the snapshot (with Stale=true, Title derived via markdown.Parse, and
//     empty Inlinks/Outlinks).
//   - Stale is true iff the document is absent from the captured snapshot OR
//     its raw-content SHA-256 differs from the snapshot's Document.ContentHash.
//   - When StartLine is nil it defaults to 1; when EndLine is nil it defaults
//     to TotalLines; EndLine > TotalLines is clamped to TotalLines.
//   - Lines in Content are joined with "\n" (no trailing newline).
//   - 0-line empty files return ("", 0, 0, 0) for any valid line request
//     (nil bounds or positive StartLine <= EndLine).
//   - Safe for concurrent use.
//
// Failure:
//   - Returns ErrClosed if KB is closed.
//   - Returns ErrInvalidInput for invalid paths, symlinks resolving to
//     non-.md targets, or invalid line ranges (StartLine <= 0, EndLine <= 0,
//     StartLine > EndLine, or StartLine > TotalLines on non-empty files).
//   - Returns ErrIgnored if path (or its resolved in-root symlink target)
//     matches .velaignore or built-in exclusions.
//   - Returns ignore.ErrUnsupportedSyntax if .velaignore has invalid syntax.
//   - Returns ErrDocNotFound if the file does not exist on disk.
func (k *KB) Get(ctx context.Context, req GetRequest) (GetResult, error) {
	return k.eng.get(ctx, req)
}

// Status reports index counts, lightweight stat-based pending disk changes,
// capability flags, and live inference health.
//
// Behavior:
//   - EmbedFingerprintMatch is true when embedding is disabled, or DocCount==0,
//     or snap.Meta().EmbedFingerprint == infer.VectorFingerprint().
//   - StatusResult.Summary is populated by Harbor from its immutable roster.
//   - Safe for concurrent use.
//
// Failure:
//   - Returns ErrClosed if KB is closed.
//   - Returns ignore.ErrUnsupportedSyntax if .velaignore has invalid syntax.
func (k *KB) Status(ctx context.Context) (StatusResult, error) {
	return k.eng.status(ctx)
}

// Sync runs or schedules an incremental (or Full) synchronization round.
//
// Behavior:
//   - Single-writer per KB with coalescing and strict no-piggybacking: a call
//     arriving while a round is already running waits for a subsequent round so
//     changes persisted before the call are guaranteed to be observed.
//   - Option merging: if any waiter coalesced into a pending round requests
//     Full: true, that pending round is upgraded to Full: true.
//   - Waiter cancellation: if one of multiple waiters cancels ctx, it returns
//     ctx.Err() promptly without aborting the round; the round cancels only
//     when all waiters cancel (or Close is called).
//   - Automatic full re-embed: if embedding is enabled and the active
//     VectorFingerprint differs from the persisted meta fingerprint, the round
//     performs a full re-embed (FullReembed=true). When embedding is disabled
//     and a sync round commits any vectorless upserts, the persisted embedding
//     fingerprint is cleared to "" so re-enabling the previous embedding model
//     later triggers a clean full re-embed.
//   - All-or-nothing fingerprint transition: if a fingerprint transition
//     (full re-embed due to fingerprint change) encounters ANY mid-flight file
//     edit (optimistic hash mismatch), the entire transition is aborted without
//     committing mixed vectors or promoting the fingerprint, returning an error
//     so the next sync retries cleanly.
//   - For normal incremental rounds (same fingerprint), mid-flight edited files
//     are skipped (counted in SyncResult.Skipped) and left for the next round.
//   - Snapshot reload recovery: after SQLite commits, Snapshot reload runs with
//     context.Background(). If reload still fails, Sync marks the KB as needing
//     snapshot publication and returns an error; the next Sync retries
//     publication even when the disk diff is empty.
//   - Safe for concurrent use.
//
//   - Symlink handling during disk scans (shared by Sync and Status): skips
//     broken symlinks and symlinks resolving to ignored or non-.md targets, and
//     aborts with an error on symlinks that escape the KB root or form loops.
//
// Failure:
//   - Returns ErrClosed if KB is closed before or while waiting.
//   - Returns ctx.Err() if this caller's context is cancelled.
//   - Returns an error on non-ErrNotExist disk I/O errors, malformed
//     .velaignore, inference failure, or SQLite/snapshot failure.
func (k *KB) Sync(ctx context.Context, opts SyncOptions) (SyncResult, error) {
	return k.eng.sync(ctx, opts)
}

// Close stops accepting new operations, cancels any running or queued Sync
// (waking queued waiters with ErrClosed), waits for in-flight operations and
// the sync worker to exit cleanly until ctx expires, and closes SQLite while
// preserving the .db file on disk.
//
// Failure:
//   - If ctx expires before in-flight work finishes, returns ctx.Err() without
//     closing SQLite so active workers are never torn down underneath.
//   - Idempotent once closed; safe for concurrent use.
func (k *KB) Close(ctx context.Context) error {
	return k.eng.close(ctx)
}

// CloseAndRemove performs Close and, ONLY if Close succeeds cleanly, deletes
// the .db file along with any WAL sidecars ("-wal", "-shm"). Calling
// CloseAndRemove after an earlier successful Close still deletes the .db files.
func (k *KB) CloseAndRemove(ctx context.Context) error {
	return k.eng.closeAndRemove(ctx)
}
