// Package store provides pure-Go SQLite persistence for vela's rebuildable index cache.
// It stores documents, chunks (with optional IEEE 754 float32 embeddings), links, and
// index metadata across four tables using modernc.org/sqlite.
package store

import (
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"github.com/hx652/vela/internal/model"
)

// SchemaVersion is the current SQLite schema version managed by this package.
// Databases with a different or missing schema version are dropped and recreated
// on Open because the SQLite database is a rebuildable cache.
const SchemaVersion = 3

const (
	metaKeySchemaVersion    = "schema_version"
	metaKeyVaultRoot        = "vault_root"
	metaKeyEmbedFingerprint = "embed_fingerprint"
	metaKeyLastSyncAt       = "last_sync_at"
)

const dsnPragmas = "_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"

// Store wraps an open SQLite database connection configured for single-writer
// WAL persistence with foreign keys enabled.
type Store struct {
	db *sql.DB
}

// Diff describes an atomic batch of index mutations to apply in a single SQLite
// transaction via ApplyDiff.
//
// DeletePaths removes documents and cascades to their chunks and links.
// UpsertDocs inserts or updates document rows without cascading deletes to
// existing chunks or links.
// UpsertChunks replaces all chunks for each key doc path.
// UpsertLinks replaces all outgoing links for each key source doc path.
// Meta updates the stored index metadata.
type Diff struct {
	UpsertDocs   []model.Document
	UpsertChunks map[string][]model.Chunk
	UpsertLinks  map[string][]model.Link
	DeletePaths  []string
	Meta         model.Meta
}

// Open opens (or creates) the SQLite database at dbPath, creating parent
// directories as needed. It enables WAL mode, a 5000ms busy timeout, and
// foreign key enforcement, and ensures the schema matches SchemaVersion.
// If an existing database has an older or incompatible schema version, its
// four tables are dropped and recreated cleanly.
func Open(dbPath string) (*Store, error) {
	// Input validation.
	if strings.TrimSpace(dbPath) == "" {
		return nil, errors.New("store: dbPath must not be empty")
	}

	if dbPath != ":memory:" && !strings.HasPrefix(dbPath, "file:") {
		dir := filepath.Dir(dbPath)
		if dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, fmt.Errorf("store: create parent directory %q: %w", dir, err)
			}
		}
	}

	dsn := buildDSN(dbPath)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("store: open sqlite %q: %w", dbPath, err)
	}

	// Pin to a single connection so concurrent callers serialize cleanly on the
	// SQLite writer; DSN-level pragmas ensure every physical connection opened
	// (including after reconnects) applies foreign_keys, busy_timeout, and WAL.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	if err := verifyJournalMode(db, isMemoryDSN(dbPath)); err != nil {
		_ = db.Close()
		return nil, err
	}

	if err := ensureSchema(db); err != nil {
		_ = db.Close()
		return nil, err
	}

	return &Store{db: db}, nil
}

// Close closes the underlying SQLite database. Calling Close on a nil Store is a no-op.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// LoadAll reads all documents, chunks, links, and metadata from the database
// within a single read-only transaction for snapshot consistency.
func (s *Store) LoadAll(ctx context.Context) (docs []model.Document, chunks []model.Chunk, links []model.Link, meta model.Meta, err error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, nil, nil, model.Meta{}, fmt.Errorf("store: begin read tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	meta, err = loadMeta(ctx, tx)
	if err != nil {
		return nil, nil, nil, model.Meta{}, err
	}

	docs, err = loadDocuments(ctx, tx)
	if err != nil {
		return nil, nil, nil, model.Meta{}, err
	}

	chunks, err = loadChunks(ctx, tx)
	if err != nil {
		return nil, nil, nil, model.Meta{}, err
	}

	links, err = loadLinks(ctx, tx)
	if err != nil {
		return nil, nil, nil, model.Meta{}, err
	}

	return docs, chunks, links, meta, nil
}

// ApplyDiff applies all deletes, document upserts, chunk replacements, link
// replacements, and metadata updates inside one atomic SQLite transaction.
// Any error rolls back the entire transaction cleanly.
func (s *Store) ApplyDiff(ctx context.Context, diff Diff) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: begin write tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := applyDeletes(ctx, tx, diff.DeletePaths); err != nil {
		return err
	}
	if err := applyUpsertDocs(ctx, tx, diff.UpsertDocs); err != nil {
		return err
	}
	if err := applyUpsertChunks(ctx, tx, diff.UpsertChunks); err != nil {
		return err
	}
	if err := applyUpsertLinks(ctx, tx, diff.UpsertLinks); err != nil {
		return err
	}
	if err := applyMeta(ctx, tx, diff.Meta); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: commit tx: %w", err)
	}
	return nil
}

func buildDSN(dbPath string) string {
	if dbPath == ":memory:" {
		return "file::memory:?" + dsnPragmas
	}
	if strings.HasPrefix(dbPath, "file:") {
		if strings.Contains(dbPath, "?") {
			if strings.HasSuffix(dbPath, "?") || strings.HasSuffix(dbPath, "&") {
				return dbPath + dsnPragmas
			}
			return dbPath + "&" + dsnPragmas
		}
		return dbPath + "?" + dsnPragmas
	}
	u := &url.URL{
		Scheme:   "file",
		Path:     filepath.ToSlash(dbPath),
		RawQuery: dsnPragmas,
	}
	return u.String()
}

func isMemoryDSN(dbPath string) bool {
	if dbPath == ":memory:" {
		return true
	}
	lower := strings.ToLower(dbPath)
	return strings.Contains(lower, ":memory:") || strings.Contains(lower, "mode=memory")
}

func verifyJournalMode(db *sql.DB, allowMemory bool) error {
	var mode string
	if err := db.QueryRow(`PRAGMA journal_mode;`).Scan(&mode); err != nil {
		return fmt.Errorf("store: query journal_mode: %w", err)
	}
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode == "wal" || (allowMemory && mode == "memory") {
		return nil
	}
	return fmt.Errorf("store: unexpected journal_mode %q (want wal)", mode)
}

func ensureSchema(db *sql.DB) error {
	var tableName string
	err := db.QueryRow(`SELECT name FROM sqlite_master WHERE type = 'table' AND name = 'meta'`).Scan(&tableName)
	if errors.Is(err, sql.ErrNoRows) {
		return resetSchema(db)
	}
	if err != nil {
		return fmt.Errorf("store: check meta table existence: %w", err)
	}

	var rawVersion string
	err = db.QueryRow(`SELECT value FROM meta WHERE key = ?`, metaKeySchemaVersion).Scan(&rawVersion)
	if errors.Is(err, sql.ErrNoRows) {
		return resetSchema(db)
	}
	if err != nil {
		return fmt.Errorf("store: query schema_version: %w", err)
	}

	v, parseErr := strconv.Atoi(rawVersion)
	if parseErr != nil || v != SchemaVersion {
		return resetSchema(db)
	}
	return createTablesIfNotExist(db)
}

func createTablesIfNotExist(db *sql.DB) error {
	for _, stmt := range schemaDDL {
		if _, err := db.Exec(stmt); err != nil {
			return fmt.Errorf("store: ensure schema: %w", err)
		}
	}
	return nil
}

func resetSchema(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("store: begin schema reset tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	drops := []string{
		`DROP TABLE IF EXISTS links;`,
		`DROP TABLE IF EXISTS chunks;`,
		`DROP TABLE IF EXISTS documents;`,
		`DROP TABLE IF EXISTS meta;`,
	}
	for _, stmt := range drops {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("store: drop table: %w", err)
		}
	}

	for _, stmt := range schemaDDL {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("store: create table: %w", err)
		}
	}

	if _, err := tx.Exec(
		`INSERT INTO meta (key, value) VALUES (?, ?)`,
		metaKeySchemaVersion, strconv.Itoa(SchemaVersion),
	); err != nil {
		return fmt.Errorf("store: write initial schema_version: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: commit schema reset: %w", err)
	}
	return nil
}

var schemaDDL = []string{
	`CREATE TABLE IF NOT EXISTS meta (
		key   TEXT PRIMARY KEY,
		value TEXT NOT NULL
	);`,
	`CREATE TABLE IF NOT EXISTS documents (
		path             TEXT PRIMARY KEY,
		content_hash     TEXT NOT NULL,
		title            TEXT NOT NULL,
		summary          TEXT NOT NULL,
		frontmatter_json TEXT NOT NULL,
		mtime_unix_nano  INTEGER NOT NULL,
		size             INTEGER NOT NULL,
		total_lines      INTEGER NOT NULL DEFAULT 0
	);`,
	`CREATE TABLE IF NOT EXISTS chunks (
		id            INTEGER PRIMARY KEY AUTOINCREMENT,
		doc_path      TEXT NOT NULL REFERENCES documents(path) ON DELETE CASCADE,
		ordinal       INTEGER NOT NULL,
		is_summary    INTEGER NOT NULL,
		heading_chain TEXT NOT NULL,
		start_line    INTEGER NOT NULL,
		end_line      INTEGER NOT NULL,
		text          TEXT NOT NULL,
		index_text    TEXT NOT NULL,
		cache_key     TEXT NOT NULL,
		embedding     BLOB
	);`,
	`CREATE INDEX IF NOT EXISTS idx_chunks_doc_path ON chunks(doc_path, ordinal);`,
	`CREATE TABLE IF NOT EXISTS links (
		from_path    TEXT NOT NULL REFERENCES documents(path) ON DELETE CASCADE,
		to_path      TEXT NOT NULL,
		context_line TEXT NOT NULL
	);`,
	`CREATE INDEX IF NOT EXISTS idx_links_from_path ON links(from_path);`,
	`CREATE INDEX IF NOT EXISTS idx_links_to_path ON links(to_path);`,
}

func loadMeta(ctx context.Context, tx *sql.Tx) (model.Meta, error) {
	rows, err := tx.QueryContext(ctx, `SELECT key, value FROM meta`)
	if err != nil {
		return model.Meta{}, fmt.Errorf("store: query meta: %w", err)
	}
	defer rows.Close()

	var meta model.Meta
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return model.Meta{}, fmt.Errorf("store: scan meta: %w", err)
		}
		switch k {
		case metaKeySchemaVersion:
			if v != "" {
				parsed, err := strconv.Atoi(v)
				if err != nil {
					return model.Meta{}, fmt.Errorf("store: parse schema_version %q: %w", v, err)
				}
				meta.SchemaVersion = parsed
			}
		case metaKeyVaultRoot:
			meta.VaultRoot = v
		case metaKeyEmbedFingerprint:
			meta.EmbedFingerprint = v
		case metaKeyLastSyncAt:
			if v != "" {
				ts, err := time.Parse(time.RFC3339Nano, v)
				if err != nil {
					return model.Meta{}, fmt.Errorf("store: parse last_sync_at %q: %w", v, err)
				}
				meta.LastSyncAt = &ts
			}
		}
	}
	if err := rows.Err(); err != nil {
		return model.Meta{}, fmt.Errorf("store: iterate meta: %w", err)
	}
	return meta, nil
}

func loadDocuments(ctx context.Context, tx *sql.Tx) ([]model.Document, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT path, content_hash, title, summary, frontmatter_json, mtime_unix_nano, size, total_lines
		FROM documents
		ORDER BY path
	`)
	if err != nil {
		return nil, fmt.Errorf("store: query documents: %w", err)
	}
	defer rows.Close()

	var docs []model.Document
	for rows.Next() {
		var d model.Document
		var fmJSON string
		if err := rows.Scan(
			&d.Path, &d.ContentHash, &d.Title, &d.Summary,
			&fmJSON, &d.MtimeUnixNano, &d.Size, &d.TotalLines,
		); err != nil {
			return nil, fmt.Errorf("store: scan document: %w", err)
		}
		fm, err := decodeFrontmatter(fmJSON)
		if err != nil {
			return nil, fmt.Errorf("store: decode frontmatter for %q: %w", d.Path, err)
		}
		d.Frontmatter = fm
		docs = append(docs, d)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate documents: %w", err)
	}
	return docs, nil
}

func loadChunks(ctx context.Context, tx *sql.Tx) ([]model.Chunk, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT id, doc_path, ordinal, is_summary, heading_chain, start_line, end_line,
		       text, index_text, cache_key, embedding
		FROM chunks
		ORDER BY doc_path, ordinal, id
	`)
	if err != nil {
		return nil, fmt.Errorf("store: query chunks: %w", err)
	}
	defer rows.Close()

	var chunks []model.Chunk
	for rows.Next() {
		var c model.Chunk
		var isSummary int
		var blob []byte
		if err := rows.Scan(
			&c.ID, &c.DocPath, &c.Ordinal, &isSummary, &c.HeadingChain,
			&c.StartLine, &c.EndLine, &c.Text, &c.IndexText, &c.CacheKey, &blob,
		); err != nil {
			return nil, fmt.Errorf("store: scan chunk: %w", err)
		}
		c.IsSummary = isSummary != 0
		emb, err := decodeEmbedding(blob)
		if err != nil {
			return nil, fmt.Errorf("store: decode embedding for chunk %d (%q): %w", c.ID, c.DocPath, err)
		}
		c.Embedding = emb
		chunks = append(chunks, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate chunks: %w", err)
	}
	return chunks, nil
}

func loadLinks(ctx context.Context, tx *sql.Tx) ([]model.Link, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT from_path, to_path, context_line
		FROM links
		ORDER BY from_path, to_path, context_line
	`)
	if err != nil {
		return nil, fmt.Errorf("store: query links: %w", err)
	}
	defer rows.Close()

	var links []model.Link
	for rows.Next() {
		var l model.Link
		if err := rows.Scan(&l.FromPath, &l.ToPath, &l.ContextLine); err != nil {
			return nil, fmt.Errorf("store: scan link: %w", err)
		}
		links = append(links, l)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate links: %w", err)
	}
	return links, nil
}

func applyDeletes(ctx context.Context, tx *sql.Tx, paths []string) error {
	if len(paths) == 0 {
		return nil
	}
	stmt, err := tx.PrepareContext(ctx, `DELETE FROM documents WHERE path = ?`)
	if err != nil {
		return fmt.Errorf("store: prepare delete document: %w", err)
	}
	defer stmt.Close()

	for _, p := range paths {
		if _, err := stmt.ExecContext(ctx, p); err != nil {
			return fmt.Errorf("store: delete document %q: %w", p, err)
		}
	}
	return nil
}

func applyUpsertDocs(ctx context.Context, tx *sql.Tx, docs []model.Document) error {
	if len(docs) == 0 {
		return nil
	}
	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO documents (path, content_hash, title, summary, frontmatter_json, mtime_unix_nano, size, total_lines)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(path) DO UPDATE SET
			content_hash     = excluded.content_hash,
			title            = excluded.title,
			summary          = excluded.summary,
			frontmatter_json = excluded.frontmatter_json,
			mtime_unix_nano  = excluded.mtime_unix_nano,
			size             = excluded.size,
			total_lines      = excluded.total_lines
	`)
	if err != nil {
		return fmt.Errorf("store: prepare upsert document: %w", err)
	}
	defer stmt.Close()

	for _, d := range docs {
		if d.Path == "" {
			return errors.New("store: document path must not be empty")
		}
		fmJSON, err := encodeFrontmatter(d.Frontmatter)
		if err != nil {
			return fmt.Errorf("store: encode frontmatter for %q: %w", d.Path, err)
		}
		if _, err := stmt.ExecContext(
			ctx, d.Path, d.ContentHash, d.Title, d.Summary, fmJSON, d.MtimeUnixNano, d.Size, d.TotalLines,
		); err != nil {
			return fmt.Errorf("store: upsert document %q: %w", d.Path, err)
		}
	}
	return nil
}

func applyUpsertChunks(ctx context.Context, tx *sql.Tx, chunksByDoc map[string][]model.Chunk) error {
	if len(chunksByDoc) == 0 {
		return nil
	}
	delStmt, err := tx.PrepareContext(ctx, `DELETE FROM chunks WHERE doc_path = ?`)
	if err != nil {
		return fmt.Errorf("store: prepare delete chunks: %w", err)
	}
	defer delStmt.Close()

	insStmt, err := tx.PrepareContext(ctx, `
		INSERT INTO chunks (
			doc_path, ordinal, is_summary, heading_chain, start_line, end_line,
			text, index_text, cache_key, embedding
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`)
	if err != nil {
		return fmt.Errorf("store: prepare insert chunk: %w", err)
	}
	defer insStmt.Close()

	paths := sortedKeys(chunksByDoc)
	for _, docPath := range paths {
		if _, err := delStmt.ExecContext(ctx, docPath); err != nil {
			return fmt.Errorf("store: delete chunks for %q: %w", docPath, err)
		}
		for _, c := range chunksByDoc[docPath] {
			if c.DocPath != "" && c.DocPath != docPath {
				return fmt.Errorf("store: chunk doc_path %q does not match map key %q", c.DocPath, docPath)
			}
			isSummary := 0
			if c.IsSummary {
				isSummary = 1
			}
			var emb any
			if blob := encodeEmbedding(c.Embedding); blob != nil {
				emb = blob
			}
			if _, err := insStmt.ExecContext(
				ctx, docPath, c.Ordinal, isSummary, c.HeadingChain,
				c.StartLine, c.EndLine, c.Text, c.IndexText, c.CacheKey, emb,
			); err != nil {
				return fmt.Errorf("store: insert chunk (doc=%q, ordinal=%d): %w", docPath, c.Ordinal, err)
			}
		}
	}
	return nil
}

func applyUpsertLinks(ctx context.Context, tx *sql.Tx, linksByDoc map[string][]model.Link) error {
	if len(linksByDoc) == 0 {
		return nil
	}
	delStmt, err := tx.PrepareContext(ctx, `DELETE FROM links WHERE from_path = ?`)
	if err != nil {
		return fmt.Errorf("store: prepare delete links: %w", err)
	}
	defer delStmt.Close()

	insStmt, err := tx.PrepareContext(ctx, `
		INSERT INTO links (from_path, to_path, context_line)
		VALUES (?, ?, ?)
	`)
	if err != nil {
		return fmt.Errorf("store: prepare insert link: %w", err)
	}
	defer insStmt.Close()

	paths := sortedKeys(linksByDoc)
	for _, fromPath := range paths {
		if _, err := delStmt.ExecContext(ctx, fromPath); err != nil {
			return fmt.Errorf("store: delete links for %q: %w", fromPath, err)
		}
		for _, l := range linksByDoc[fromPath] {
			if l.FromPath != "" && l.FromPath != fromPath {
				return fmt.Errorf("store: link from_path %q does not match map key %q", l.FromPath, fromPath)
			}
			if _, err := insStmt.ExecContext(ctx, fromPath, l.ToPath, l.ContextLine); err != nil {
				return fmt.Errorf("store: insert link (%q -> %q): %w", fromPath, l.ToPath, err)
			}
		}
	}
	return nil
}

func applyMeta(ctx context.Context, tx *sql.Tx, meta model.Meta) error {
	upsert := `
		INSERT INTO meta (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value
	`
	version := meta.SchemaVersion
	if version == 0 {
		version = SchemaVersion
	}
	if _, err := tx.ExecContext(ctx, upsert, metaKeySchemaVersion, strconv.Itoa(version)); err != nil {
		return fmt.Errorf("store: upsert meta schema_version: %w", err)
	}
	if _, err := tx.ExecContext(ctx, upsert, metaKeyVaultRoot, meta.VaultRoot); err != nil {
		return fmt.Errorf("store: upsert meta vault_root: %w", err)
	}
	if _, err := tx.ExecContext(ctx, upsert, metaKeyEmbedFingerprint, meta.EmbedFingerprint); err != nil {
		return fmt.Errorf("store: upsert meta embed_fingerprint: %w", err)
	}
	if meta.LastSyncAt != nil {
		ts := meta.LastSyncAt.UTC().Format(time.RFC3339Nano)
		if _, err := tx.ExecContext(ctx, upsert, metaKeyLastSyncAt, ts); err != nil {
			return fmt.Errorf("store: upsert meta last_sync_at: %w", err)
		}
	} else {
		if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key = ?`, metaKeyLastSyncAt); err != nil {
			return fmt.Errorf("store: delete meta last_sync_at: %w", err)
		}
	}
	return nil
}

func encodeFrontmatter(fm map[string]any) (string, error) {
	if len(fm) == 0 {
		return "{}", nil
	}
	b, err := json.Marshal(fm)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func decodeFrontmatter(raw string) (map[string]any, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "{}" || trimmed == "null" {
		return nil, nil
	}
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.UseNumber()
	var fm map[string]any
	if err := dec.Decode(&fm); err != nil {
		return nil, err
	}
	if len(fm) == 0 {
		return nil, nil
	}
	return fm, nil
}

func encodeEmbedding(vec []float32) []byte {
	if len(vec) == 0 {
		return nil
	}
	buf := make([]byte, len(vec)*4)
	for i, v := range vec {
		binary.LittleEndian.PutUint32(buf[i*4:], math.Float32bits(v))
	}
	return buf
}

func decodeEmbedding(buf []byte) ([]float32, error) {
	if len(buf) == 0 {
		return nil, nil
	}
	if len(buf)%4 != 0 {
		return nil, fmt.Errorf("invalid embedding blob length %d (must be multiple of 4)", len(buf))
	}
	vec := make([]float32, len(buf)/4)
	for i := range vec {
		vec[i] = math.Float32frombits(binary.LittleEndian.Uint32(buf[i*4:]))
	}
	return vec, nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
