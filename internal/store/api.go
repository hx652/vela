// Package store manages SQLite persistence for a single knowledge base
// (<index_dir>/<kb>.db).
//
// It hides all SQL statements, schema migrations, and DSN PRAGMA configuration
// behind an opaque *Store handle. Callers (internal/kb) are responsible for
// serializing writes via a single-writer scheduler; Store does not layer extra
// write locks on top.
package store

import (
	"context"
	"errors"

	"github.com/hx652/vela/internal/retrieval"
)

// CurrentSchemaVersion is the persisted SQLite schema version stored in meta.
const CurrentSchemaVersion = 1

// Sentinel errors returned by Store operations.
var (
	// ErrRootMismatch is returned by Open when an existing database's meta
	// root_path differs from expectedRootPath (fail-fast against misconfigured
	// or swapped directories).
	ErrRootMismatch = errors.New("store: database root path mismatch")

	// ErrClosed is returned when a Store method is called after Close.
	ErrClosed = errors.New("store: database closed")
)

// DocStat is the lightweight per-document record used by sync to detect
// modified, untouched, and deleted files before reading content.
type DocStat struct {
	Path          string
	MtimeUnixNano int64
	Size          int64
	ContentHash   string
}

// UpsertDoc bundles a parsed document with its chunks (including optional
// vectors) and outlinks for atomic persistence in ApplySyncBatch.
type UpsertDoc struct {
	Document retrieval.Document
	Chunks   []retrieval.Chunk
	Outlinks []retrieval.Link
}

// TouchDoc updates only (MtimeUnixNano, Size) for a file whose content hash
// did not change, preventing status from reporting perpetual drift.
type TouchDoc struct {
	Path          string
	MtimeUnixNano int64
	Size          int64
}

// SyncBatch describes one atomic write transaction produced by a sync round.
type SyncBatch struct {
	Upserts             []UpsertDoc
	Touches             []TouchDoc
	Deletes             []string
	LastSyncUnixNano    int64
	UpdateEmbedFP       bool
	NewEmbedFingerprint string
}

// Store is an opaque handle to a single knowledge base's SQLite database.
type Store struct {
	impl *storeImpl
}

// Open opens or initializes the SQLite database at dbPath for expectedRootPath.
//
// Behavior:
//   - Creates missing parent directories of dbPath (0o755) if needed.
//   - Constructs the SQLite DSN using url.URL so paths with '?', '#', or spaces
//     cannot break connection parameters; sets foreign_keys=on,
//     busy_timeout=5000, and journal_mode=wal via DSN, and enforces
//     MaxOpenConns(1) / MaxIdleConns(1).
//   - Verifies active journal_mode after open ("wal", or "memory" for ":memory:"
//     test databases).
//   - Inspects sqlite_master before creating tables: initializes schema only
//     when meta table does not exist, or drops and recreates derived tables
//     when meta.schema_version != CurrentSchemaVersion. Lock or corruption
//     errors are returned without wiping data.
//   - Persists expectedRootPath in meta on fresh initialization; on existing
//     databases, verifies meta.root_path == expectedRootPath.
//
// Failure:
//   - Returns ErrRootMismatch if an existing database belongs to another root.
//   - Returns an error if the database cannot be opened, locked, or verified.
func Open(dbPath, expectedRootPath string) (*Store, error) {
	return openStore(dbPath, expectedRootPath)
}

// LoadSnapshotData reads the entire meta, documents, chunks, and links tables
// in a consistent read so the caller can construct an immutable Snapshot.
//
// Failure:
//   - Returns ErrClosed if Store has been closed, or any SQLite/context error.
func (s *Store) LoadSnapshotData(ctx context.Context) (retrieval.SnapshotData, error) {
	return s.loadSnapshotData(ctx)
}

// ListDocumentStats returns lightweight (mtime, size, hash) stats keyed by
// document path for incremental sync diffing.
//
// Failure:
//   - Returns ErrClosed if Store has been closed, or any SQLite/context error.
func (s *Store) ListDocumentStats(ctx context.Context) (map[string]DocStat, error) {
	return s.listDocumentStats(ctx)
}

// ApplySyncBatch commits all changes from one sync round in a single short
// SQLite transaction.
//
// Behavior:
//   - Uses INSERT ... ON CONFLICT(path) DO UPDATE (never INSERT OR REPLACE) so
//     unchanged or metadata-only updates never trigger ON DELETE CASCADE.
//   - Replaces chunks and links only for documents in batch.Upserts
//     (UpsertDoc.Chunks[].ID is ignored on insert; SQLite assigns row IDs).
//     Empty Chunk.DocPath or Link.FromPath values default to the parent
//     UpsertDoc.Document.Path; non-empty mismatched paths are rejected.
//   - links.to_path is stored without a foreign key constraint so dangling
//     links survive until target documents appear.
//   - Updates mtime/size for batch.Touches and removes batch.Deletes (missing
//     paths in Touches or Deletes are safe no-ops).
//   - Updates meta.last_sync_unix_nano, and updates meta.embed_fingerprint only
//     when batch.UpdateEmbedFP is true.
//
// Failure:
//   - Rolls back (or rejects before beginning) the entire transaction on any
//     validation or SQLite error.
//   - Returns ErrClosed if Store has been closed.
func (s *Store) ApplySyncBatch(ctx context.Context, batch SyncBatch) error {
	return s.applySyncBatch(ctx, batch)
}

// Close closes the underlying SQLite connection. Idempotent.
func (s *Store) Close() error {
	return s.closeStore()
}

// RemoveFiles removes dbPath along with SQLite WAL sidecar files ("-wal" and
// "-shm") if present. Missing files are ignored. Callers must close any open
// Store handle before calling RemoveFiles.
func RemoveFiles(dbPath string) error {
	return removeFiles(dbPath)
}
