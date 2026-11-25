// Package store implements single-writer SQLite persistence for Vela's
// document, chunk, link, and metadata index.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/hx652/vela/internal/model"
	_ "modernc.org/sqlite"
)

const schemaVersion = "1"

// ErrSchemaMismatch is returned by Open when an existing database has a
// schema_version different from the version expected by this binary.
var ErrSchemaMismatch = errors.New("schema version mismatch")

// Store manages the SQLite index database under a single-writer connection pool.
type Store struct {
	db *sql.DB
}

// Open opens or creates the SQLite database at dbPath, configures WAL mode,
// foreign keys, and busy timeout, validates an existing meta.schema_version
// before running any DDL, and initializes the schema if needed.
//
// For file-backed databases, Open ensures the parent directory exists before
// opening. Pass ":memory:" for an in-memory database. If an existing database
// reports a schema version other than "1", Open closes the database and
// returns an error wrapping ErrSchemaMismatch advising an index rebuild.
func Open(dbPath string) (*Store, error) {
	if strings.TrimSpace(dbPath) == "" {
		return nil, errors.New("store: dbPath must not be empty")
	}

	// Ensure parent directory exists for file-backed databases.
	if dbPath != ":memory:" && !strings.HasPrefix(dbPath, "file::memory:") {
		dir := filepath.Dir(dbPath)
		if dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, fmt.Errorf("store: create parent directory %q: %w", dir, err)
			}
		}
	}

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("store: open sqlite %q: %w", dbPath, err)
	}

	// Single-writer pool ensures connection-scoped PRAGMAs stay active on one connection.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)

	if err := initDB(db); err != nil {
		_ = db.Close()
		return nil, err
	}

	return &Store{db: db}, nil
}

func initDB(db *sql.DB) error {
	pragmas := []string{
		`PRAGMA journal_mode=WAL;`,
		`PRAGMA foreign_keys=ON;`,
		`PRAGMA busy_timeout=5000;`,
	}
	for _, p := range pragmas {
		if _, err := db.Exec(p); err != nil {
			return fmt.Errorf("store: exec %s: %w", p, err)
		}
	}

	var hasMeta int
	err := db.QueryRow(`SELECT 1 FROM sqlite_master WHERE type='table' AND name='meta'`).Scan(&hasMeta)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("store: check meta table: %w", err)
	}
	hasSchemaVersion := false
	if err == nil {
		var version string
		verErr := db.QueryRow(`SELECT value FROM meta WHERE key = 'schema_version'`).Scan(&version)
		switch {
		case errors.Is(verErr, sql.ErrNoRows):
			// meta exists without schema_version; complete schema initialization below.
		case verErr != nil:
			return fmt.Errorf("store: query schema_version: %w", verErr)
		case version != schemaVersion:
			return fmt.Errorf("%w: database has version %q, want %q; remove the database file and rebuild the index", ErrSchemaMismatch, version, schemaVersion)
		default:
			hasSchemaVersion = true
		}
	}

	const ddl = `
CREATE TABLE IF NOT EXISTS documents (
	path         TEXT PRIMARY KEY,
	content_hash TEXT NOT NULL,
	title        TEXT NOT NULL,
	summary      TEXT NOT NULL,
	created      TEXT NOT NULL,
	updated      TEXT NOT NULL,
	synced_at    TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS chunks (
	id           INTEGER PRIMARY KEY AUTOINCREMENT,
	doc_path     TEXT NOT NULL REFERENCES documents(path) ON DELETE CASCADE,
	chunk_index  INTEGER NOT NULL,
	heading_path TEXT NOT NULL,
	start_line   INTEGER NOT NULL,
	end_line     INTEGER NOT NULL,
	content      TEXT NOT NULL,
	content_hash TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_chunks_doc_path ON chunks(doc_path);

CREATE TABLE IF NOT EXISTS links (
	from_path TEXT NOT NULL REFERENCES documents(path) ON DELETE CASCADE,
	to_path   TEXT NOT NULL,
	PRIMARY KEY (from_path, to_path)
);
CREATE INDEX IF NOT EXISTS idx_links_to_path ON links(to_path);

CREATE TABLE IF NOT EXISTS meta (
	key   TEXT PRIMARY KEY,
	value TEXT NOT NULL
);
`
	if _, err := db.Exec(ddl); err != nil {
		return fmt.Errorf("store: initialize schema: %w", err)
	}

	if !hasSchemaVersion {
		if _, err := db.Exec(`INSERT INTO meta (key, value) VALUES ('schema_version', ?)`, schemaVersion); err != nil {
			return fmt.Errorf("store: insert schema_version: %w", err)
		}
	}

	return nil
}

// Close closes the underlying SQLite database connection. Calling Close on a
// nil Store is a no-op.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// GetDocumentHashes returns a map of document path to content_hash for all
// currently indexed documents. When no documents are indexed, it returns an
// empty non-nil map.
func (s *Store) GetDocumentHashes(ctx context.Context) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT path, content_hash FROM documents`)
	if err != nil {
		return nil, fmt.Errorf("store: query document hashes: %w", err)
	}
	defer rows.Close()

	hashes := make(map[string]string)
	for rows.Next() {
		var path, hash string
		if err := rows.Scan(&path, &hash); err != nil {
			return nil, fmt.Errorf("store: scan document hash: %w", err)
		}
		hashes[path] = hash
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate document hashes: %w", err)
	}
	return hashes, nil
}

// GetDocumentHash returns the indexed content_hash for docPath, or found=false
// if docPath is not present in the index.
func (s *Store) GetDocumentHash(ctx context.Context, docPath string) (hash string, found bool, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT content_hash FROM documents WHERE path = ?`, docPath).Scan(&hash)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("store: query document hash for %q: %w", docPath, err)
	}
	return hash, true, nil
}

// ApplySync atomically persists a batch of document upserts and path deletions
// in a single short write transaction, and updates meta.last_sync_at.
//
// Deletions cascade to chunks and outgoing links via foreign key constraints.
// For each upserted bundle, existing chunks and outgoing links for that
// document path are replaced with the bundle's slices (with doc_path/from_path
// bound to bundle.Document.Path). If bundle.Document.SyncedAt is zero, syncedAt
// is used for the document's synced_at column (stored as RFC3339Nano UTC).
// meta.last_sync_at is stored as syncedAt formatted in RFC3339 UTC; if
// syncedAt is zero, time.Now().UTC() is used.
func (s *Store) ApplySync(ctx context.Context, upserts []model.DocumentBundle, deletes []string, syncedAt time.Time) error {
	if syncedAt.IsZero() {
		syncedAt = time.Now().UTC()
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: begin sync tx: %w", err)
	}
	defer tx.Rollback()

	if len(deletes) > 0 {
		delDocStmt, err := tx.PrepareContext(ctx, `DELETE FROM documents WHERE path = ?`)
		if err != nil {
			return fmt.Errorf("store: prepare delete document: %w", err)
		}
		defer delDocStmt.Close()

		for _, path := range deletes {
			if _, err := delDocStmt.ExecContext(ctx, path); err != nil {
				return fmt.Errorf("store: delete document %q: %w", path, err)
			}
		}
	}

	if len(upserts) > 0 {
		upsertDocStmt, err := tx.PrepareContext(ctx, `
			INSERT INTO documents (path, content_hash, title, summary, created, updated, synced_at)
			VALUES (?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(path) DO UPDATE SET
				content_hash = excluded.content_hash,
				title        = excluded.title,
				summary      = excluded.summary,
				created      = excluded.created,
				updated      = excluded.updated,
				synced_at    = excluded.synced_at
		`)
		if err != nil {
			return fmt.Errorf("store: prepare upsert document: %w", err)
		}
		defer upsertDocStmt.Close()

		delChunksStmt, err := tx.PrepareContext(ctx, `DELETE FROM chunks WHERE doc_path = ?`)
		if err != nil {
			return fmt.Errorf("store: prepare delete chunks: %w", err)
		}
		defer delChunksStmt.Close()

		insChunkStmt, err := tx.PrepareContext(ctx, `
			INSERT INTO chunks (doc_path, chunk_index, heading_path, start_line, end_line, content, content_hash)
			VALUES (?, ?, ?, ?, ?, ?, ?)
		`)
		if err != nil {
			return fmt.Errorf("store: prepare insert chunk: %w", err)
		}
		defer insChunkStmt.Close()

		delLinksStmt, err := tx.PrepareContext(ctx, `DELETE FROM links WHERE from_path = ?`)
		if err != nil {
			return fmt.Errorf("store: prepare delete links: %w", err)
		}
		defer delLinksStmt.Close()

		insLinkStmt, err := tx.PrepareContext(ctx, `
			INSERT OR IGNORE INTO links (from_path, to_path) VALUES (?, ?)
		`)
		if err != nil {
			return fmt.Errorf("store: prepare insert link: %w", err)
		}
		defer insLinkStmt.Close()

		for _, bundle := range upserts {
			doc := bundle.Document
			docSyncedAt := doc.SyncedAt
			if docSyncedAt.IsZero() {
				docSyncedAt = syncedAt
			}
			syncedAtNano := docSyncedAt.UTC().Format(time.RFC3339Nano)

			if _, err := upsertDocStmt.ExecContext(ctx,
				doc.Path,
				doc.ContentHash,
				doc.Title,
				doc.Summary,
				doc.Created,
				doc.Updated,
				syncedAtNano,
			); err != nil {
				return fmt.Errorf("store: upsert document %q: %w", doc.Path, err)
			}

			if _, err := delChunksStmt.ExecContext(ctx, doc.Path); err != nil {
				return fmt.Errorf("store: clear chunks for %q: %w", doc.Path, err)
			}
			for _, ch := range bundle.Chunks {
				if _, err := insChunkStmt.ExecContext(ctx,
					doc.Path,
					ch.ChunkIndex,
					ch.HeadingPath,
					ch.StartLine,
					ch.EndLine,
					ch.Content,
					ch.ContentHash,
				); err != nil {
					return fmt.Errorf("store: insert chunk %d for %q: %w", ch.ChunkIndex, doc.Path, err)
				}
			}

			if _, err := delLinksStmt.ExecContext(ctx, doc.Path); err != nil {
				return fmt.Errorf("store: clear links for %q: %w", doc.Path, err)
			}
			for _, ln := range bundle.Links {
				if _, err := insLinkStmt.ExecContext(ctx, doc.Path, ln.ToPath); err != nil {
					return fmt.Errorf("store: insert link %q -> %q: %w", doc.Path, ln.ToPath, err)
				}
			}
		}
	}

	lastSyncStr := syncedAt.UTC().Format(time.RFC3339)
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO meta (key, value) VALUES ('last_sync_at', ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value
	`, lastSyncStr); err != nil {
		return fmt.Errorf("store: update last_sync_at: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: commit sync tx: %w", err)
	}
	return nil
}

// LoadAllChunksAndTitles returns every indexed chunk ordered by (doc_path, chunk_index)
// along with a non-nil map of doc_path to document title. Both are read within
// a single read-only transaction for snapshot consistency.
func (s *Store) LoadAllChunksAndTitles(ctx context.Context) ([]model.Chunk, map[string]string, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, nil, fmt.Errorf("store: begin read tx: %w", err)
	}
	defer tx.Rollback()

	titleRows, err := tx.QueryContext(ctx, `SELECT path, title FROM documents`)
	if err != nil {
		return nil, nil, fmt.Errorf("store: query titles: %w", err)
	}
	defer titleRows.Close()

	titles := make(map[string]string)
	for titleRows.Next() {
		var path, title string
		if err := titleRows.Scan(&path, &title); err != nil {
			return nil, nil, fmt.Errorf("store: scan title: %w", err)
		}
		titles[path] = title
	}
	if err := titleRows.Err(); err != nil {
		return nil, nil, fmt.Errorf("store: iterate titles: %w", err)
	}

	chunkRows, err := tx.QueryContext(ctx, `
		SELECT id, doc_path, chunk_index, heading_path, start_line, end_line, content, content_hash
		FROM chunks
		ORDER BY doc_path, chunk_index
	`)
	if err != nil {
		return nil, nil, fmt.Errorf("store: query chunks: %w", err)
	}
	defer chunkRows.Close()

	var chunks []model.Chunk
	for chunkRows.Next() {
		var ch model.Chunk
		if err := chunkRows.Scan(
			&ch.ID,
			&ch.DocPath,
			&ch.ChunkIndex,
			&ch.HeadingPath,
			&ch.StartLine,
			&ch.EndLine,
			&ch.Content,
			&ch.ContentHash,
		); err != nil {
			return nil, nil, fmt.Errorf("store: scan chunk: %w", err)
		}
		chunks = append(chunks, ch)
	}
	if err := chunkRows.Err(); err != nil {
		return nil, nil, fmt.Errorf("store: iterate chunks: %w", err)
	}

	return chunks, titles, nil
}

// ListDocuments returns indexed documents ordered by path, populated with
// lexicographically sorted OutLinks and InLinks (including dangling OutLinks
// whose targets are not indexed).
//
// When filter (after trimming leading and trailing '/') is empty, all documents
// are returned. Otherwise, only documents matching exact path == filter or
// directory prefix path LIKE filter + "/%" are returned.
func (s *Store) ListDocuments(ctx context.Context, filter string) ([]model.ListItem, error) {
	cleaned := strings.Trim(filter, "/")

	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("store: begin list tx: %w", err)
	}
	defer tx.Rollback()

	var docRows *sql.Rows
	if cleaned == "" {
		docRows, err = tx.QueryContext(ctx, `
			SELECT path, title, summary, created, updated
			FROM documents
			ORDER BY path
		`)
	} else {
		prefixPattern := escapeLike(cleaned) + "/%"
		docRows, err = tx.QueryContext(ctx, `
			SELECT path, title, summary, created, updated
			FROM documents
			WHERE path = ? OR path LIKE ? ESCAPE '\'
			ORDER BY path
		`, cleaned, prefixPattern)
	}
	if err != nil {
		return nil, fmt.Errorf("store: query documents: %w", err)
	}
	defer docRows.Close()

	var items []model.ListItem
	indexByPath := make(map[string]int)
	for docRows.Next() {
		var item model.ListItem
		if err := docRows.Scan(
			&item.Path,
			&item.Title,
			&item.Summary,
			&item.Created,
			&item.Updated,
		); err != nil {
			return nil, fmt.Errorf("store: scan document: %w", err)
		}
		indexByPath[item.Path] = len(items)
		items = append(items, item)
	}
	if err := docRows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate documents: %w", err)
	}

	if len(items) == 0 {
		return items, nil
	}

	linkRows, err := tx.QueryContext(ctx, `SELECT from_path, to_path FROM links`)
	if err != nil {
		return nil, fmt.Errorf("store: query links: %w", err)
	}
	defer linkRows.Close()

	for linkRows.Next() {
		var fromPath, toPath string
		if err := linkRows.Scan(&fromPath, &toPath); err != nil {
			return nil, fmt.Errorf("store: scan link: %w", err)
		}
		if idx, ok := indexByPath[fromPath]; ok {
			items[idx].OutLinks = append(items[idx].OutLinks, toPath)
		}
		if idx, ok := indexByPath[toPath]; ok {
			items[idx].InLinks = append(items[idx].InLinks, fromPath)
		}
	}
	if err := linkRows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate links: %w", err)
	}

	for i := range items {
		slices.Sort(items[i].OutLinks)
		slices.Sort(items[i].InLinks)
	}

	return items, nil
}

// GetStats returns the current document count, chunk count, and last_sync_at
// timestamp (empty string if no sync has been applied yet) within a single
// read-only snapshot.
func (s *Store) GetStats(ctx context.Context) (docCount int, chunkCount int, lastSyncAt string, err error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return 0, 0, "", fmt.Errorf("store: begin stats tx: %w", err)
	}
	defer tx.Rollback()

	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM documents`).Scan(&docCount); err != nil {
		return 0, 0, "", fmt.Errorf("store: count documents: %w", err)
	}
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM chunks`).Scan(&chunkCount); err != nil {
		return 0, 0, "", fmt.Errorf("store: count chunks: %w", err)
	}

	err = tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = 'last_sync_at'`).Scan(&lastSyncAt)
	if errors.Is(err, sql.ErrNoRows) {
		return docCount, chunkCount, "", nil
	}
	if err != nil {
		return 0, 0, "", fmt.Errorf("store: query last_sync_at: %w", err)
	}
	return docCount, chunkCount, lastSyncAt, nil
}

func escapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}
