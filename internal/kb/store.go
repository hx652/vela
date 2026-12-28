package kb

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
	"strconv"
	"strings"
	"time"

	"github.com/hx652/vela/internal/markdown"
	"github.com/hx652/vela/internal/retrieval"
	_ "modernc.org/sqlite"
)

const (
	schemaVersion = "1"

	metaKeySchemaVersion = "schema_version"
	metaKeyRootPath      = "root_path"
	metaKeyEmbedFP       = "embed_fingerprint"
	metaKeyVectorDim     = "vector_dim"
	metaKeyLastSyncedAt  = "last_synced_at"
	metaKeySyncVersion   = "sync_version"

	vectorLookupBatchSize = 500
)

var storeTables = []string{"meta", "documents", "chunks", "links"}

var storeSchemaDDL = []string{
	`CREATE TABLE meta (
		key   TEXT PRIMARY KEY,
		value TEXT NOT NULL
	)`,
	`CREATE TABLE documents (
		id           INTEGER PRIMARY KEY AUTOINCREMENT,
		path         TEXT NOT NULL UNIQUE,
		title        TEXT NOT NULL,
		summary      TEXT NOT NULL DEFAULT '',
		tags_json    TEXT NOT NULL DEFAULT '[]',
		created_at   TEXT NOT NULL DEFAULT '',
		updated_at   TEXT NOT NULL DEFAULT '',
		content_hash TEXT NOT NULL,
		mtime_unix   INTEGER NOT NULL,
		size_bytes   INTEGER NOT NULL,
		line_count   INTEGER NOT NULL
	)`,
	`CREATE TABLE chunks (
		id           INTEGER PRIMARY KEY AUTOINCREMENT,
		doc_id       INTEGER NOT NULL REFERENCES documents(id) ON DELETE CASCADE,
		is_summary   INTEGER NOT NULL CHECK (is_summary IN (0, 1)),
		ordinal      INTEGER NOT NULL,
		heading_path TEXT NOT NULL DEFAULT '',
		start_line   INTEGER NOT NULL,
		end_line     INTEGER NOT NULL,
		text         TEXT NOT NULL,
		content_hash TEXT NOT NULL,
		vector_blob  BLOB,
		UNIQUE(doc_id, is_summary, ordinal)
	)`,
	`CREATE INDEX idx_chunks_content_hash ON chunks(content_hash)`,
	`CREATE TABLE links (
		id            INTEGER PRIMARY KEY AUTOINCREMENT,
		source_doc_id INTEGER NOT NULL REFERENCES documents(id) ON DELETE CASCADE,
		target_path   TEXT NOT NULL,
		fragment      TEXT NOT NULL DEFAULT '',
		raw_target    TEXT NOT NULL,
		text          TEXT NOT NULL,
		line          INTEGER NOT NULL,
		context_line  TEXT NOT NULL
	)`,
	`CREATE INDEX idx_links_source ON links(source_doc_id)`,
	`CREATE INDEX idx_links_target ON links(target_path)`,
}

type store struct {
	db *sql.DB
}

type docSnapshot struct {
	found       bool
	contentHash string
	links       []markdown.Link
	backlinks   []Backlink
}

type fileStatRecord struct {
	mtimeNano int64
	size      int64
}

type statusBaseline struct {
	docCount           int
	chunkCount         int
	missingVectorCount int
	lastSyncedAt       *time.Time
	embedFingerprint   string
	vectorDim          int
	syncVersion        uint64
	files              map[string]fileStatRecord
}

// syncedDocMeta holds per-document snapshot state needed by Wave 3 Sync.
type syncedDocMeta struct {
	id          int64
	path        string
	contentHash string
	mtimeNano   int64
	size        int64
}

// syncBaseline holds the SQLite state read at the start of Wave 3 Sync.
type syncBaseline struct {
	docs               map[string]syncedDocMeta
	chunkCount         int
	missingVectorCount int
	embedFingerprint   string
	vectorDim          int
	lastSyncedAt       *time.Time
	syncVersion        uint64
}

// syncTouch updates only stat metadata when a file's content hash is unchanged.
type syncTouch struct {
	path      string
	mtimeNano int64
	size      int64
}

// syncChunkWrite is a body chunk or summary pseudo-chunk to persist during Sync.
type syncChunkWrite struct {
	isSummary   bool
	ordinal     int
	headingPath string
	startLine   int
	endLine     int
	text        string
	contentHash string
	vector      []float32
}

// syncDocUpsert is a document and its derived chunks/links to persist during Sync.
type syncDocUpsert struct {
	path        string
	title       string
	summary     string
	tags        []string
	createdAt   string
	updatedAt   string
	contentHash string
	mtimeNano   int64
	size        int64
	lineCount   int
	chunks      []syncChunkWrite
	links       []markdown.Link
}

// syncCommit describes a single atomic SQLite commit produced by Wave 3 Sync.
type syncCommit struct {
	touches          []syncTouch
	deletes          []string
	upserts          []syncDocUpsert
	updateVectorMeta bool
	embedFingerprint string
	vectorDim        int
	syncedAt         time.Time
}

// searchLoadResult carries the SQLite state needed by Wave 3 Search lazy loading.
type searchLoadResult struct {
	synced             bool
	embedFingerprint   string
	vectorDim          int
	syncVersion        uint64
	chunkCount         int
	missingVectorCount int
	buildInput         retrieval.BuildInput
}

func openStore(ctx context.Context, dbPath, canonicalRoot string) (*store, error) {
	// Input validation.
	if strings.TrimSpace(dbPath) == "" {
		return nil, fmt.Errorf("%w: empty DBPath", ErrInvalidArgument)
	}
	absDBPath, err := filepath.Abs(dbPath)
	if err != nil {
		return nil, fmt.Errorf("kb: resolve db path %q: %w", dbPath, err)
	}
	if err := os.MkdirAll(filepath.Dir(absDBPath), 0o755); err != nil {
		return nil, fmt.Errorf("kb: create db directory: %w", err)
	}

	dsn := buildSQLiteDSN(absDBPath)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("kb: open sqlite %q: %w", absDBPath, err)
	}
	// Single pooled connection serializes intra-process writes cleanly under WAL.
	db.SetMaxOpenConns(1)

	s := &store{db: db}
	if err := s.init(ctx, canonicalRoot); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func buildSQLiteDSN(absDBPath string) string {
	u := url.URL{
		Scheme: "file",
		Path:   filepath.ToSlash(absDBPath),
	}
	q := url.Values{}
	q.Add("_pragma", "foreign_keys(1)")
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "journal_mode(WAL)")
	u.RawQuery = q.Encode()
	return u.String()
}

func (s *store) init(ctx context.Context, canonicalRoot string) error {
	var journalMode string
	if err := s.db.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&journalMode); err != nil {
		return fmt.Errorf("kb: verify journal_mode: %w", err)
	}
	if !strings.EqualFold(journalMode, "wal") {
		return fmt.Errorf("kb: expected sqlite journal_mode WAL, got %q", journalMode)
	}

	var fkEnabled int
	if err := s.db.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&fkEnabled); err != nil {
		return fmt.Errorf("kb: verify foreign_keys: %w", err)
	}
	if fkEnabled != 1 {
		return fmt.Errorf("kb: expected sqlite foreign_keys enabled, got %d", fkEnabled)
	}

	existing, err := s.existingTables(ctx)
	if err != nil {
		return err
	}

	switch len(existing) {
	case 0:
		return s.createSchema(ctx, canonicalRoot)
	case len(storeTables):
		return s.verifyExisting(ctx, canonicalRoot)
	default:
		return fmt.Errorf("kb: partial/corrupt index schema (found %d of %d tables)", len(existing), len(storeTables))
	}
}

func (s *store) existingTables(ctx context.Context) (map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT name FROM sqlite_master WHERE type = 'table' AND name IN ('meta', 'documents', 'chunks', 'links')`,
	)
	if err != nil {
		return nil, fmt.Errorf("kb: inspect sqlite_master: %w", err)
	}
	defer rows.Close()

	found := make(map[string]bool, len(storeTables))
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("kb: scan sqlite_master: %w", err)
		}
		found[name] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("kb: iterate sqlite_master: %w", err)
	}
	return found, nil
}

func (s *store) createSchema(ctx context.Context, canonicalRoot string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("kb: begin schema tx: %w", err)
	}
	defer tx.Rollback()

	for _, stmt := range storeSchemaDDL {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("kb: create schema: %w", err)
		}
	}
	if err := setMetaTx(ctx, tx, metaKeySchemaVersion, schemaVersion); err != nil {
		return err
	}
	if err := setMetaTx(ctx, tx, metaKeyRootPath, canonicalRoot); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("kb: commit schema tx: %w", err)
	}
	return nil
}

func (s *store) verifyExisting(ctx context.Context, canonicalRoot string) error {
	meta, err := s.readMetaMap(ctx, nil, metaKeySchemaVersion, metaKeyRootPath)
	if err != nil {
		return err
	}
	if ver := meta[metaKeySchemaVersion]; ver != schemaVersion {
		return fmt.Errorf("kb: unsupported schema version %q (expected %q)", ver, schemaVersion)
	}
	recordedRoot, ok := meta[metaKeyRootPath]
	if !ok || recordedRoot == "" {
		return fmt.Errorf("%w: index database missing recorded root path", ErrRootMismatch)
	}
	if recordedRoot != canonicalRoot {
		return fmt.Errorf("%w: db records %q, configured %q", ErrRootMismatch, recordedRoot, canonicalRoot)
	}
	return nil
}

func (s *store) close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

func (s *store) docCount(ctx context.Context) (int, error) {
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM documents`).Scan(&n); err != nil {
		return 0, fmt.Errorf("kb: count documents: %w", err)
	}
	return n, nil
}

func (s *store) list(ctx context.Context, req ListRequest, sortOrder ListSort, prefix string) (int, []DocSummary, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return 0, nil, fmt.Errorf("kb: begin list tx: %w", err)
	}
	defer tx.Rollback()

	var where string
	var filterArgs []any
	if prefix != "" {
		// Exact prefix match without LIKE wildcard interpretation.
		where = ` WHERE substr(path, 1, length(?)) = ?`
		filterArgs = []any{prefix, prefix}
	}

	var total int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM documents`+where, filterArgs...).Scan(&total); err != nil {
		return 0, nil, fmt.Errorf("kb: count listed documents: %w", err)
	}

	var orderBy string
	switch sortOrder {
	case SortByPath:
		orderBy = ` ORDER BY path ASC`
	case SortByUpdated:
		orderBy = ` ORDER BY updated_at DESC, path ASC`
	case SortByCreated:
		orderBy = ` ORDER BY created_at DESC, path ASC`
	default:
		return 0, nil, fmt.Errorf("%w: unsupported sort %q", ErrInvalidArgument, sortOrder)
	}

	query := `SELECT path, title, summary, tags_json, created_at, updated_at FROM documents` + where + orderBy
	queryArgs := append([]any(nil), filterArgs...)
	if req.Limit != nil {
		query += ` LIMIT ?`
		queryArgs = append(queryArgs, *req.Limit)
	}

	rows, err := tx.QueryContext(ctx, query, queryArgs...)
	if err != nil {
		return 0, nil, fmt.Errorf("kb: query list documents: %w", err)
	}
	defer rows.Close()

	docs := make([]DocSummary, 0)
	for rows.Next() {
		var d DocSummary
		var tagsJSON string
		if err := rows.Scan(&d.Path, &d.Title, &d.Summary, &tagsJSON, &d.CreatedAt, &d.UpdatedAt); err != nil {
			return 0, nil, fmt.Errorf("kb: scan listed document: %w", err)
		}
		if tagsJSON != "" && tagsJSON != "[]" {
			var tags []string
			if err := json.Unmarshal([]byte(tagsJSON), &tags); err != nil {
				return 0, nil, fmt.Errorf("kb: decode tags for %q: %w", d.Path, err)
			}
			if len(tags) > 0 {
				d.Tags = tags
			}
		}
		docs = append(docs, d)
	}
	if err := rows.Err(); err != nil {
		return 0, nil, fmt.Errorf("kb: iterate listed documents: %w", err)
	}
	return total, docs, nil
}

// getSnapshot reads doc hash, outgoing Links, and incoming Backlinks inside a
// single consistent read-only transaction.
func (s *store) getSnapshot(ctx context.Context, relPath string) (docSnapshot, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return docSnapshot{}, fmt.Errorf("kb: begin get snapshot tx: %w", err)
	}
	defer tx.Rollback()

	snap := docSnapshot{
		links:     make([]markdown.Link, 0),
		backlinks: make([]Backlink, 0),
	}

	var docID int64
	err = tx.QueryRowContext(ctx, `SELECT id, content_hash FROM documents WHERE path = ?`, relPath).Scan(&docID, &snap.contentHash)
	if errors.Is(err, sql.ErrNoRows) {
		return snap, nil
	}
	if err != nil {
		return docSnapshot{}, fmt.Errorf("kb: query document hash for %q: %w", relPath, err)
	}
	snap.found = true

	linkRows, err := tx.QueryContext(ctx,
		`SELECT target_path, fragment, raw_target, text, line, context_line
		 FROM links
		 WHERE source_doc_id = ?
		 ORDER BY line ASC, id ASC`,
		docID,
	)
	if err != nil {
		return docSnapshot{}, fmt.Errorf("kb: query outgoing links for %q: %w", relPath, err)
	}
	for linkRows.Next() {
		var l markdown.Link
		if err := linkRows.Scan(&l.TargetPath, &l.Fragment, &l.RawTarget, &l.Text, &l.Line, &l.ContextLine); err != nil {
			linkRows.Close()
			return docSnapshot{}, fmt.Errorf("kb: scan outgoing link for %q: %w", relPath, err)
		}
		snap.links = append(snap.links, l)
	}
	if err := linkRows.Err(); err != nil {
		linkRows.Close()
		return docSnapshot{}, fmt.Errorf("kb: iterate outgoing links for %q: %w", relPath, err)
	}
	linkRows.Close()

	backRows, err := tx.QueryContext(ctx,
		`SELECT d.path, d.title, l.text, l.line, l.context_line
		 FROM links l
		 JOIN documents d ON l.source_doc_id = d.id
		 WHERE l.target_path = ?
		 ORDER BY d.path ASC, l.line ASC, l.id ASC`,
		relPath,
	)
	if err != nil {
		return docSnapshot{}, fmt.Errorf("kb: query backlinks for %q: %w", relPath, err)
	}
	for backRows.Next() {
		var b Backlink
		if err := backRows.Scan(&b.SourcePath, &b.SourceTitle, &b.Text, &b.Line, &b.ContextLine); err != nil {
			backRows.Close()
			return docSnapshot{}, fmt.Errorf("kb: scan backlink for %q: %w", relPath, err)
		}
		snap.backlinks = append(snap.backlinks, b)
	}
	if err := backRows.Err(); err != nil {
		backRows.Close()
		return docSnapshot{}, fmt.Errorf("kb: iterate backlinks for %q: %w", relPath, err)
	}
	backRows.Close()

	return snap, nil
}

func (s *store) statusBaseline(ctx context.Context) (statusBaseline, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return statusBaseline{}, fmt.Errorf("kb: begin status baseline tx: %w", err)
	}
	defer tx.Rollback()

	base := statusBaseline{
		files: make(map[string]fileStatRecord),
	}

	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM documents`).Scan(&base.docCount); err != nil {
		return statusBaseline{}, fmt.Errorf("kb: count documents: %w", err)
	}
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*), COALESCE(SUM(CASE WHEN vector_blob IS NULL THEN 1 ELSE 0 END), 0) FROM chunks`,
	).Scan(&base.chunkCount, &base.missingVectorCount); err != nil {
		return statusBaseline{}, fmt.Errorf("kb: count chunks: %w", err)
	}

	meta, err := s.readMetaMap(ctx, tx, metaKeyLastSyncedAt, metaKeyEmbedFP, metaKeyVectorDim, metaKeySyncVersion)
	if err != nil {
		return statusBaseline{}, err
	}
	base.embedFingerprint = meta[metaKeyEmbedFP]
	if raw := meta[metaKeyVectorDim]; raw != "" {
		dim, err := strconv.Atoi(raw)
		if err != nil {
			return statusBaseline{}, fmt.Errorf("kb: parse vector_dim %q: %w", raw, err)
		}
		base.vectorDim = dim
	}
	if raw := meta[metaKeySyncVersion]; raw != "" {
		ver, err := strconv.ParseUint(raw, 10, 64)
		if err != nil {
			return statusBaseline{}, fmt.Errorf("kb: parse sync_version %q: %w", raw, err)
		}
		base.syncVersion = ver
	}
	if raw := meta[metaKeyLastSyncedAt]; raw != "" {
		ts, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			return statusBaseline{}, fmt.Errorf("kb: parse last_synced_at %q: %w", raw, err)
		}
		base.lastSyncedAt = &ts
	}

	rows, err := tx.QueryContext(ctx, `SELECT path, mtime_unix, size_bytes FROM documents`)
	if err != nil {
		return statusBaseline{}, fmt.Errorf("kb: query document stats: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var rel string
		var rec fileStatRecord
		if err := rows.Scan(&rel, &rec.mtimeNano, &rec.size); err != nil {
			return statusBaseline{}, fmt.Errorf("kb: scan document stat: %w", err)
		}
		base.files[rel] = rec
	}
	if err := rows.Err(); err != nil {
		return statusBaseline{}, fmt.Errorf("kb: iterate document stats: %w", err)
	}
	return base, nil
}

// loadSyncBaseline returns the SQLite state needed by Wave 3 Sync.
func (s *store) loadSyncBaseline(ctx context.Context) (syncBaseline, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return syncBaseline{}, fmt.Errorf("kb: begin sync baseline tx: %w", err)
	}
	defer tx.Rollback()

	base := syncBaseline{
		docs: make(map[string]syncedDocMeta),
	}

	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*), COALESCE(SUM(CASE WHEN vector_blob IS NULL THEN 1 ELSE 0 END), 0) FROM chunks`,
	).Scan(&base.chunkCount, &base.missingVectorCount); err != nil {
		return syncBaseline{}, fmt.Errorf("kb: count chunks: %w", err)
	}

	meta, err := s.readMetaMap(ctx, tx, metaKeyLastSyncedAt, metaKeyEmbedFP, metaKeyVectorDim, metaKeySyncVersion)
	if err != nil {
		return syncBaseline{}, err
	}
	base.embedFingerprint = meta[metaKeyEmbedFP]
	if raw := meta[metaKeyVectorDim]; raw != "" {
		dim, err := strconv.Atoi(raw)
		if err != nil {
			return syncBaseline{}, fmt.Errorf("kb: parse vector_dim %q: %w", raw, err)
		}
		base.vectorDim = dim
	}
	if raw := meta[metaKeySyncVersion]; raw != "" {
		ver, err := strconv.ParseUint(raw, 10, 64)
		if err != nil {
			return syncBaseline{}, fmt.Errorf("kb: parse sync_version %q: %w", raw, err)
		}
		base.syncVersion = ver
	}
	if raw := meta[metaKeyLastSyncedAt]; raw != "" {
		ts, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			return syncBaseline{}, fmt.Errorf("kb: parse last_synced_at %q: %w", raw, err)
		}
		base.lastSyncedAt = &ts
	}

	rows, err := tx.QueryContext(ctx, `SELECT id, path, content_hash, mtime_unix, size_bytes FROM documents`)
	if err != nil {
		return syncBaseline{}, fmt.Errorf("kb: query synced docs: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var d syncedDocMeta
		if err := rows.Scan(&d.id, &d.path, &d.contentHash, &d.mtimeNano, &d.size); err != nil {
			return syncBaseline{}, fmt.Errorf("kb: scan synced doc: %w", err)
		}
		base.docs[d.path] = d
	}
	if err := rows.Err(); err != nil {
		return syncBaseline{}, fmt.Errorf("kb: iterate synced docs: %w", err)
	}
	return base, nil
}

// lookupVectorsByHash fetches stored chunk vectors keyed by content_hash for
// incremental vector reuse in Wave 3 Sync.
func (s *store) lookupVectorsByHash(ctx context.Context, hashes []string) (map[string][]float32, error) {
	out := make(map[string][]float32, len(hashes))
	if len(hashes) == 0 {
		return out, nil
	}

	for start := 0; start < len(hashes); start += vectorLookupBatchSize {
		end := start + vectorLookupBatchSize
		if end > len(hashes) {
			end = len(hashes)
		}
		batch := hashes[start:end]

		placeholders := strings.Repeat("?,", len(batch))
		placeholders = placeholders[:len(placeholders)-1]
		args := make([]any, len(batch))
		for i, h := range batch {
			args[i] = h
		}

		query := `SELECT content_hash, vector_blob FROM chunks WHERE vector_blob IS NOT NULL AND content_hash IN (` + placeholders + `)`
		rows, err := s.db.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, fmt.Errorf("kb: lookup vectors by hash: %w", err)
		}
		for rows.Next() {
			var h string
			var blob []byte
			if err := rows.Scan(&h, &blob); err != nil {
				rows.Close()
				return nil, fmt.Errorf("kb: scan vector lookup row: %w", err)
			}
			if _, exists := out[h]; exists {
				continue
			}
			vec, err := decodeVector(blob)
			if err != nil {
				rows.Close()
				return nil, fmt.Errorf("kb: decode vector for hash %q: %w", h, err)
			}
			out[h] = vec
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, fmt.Errorf("kb: iterate vector lookup rows: %w", err)
		}
		rows.Close()
	}
	return out, nil
}

// applySync commits a Wave 3 Sync batch in a single short write transaction.
// Never uses INSERT OR REPLACE on documents so ON DELETE CASCADE cannot fire.
func (s *store) applySync(ctx context.Context, commit syncCommit) (uint64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("kb: begin sync commit tx: %w", err)
	}
	defer tx.Rollback()

	for _, t := range commit.touches {
		if _, err := tx.ExecContext(ctx,
			`UPDATE documents SET mtime_unix = ?, size_bytes = ? WHERE path = ?`,
			t.mtimeNano, t.size, t.path,
		); err != nil {
			return 0, fmt.Errorf("kb: touch document %q: %w", t.path, err)
		}
	}

	for _, path := range commit.deletes {
		if _, err := tx.ExecContext(ctx, `DELETE FROM documents WHERE path = ?`, path); err != nil {
			return 0, fmt.Errorf("kb: delete document %q: %w", path, err)
		}
	}

	for _, doc := range commit.upserts {
		tags := doc.tags
		if tags == nil {
			tags = []string{}
		}
		tagsBytes, err := json.Marshal(tags)
		if err != nil {
			return 0, fmt.Errorf("kb: encode tags for %q: %w", doc.path, err)
		}

		var docID int64
		err = tx.QueryRowContext(ctx,
			`INSERT INTO documents (path, title, summary, tags_json, created_at, updated_at, content_hash, mtime_unix, size_bytes, line_count)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT(path) DO UPDATE SET
				title        = excluded.title,
				summary      = excluded.summary,
				tags_json    = excluded.tags_json,
				created_at   = excluded.created_at,
				updated_at   = excluded.updated_at,
				content_hash = excluded.content_hash,
				mtime_unix   = excluded.mtime_unix,
				size_bytes   = excluded.size_bytes,
				line_count   = excluded.line_count
			 RETURNING id`,
			doc.path, doc.title, doc.summary, string(tagsBytes), doc.createdAt, doc.updatedAt,
			doc.contentHash, doc.mtimeNano, doc.size, doc.lineCount,
		).Scan(&docID)
		if err != nil {
			return 0, fmt.Errorf("kb: upsert document %q: %w", doc.path, err)
		}

		if _, err := tx.ExecContext(ctx, `DELETE FROM chunks WHERE doc_id = ?`, docID); err != nil {
			return 0, fmt.Errorf("kb: clear chunks for %q: %w", doc.path, err)
		}
		for _, ch := range doc.chunks {
			isSummary := 0
			if ch.isSummary {
				isSummary = 1
			}
			var vecBlob any
			if len(ch.vector) > 0 {
				vecBlob = encodeVector(ch.vector)
			}
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO chunks (doc_id, is_summary, ordinal, heading_path, start_line, end_line, text, content_hash, vector_blob)
				 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				docID, isSummary, ch.ordinal, ch.headingPath, ch.startLine, ch.endLine, ch.text, ch.contentHash, vecBlob,
			); err != nil {
				return 0, fmt.Errorf("kb: insert chunk for %q: %w", doc.path, err)
			}
		}

		if _, err := tx.ExecContext(ctx, `DELETE FROM links WHERE source_doc_id = ?`, docID); err != nil {
			return 0, fmt.Errorf("kb: clear links for %q: %w", doc.path, err)
		}
		for _, l := range doc.links {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO links (source_doc_id, target_path, fragment, raw_target, text, line, context_line)
				 VALUES (?, ?, ?, ?, ?, ?, ?)`,
				docID, l.TargetPath, l.Fragment, l.RawTarget, l.Text, l.Line, l.ContextLine,
			); err != nil {
				return 0, fmt.Errorf("kb: insert link for %q: %w", doc.path, err)
			}
		}
	}

	if commit.updateVectorMeta {
		if err := setMetaTx(ctx, tx, metaKeyEmbedFP, commit.embedFingerprint); err != nil {
			return 0, err
		}
		if err := setMetaTx(ctx, tx, metaKeyVectorDim, strconv.Itoa(commit.vectorDim)); err != nil {
			return 0, err
		}
	}

	syncedAt := commit.syncedAt
	if syncedAt.IsZero() {
		syncedAt = time.Now().UTC()
	}
	if err := setMetaTx(ctx, tx, metaKeyLastSyncedAt, syncedAt.UTC().Format(time.RFC3339Nano)); err != nil {
		return 0, err
	}

	meta, err := s.readMetaMap(ctx, tx, metaKeySyncVersion)
	if err != nil {
		return 0, err
	}
	var nextVer uint64 = 1
	if raw := meta[metaKeySyncVersion]; raw != "" {
		cur, err := strconv.ParseUint(raw, 10, 64)
		if err != nil {
			return 0, fmt.Errorf("kb: parse sync_version %q: %w", raw, err)
		}
		nextVer = cur + 1
	}
	if err := setMetaTx(ctx, tx, metaKeySyncVersion, strconv.FormatUint(nextVer, 10)); err != nil {
		return 0, err
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("kb: commit sync tx: %w", err)
	}
	return nextVer, nil
}

// loadSearchInput reads all documents and chunks from a single consistent
// read-only transaction to build *retrieval.SearchData in Wave 3.
func (s *store) loadSearchInput(ctx context.Context, includeVectors bool) (searchLoadResult, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return searchLoadResult{}, fmt.Errorf("kb: begin search load tx: %w", err)
	}
	defer tx.Rollback()

	var res searchLoadResult
	meta, err := s.readMetaMap(ctx, tx, metaKeyLastSyncedAt, metaKeyEmbedFP, metaKeyVectorDim, metaKeySyncVersion)
	if err != nil {
		return searchLoadResult{}, err
	}
	res.synced = meta[metaKeyLastSyncedAt] != ""
	res.embedFingerprint = meta[metaKeyEmbedFP]
	if raw := meta[metaKeyVectorDim]; raw != "" {
		dim, err := strconv.Atoi(raw)
		if err != nil {
			return searchLoadResult{}, fmt.Errorf("kb: parse vector_dim %q: %w", raw, err)
		}
		res.vectorDim = dim
	}
	if raw := meta[metaKeySyncVersion]; raw != "" {
		ver, err := strconv.ParseUint(raw, 10, 64)
		if err != nil {
			return searchLoadResult{}, fmt.Errorf("kb: parse sync_version %q: %w", raw, err)
		}
		res.syncVersion = ver
	}
	if !res.synced {
		return res, nil
	}

	docRows, err := tx.QueryContext(ctx, `SELECT id, path, title FROM documents ORDER BY id ASC`)
	if err != nil {
		return searchLoadResult{}, fmt.Errorf("kb: query search docs: %w", err)
	}
	docs := make([]retrieval.DocInput, 0)
	for docRows.Next() {
		var d retrieval.DocInput
		if err := docRows.Scan(&d.DocID, &d.Path, &d.Title); err != nil {
			docRows.Close()
			return searchLoadResult{}, fmt.Errorf("kb: scan search doc: %w", err)
		}
		docs = append(docs, d)
	}
	if err := docRows.Err(); err != nil {
		docRows.Close()
		return searchLoadResult{}, fmt.Errorf("kb: iterate search docs: %w", err)
	}
	docRows.Close()

	chunkRows, err := tx.QueryContext(ctx,
		`SELECT doc_id, is_summary, ordinal, heading_path, start_line, end_line, text, vector_blob
		 FROM chunks
		 ORDER BY doc_id ASC, is_summary ASC, ordinal ASC`,
	)
	if err != nil {
		return searchLoadResult{}, fmt.Errorf("kb: query search chunks: %w", err)
	}
	chunks := make([]retrieval.ChunkInput, 0)
	for chunkRows.Next() {
		var c retrieval.ChunkInput
		var isSummary int
		var blob []byte
		if err := chunkRows.Scan(&c.DocID, &isSummary, &c.Ordinal, &c.HeadingPath, &c.StartLine, &c.EndLine, &c.Text, &blob); err != nil {
			chunkRows.Close()
			return searchLoadResult{}, fmt.Errorf("kb: scan search chunk: %w", err)
		}
		c.IsSummary = isSummary == 1
		if len(blob) == 0 {
			res.missingVectorCount++
		} else if includeVectors && res.vectorDim > 0 {
			vec, err := decodeVector(blob)
			if err != nil {
				chunkRows.Close()
				return searchLoadResult{}, fmt.Errorf("kb: decode search chunk vector: %w", err)
			}
			c.Vector = vec
		}
		chunks = append(chunks, c)
	}
	if err := chunkRows.Err(); err != nil {
		chunkRows.Close()
		return searchLoadResult{}, fmt.Errorf("kb: iterate search chunks: %w", err)
	}
	chunkRows.Close()

	res.chunkCount = len(chunks)
	vectorDim := 0
	if includeVectors && res.missingVectorCount == 0 {
		vectorDim = res.vectorDim
	} else {
		for i := range chunks {
			chunks[i].Vector = nil
		}
	}
	res.buildInput = retrieval.BuildInput{
		VectorDim: vectorDim,
		Docs:      docs,
		Chunks:    chunks,
	}
	return res, nil
}

func (s *store) readMetaMap(ctx context.Context, tx *sql.Tx, keys ...string) (map[string]string, error) {
	out := make(map[string]string, len(keys))
	if len(keys) == 0 {
		return out, nil
	}
	placeholders := strings.Repeat("?,", len(keys))
	placeholders = placeholders[:len(placeholders)-1]
	args := make([]any, len(keys))
	for i, k := range keys {
		args[i] = k
	}
	query := `SELECT key, value FROM meta WHERE key IN (` + placeholders + `)`

	var rows *sql.Rows
	var err error
	if tx != nil {
		rows, err = tx.QueryContext(ctx, query, args...)
	} else {
		rows, err = s.db.QueryContext(ctx, query, args...)
	}
	if err != nil {
		return nil, fmt.Errorf("kb: query meta: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, fmt.Errorf("kb: scan meta row: %w", err)
		}
		out[k] = v
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("kb: iterate meta rows: %w", err)
	}
	return out, nil
}

func setMetaTx(ctx context.Context, tx *sql.Tx, key, value string) error {
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO meta (key, value) VALUES (?, ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		key, value,
	); err != nil {
		return fmt.Errorf("kb: set meta %q: %w", key, err)
	}
	return nil
}

func encodeVector(v []float32) []byte {
	buf := make([]byte, len(v)*4)
	for i, f := range v {
		binary.LittleEndian.PutUint32(buf[i*4:], math.Float32bits(f))
	}
	return buf
}

func decodeVector(b []byte) ([]float32, error) {
	if len(b)%4 != 0 {
		return nil, fmt.Errorf("invalid vector blob length %d", len(b))
	}
	n := len(b) / 4
	out := make([]float32, n)
	for i := 0; i < n; i++ {
		out[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[i*4:]))
	}
	return out, nil
}
