package store

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/hx652/vela/internal/retrieval"
	_ "modernc.org/sqlite"
)

type storeImpl struct {
	mu     sync.RWMutex
	db     *sql.DB
	closed bool
}

const (
	createMetaTableSQL = `
CREATE TABLE meta (
	id INTEGER PRIMARY KEY CHECK (id = 1),
	schema_version INTEGER NOT NULL,
	root_path TEXT NOT NULL,
	embed_fingerprint TEXT NOT NULL DEFAULT '',
	last_sync_unix_nano INTEGER NOT NULL DEFAULT 0
);`

	createDerivedTablesSQL = `
CREATE TABLE documents (
	path TEXT PRIMARY KEY,
	title TEXT NOT NULL DEFAULT '',
	summary TEXT NOT NULL DEFAULT '',
	frontmatter_json TEXT NOT NULL DEFAULT '',
	total_lines INTEGER NOT NULL DEFAULT 0,
	mtime_unix_nano INTEGER NOT NULL DEFAULT 0,
	size INTEGER NOT NULL DEFAULT 0,
	content_hash TEXT NOT NULL DEFAULT ''
);

CREATE TABLE chunks (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	doc_path TEXT NOT NULL REFERENCES documents(path) ON DELETE CASCADE,
	ordinal INTEGER NOT NULL,
	start_line INTEGER NOT NULL,
	end_line INTEGER NOT NULL,
	heading_chain TEXT NOT NULL DEFAULT '',
	is_summary INTEGER NOT NULL DEFAULT 0,
	text TEXT NOT NULL DEFAULT '',
	index_text TEXT NOT NULL DEFAULT '',
	vector BLOB
);

CREATE INDEX idx_chunks_doc_path ON chunks(doc_path, ordinal);

CREATE TABLE links (
	from_path TEXT NOT NULL REFERENCES documents(path) ON DELETE CASCADE,
	to_path TEXT NOT NULL,
	context_line TEXT NOT NULL DEFAULT ''
);

CREATE INDEX idx_links_from_path ON links(from_path);
CREATE INDEX idx_links_to_path ON links(to_path);`

	dropDerivedTablesSQL = `
DROP TABLE IF EXISTS links;
DROP TABLE IF EXISTS chunks;
DROP TABLE IF EXISTS documents;`
)

func openStore(dbPath, expectedRootPath string) (*Store, error) {
	// Validate input path.
	if dbPath == "" {
		return nil, errors.New("store: empty database path")
	}

	isMemory := dbPath == ":memory:"
	if !isMemory {
		if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
			return nil, fmt.Errorf("store: create parent directory: %w", err)
		}
	}

	dsn, err := buildSQLiteDSN(dbPath, isMemory)
	if err != nil {
		return nil, err
	}

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("store: open sqlite: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	if err := verifyJournalMode(db, isMemory); err != nil {
		_ = db.Close()
		return nil, err
	}

	if err := ensureSchema(db, expectedRootPath); err != nil {
		_ = db.Close()
		return nil, err
	}

	return &Store{impl: &storeImpl{db: db}}, nil
}

func buildSQLiteDSN(dbPath string, isMemory bool) (string, error) {
	q := url.Values{}
	q.Add("_pragma", "foreign_keys(on)")
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "journal_mode(wal)")

	if isMemory {
		u := url.URL{
			Scheme:   "file",
			Opaque:   ":memory:",
			RawQuery: q.Encode(),
		}
		return u.String(), nil
	}

	absPath, err := filepath.Abs(dbPath)
	if err != nil {
		return "", fmt.Errorf("store: resolve database path: %w", err)
	}
	u := url.URL{
		Scheme:   "file",
		Path:     filepath.ToSlash(absPath),
		RawQuery: q.Encode(),
	}
	return u.String(), nil
}

func verifyJournalMode(db *sql.DB, isMemory bool) error {
	var mode string
	if err := db.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil {
		return fmt.Errorf("store: check journal_mode: %w", err)
	}
	mode = strings.ToLower(strings.TrimSpace(mode))
	if isMemory {
		if mode != "memory" && mode != "wal" {
			return fmt.Errorf("store: unexpected in-memory journal_mode %q", mode)
		}
		return nil
	}
	if mode != "wal" {
		return fmt.Errorf("store: expected journal_mode wal, got %q", mode)
	}
	return nil
}

func ensureSchema(db *sql.DB, expectedRootPath string) error {
	var metaCount int
	err := db.QueryRow(
		"SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'meta'",
	).Scan(&metaCount)
	if err != nil {
		return fmt.Errorf("store: inspect sqlite_master: %w", err)
	}

	if metaCount == 0 {
		return initFreshSchema(db, expectedRootPath)
	}

	var schemaVersion int
	var rootPath string
	err = db.QueryRow(
		"SELECT schema_version, root_path FROM meta WHERE id = 1",
	).Scan(&schemaVersion, &rootPath)
	if err != nil {
		return fmt.Errorf("store: read meta: %w", err)
	}

	if rootPath != expectedRootPath {
		return fmt.Errorf("%w: database has %q, expected %q", ErrRootMismatch, rootPath, expectedRootPath)
	}

	if schemaVersion != CurrentSchemaVersion {
		return recreateDerivedTables(db)
	}
	return nil
}

func initFreshSchema(db *sql.DB, expectedRootPath string) error {
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("store: begin init tx: %w", err)
	}
	defer tx.Rollback()

	if _, err := tx.Exec(createMetaTableSQL); err != nil {
		return fmt.Errorf("store: create meta table: %w", err)
	}
	if _, err := tx.Exec(createDerivedTablesSQL); err != nil {
		return fmt.Errorf("store: create derived tables: %w", err)
	}
	if _, err := tx.Exec(
		"INSERT INTO meta (id, schema_version, root_path, embed_fingerprint, last_sync_unix_nano) VALUES (1, ?, ?, '', 0)",
		CurrentSchemaVersion,
		expectedRootPath,
	); err != nil {
		return fmt.Errorf("store: insert initial meta: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: commit init tx: %w", err)
	}
	return nil
}

func recreateDerivedTables(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("store: begin migrate tx: %w", err)
	}
	defer tx.Rollback()

	if _, err := tx.Exec(dropDerivedTablesSQL); err != nil {
		return fmt.Errorf("store: drop derived tables: %w", err)
	}
	if _, err := tx.Exec(createDerivedTablesSQL); err != nil {
		return fmt.Errorf("store: recreate derived tables: %w", err)
	}
	if _, err := tx.Exec(
		"UPDATE meta SET schema_version = ?, embed_fingerprint = '', last_sync_unix_nano = 0 WHERE id = 1",
		CurrentSchemaVersion,
	); err != nil {
		return fmt.Errorf("store: update schema_version: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: commit migrate tx: %w", err)
	}
	return nil
}

func (s *Store) loadSnapshotData(ctx context.Context) (retrieval.SnapshotData, error) {
	if s == nil || s.impl == nil {
		return retrieval.SnapshotData{}, ErrClosed
	}

	s.impl.mu.RLock()
	defer s.impl.mu.RUnlock()
	if s.impl.closed {
		return retrieval.SnapshotData{}, ErrClosed
	}

	tx, err := s.impl.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return retrieval.SnapshotData{}, fmt.Errorf("store: begin read tx: %w", err)
	}
	defer tx.Rollback()

	var data retrieval.SnapshotData
	err = tx.QueryRowContext(
		ctx,
		"SELECT schema_version, root_path, embed_fingerprint, last_sync_unix_nano FROM meta WHERE id = 1",
	).Scan(
		&data.Meta.SchemaVersion,
		&data.Meta.RootPath,
		&data.Meta.EmbedFingerprint,
		&data.Meta.LastSyncUnixNano,
	)
	if err != nil {
		return retrieval.SnapshotData{}, fmt.Errorf("store: load meta: %w", err)
	}

	docRows, err := tx.QueryContext(
		ctx,
		"SELECT path, title, summary, frontmatter_json, total_lines, mtime_unix_nano, size, content_hash FROM documents ORDER BY path ASC",
	)
	if err != nil {
		return retrieval.SnapshotData{}, fmt.Errorf("store: load documents: %w", err)
	}
	for docRows.Next() {
		var d retrieval.Document
		if err := docRows.Scan(
			&d.Path,
			&d.Title,
			&d.Summary,
			&d.FrontmatterJSON,
			&d.TotalLines,
			&d.MtimeUnixNano,
			&d.Size,
			&d.ContentHash,
		); err != nil {
			docRows.Close()
			return retrieval.SnapshotData{}, fmt.Errorf("store: scan document: %w", err)
		}
		data.Documents = append(data.Documents, d)
	}
	if err := docRows.Err(); err != nil {
		docRows.Close()
		return retrieval.SnapshotData{}, fmt.Errorf("store: iterate documents: %w", err)
	}
	docRows.Close()

	chunkRows, err := tx.QueryContext(
		ctx,
		"SELECT id, doc_path, ordinal, start_line, end_line, heading_chain, is_summary, text, index_text, vector FROM chunks ORDER BY doc_path ASC, ordinal ASC, id ASC",
	)
	if err != nil {
		return retrieval.SnapshotData{}, fmt.Errorf("store: load chunks: %w", err)
	}
	for chunkRows.Next() {
		var c retrieval.Chunk
		var isSummaryInt int
		var vecBlob []byte
		if err := chunkRows.Scan(
			&c.ID,
			&c.DocPath,
			&c.Ordinal,
			&c.StartLine,
			&c.EndLine,
			&c.HeadingChain,
			&isSummaryInt,
			&c.Text,
			&c.IndexText,
			&vecBlob,
		); err != nil {
			chunkRows.Close()
			return retrieval.SnapshotData{}, fmt.Errorf("store: scan chunk: %w", err)
		}
		c.IsSummary = isSummaryInt != 0
		vec, err := decodeVector(vecBlob)
		if err != nil {
			chunkRows.Close()
			return retrieval.SnapshotData{}, err
		}
		c.Vector = vec
		data.Chunks = append(data.Chunks, c)
	}
	if err := chunkRows.Err(); err != nil {
		chunkRows.Close()
		return retrieval.SnapshotData{}, fmt.Errorf("store: iterate chunks: %w", err)
	}
	chunkRows.Close()

	linkRows, err := tx.QueryContext(
		ctx,
		"SELECT from_path, to_path, context_line FROM links ORDER BY rowid ASC",
	)
	if err != nil {
		return retrieval.SnapshotData{}, fmt.Errorf("store: load links: %w", err)
	}
	for linkRows.Next() {
		var l retrieval.Link
		if err := linkRows.Scan(&l.FromPath, &l.ToPath, &l.ContextLine); err != nil {
			linkRows.Close()
			return retrieval.SnapshotData{}, fmt.Errorf("store: scan link: %w", err)
		}
		data.Links = append(data.Links, l)
	}
	if err := linkRows.Err(); err != nil {
		linkRows.Close()
		return retrieval.SnapshotData{}, fmt.Errorf("store: iterate links: %w", err)
	}
	linkRows.Close()

	return data, nil
}

func (s *Store) listDocumentStats(ctx context.Context) (map[string]DocStat, error) {
	if s == nil || s.impl == nil {
		return nil, ErrClosed
	}

	s.impl.mu.RLock()
	defer s.impl.mu.RUnlock()
	if s.impl.closed {
		return nil, ErrClosed
	}

	rows, err := s.impl.db.QueryContext(
		ctx,
		"SELECT path, mtime_unix_nano, size, content_hash FROM documents",
	)
	if err != nil {
		return nil, fmt.Errorf("store: list document stats: %w", err)
	}
	defer rows.Close()

	stats := make(map[string]DocStat)
	for rows.Next() {
		var ds DocStat
		if err := rows.Scan(&ds.Path, &ds.MtimeUnixNano, &ds.Size, &ds.ContentHash); err != nil {
			return nil, fmt.Errorf("store: scan document stat: %w", err)
		}
		stats[ds.Path] = ds
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate document stats: %w", err)
	}
	return stats, nil
}

func (s *Store) applySyncBatch(ctx context.Context, batch SyncBatch) error {
	if s == nil || s.impl == nil {
		return ErrClosed
	}

	s.impl.mu.RLock()
	defer s.impl.mu.RUnlock()
	if s.impl.closed {
		return ErrClosed
	}

	// Input validation: ensure every chunk and outlink belongs to its parent document.
	for _, u := range batch.Upserts {
		parentPath := u.Document.Path
		for _, ch := range u.Chunks {
			if ch.DocPath != "" && ch.DocPath != parentPath {
				return fmt.Errorf("store: chunk doc_path %q does not match parent document %q", ch.DocPath, parentPath)
			}
		}
		for _, l := range u.Outlinks {
			if l.FromPath != "" && l.FromPath != parentPath {
				return fmt.Errorf("store: link from_path %q does not match parent document %q", l.FromPath, parentPath)
			}
		}
	}

	tx, err := s.impl.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: begin sync tx: %w", err)
	}
	defer tx.Rollback()

	if len(batch.Deletes) > 0 {
		delStmt, err := tx.PrepareContext(ctx, "DELETE FROM documents WHERE path = ?")
		if err != nil {
			return fmt.Errorf("store: prepare delete doc: %w", err)
		}
		for _, path := range batch.Deletes {
			if _, err := delStmt.ExecContext(ctx, path); err != nil {
				delStmt.Close()
				return fmt.Errorf("store: delete doc %q: %w", path, err)
			}
		}
		delStmt.Close()
	}

	if len(batch.Touches) > 0 {
		touchStmt, err := tx.PrepareContext(
			ctx,
			"UPDATE documents SET mtime_unix_nano = ?, size = ? WHERE path = ?",
		)
		if err != nil {
			return fmt.Errorf("store: prepare touch doc: %w", err)
		}
		for _, t := range batch.Touches {
			if _, err := touchStmt.ExecContext(ctx, t.MtimeUnixNano, t.Size, t.Path); err != nil {
				touchStmt.Close()
				return fmt.Errorf("store: touch doc %q: %w", t.Path, err)
			}
		}
		touchStmt.Close()
	}

	if len(batch.Upserts) > 0 {
		upsertDocStmt, err := tx.PrepareContext(ctx, `
INSERT INTO documents (path, title, summary, frontmatter_json, total_lines, mtime_unix_nano, size, content_hash)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(path) DO UPDATE SET
	title = excluded.title,
	summary = excluded.summary,
	frontmatter_json = excluded.frontmatter_json,
	total_lines = excluded.total_lines,
	mtime_unix_nano = excluded.mtime_unix_nano,
	size = excluded.size,
	content_hash = excluded.content_hash`)
		if err != nil {
			return fmt.Errorf("store: prepare upsert doc: %w", err)
		}
		defer upsertDocStmt.Close()

		delChunksStmt, err := tx.PrepareContext(ctx, "DELETE FROM chunks WHERE doc_path = ?")
		if err != nil {
			return fmt.Errorf("store: prepare delete chunks: %w", err)
		}
		defer delChunksStmt.Close()

		insChunkStmt, err := tx.PrepareContext(ctx, `
INSERT INTO chunks (doc_path, ordinal, start_line, end_line, heading_chain, is_summary, text, index_text, vector)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`)
		if err != nil {
			return fmt.Errorf("store: prepare insert chunk: %w", err)
		}
		defer insChunkStmt.Close()

		delLinksStmt, err := tx.PrepareContext(ctx, "DELETE FROM links WHERE from_path = ?")
		if err != nil {
			return fmt.Errorf("store: prepare delete links: %w", err)
		}
		defer delLinksStmt.Close()

		insLinkStmt, err := tx.PrepareContext(ctx, `
INSERT INTO links (from_path, to_path, context_line)
VALUES (?, ?, ?)`)
		if err != nil {
			return fmt.Errorf("store: prepare insert link: %w", err)
		}
		defer insLinkStmt.Close()

		for _, u := range batch.Upserts {
			d := u.Document
			if _, err := upsertDocStmt.ExecContext(
				ctx,
				d.Path,
				d.Title,
				d.Summary,
				d.FrontmatterJSON,
				d.TotalLines,
				d.MtimeUnixNano,
				d.Size,
				d.ContentHash,
			); err != nil {
				return fmt.Errorf("store: upsert doc %q: %w", d.Path, err)
			}

			if _, err := delChunksStmt.ExecContext(ctx, d.Path); err != nil {
				return fmt.Errorf("store: delete chunks for %q: %w", d.Path, err)
			}
			for _, ch := range u.Chunks {
				docPath := ch.DocPath
				if docPath == "" {
					docPath = d.Path
				}
				isSummary := 0
				if ch.IsSummary {
					isSummary = 1
				}
				if _, err := insChunkStmt.ExecContext(
					ctx,
					docPath,
					ch.Ordinal,
					ch.StartLine,
					ch.EndLine,
					ch.HeadingChain,
					isSummary,
					ch.Text,
					ch.IndexText,
					encodeVector(ch.Vector),
				); err != nil {
					return fmt.Errorf("store: insert chunk for %q: %w", d.Path, err)
				}
			}

			if _, err := delLinksStmt.ExecContext(ctx, d.Path); err != nil {
				return fmt.Errorf("store: delete links for %q: %w", d.Path, err)
			}
			for _, l := range u.Outlinks {
				fromPath := l.FromPath
				if fromPath == "" {
					fromPath = d.Path
				}
				if _, err := insLinkStmt.ExecContext(ctx, fromPath, l.ToPath, l.ContextLine); err != nil {
					return fmt.Errorf("store: insert link for %q: %w", d.Path, err)
				}
			}
		}
	}

	if batch.UpdateEmbedFP {
		if _, err := tx.ExecContext(
			ctx,
			"UPDATE meta SET last_sync_unix_nano = ?, embed_fingerprint = ? WHERE id = 1",
			batch.LastSyncUnixNano,
			batch.NewEmbedFingerprint,
		); err != nil {
			return fmt.Errorf("store: update meta with embed_fingerprint: %w", err)
		}
	} else {
		if _, err := tx.ExecContext(
			ctx,
			"UPDATE meta SET last_sync_unix_nano = ? WHERE id = 1",
			batch.LastSyncUnixNano,
		); err != nil {
			return fmt.Errorf("store: update meta last_sync_unix_nano: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: commit sync tx: %w", err)
	}
	return nil
}

func (s *Store) closeStore() error {
	if s == nil || s.impl == nil {
		return nil
	}
	s.impl.mu.Lock()
	defer s.impl.mu.Unlock()
	if s.impl.closed {
		return nil
	}
	s.impl.closed = true
	return s.impl.db.Close()
}

func removeFiles(dbPath string) error {
	if dbPath == "" || dbPath == ":memory:" {
		return nil
	}
	var errs []error
	for _, path := range []string{dbPath, dbPath + "-wal", dbPath + "-shm"} {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func encodeVector(vec []float32) []byte {
	if len(vec) == 0 {
		return nil
	}
	buf := make([]byte, len(vec)*4)
	for i, v := range vec {
		binary.LittleEndian.PutUint32(buf[i*4:], math.Float32bits(v))
	}
	return buf
}

func decodeVector(blob []byte) ([]float32, error) {
	if len(blob) == 0 {
		return nil, nil
	}
	if len(blob)%4 != 0 {
		return nil, fmt.Errorf("store: invalid vector blob length %d", len(blob))
	}
	vec := make([]float32, len(blob)/4)
	for i := range vec {
		vec[i] = math.Float32frombits(binary.LittleEndian.Uint32(blob[i*4:]))
	}
	return vec, nil
}
