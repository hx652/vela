package store_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/hx652/vela/internal/model"
	"github.com/hx652/vela/internal/store"
)

func openTestStore(t *testing.T) (*store.Store, string) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "nested", "dir", "vela.db")
	s, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("Open(%q) failed: %v", dbPath, err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("Close failed: %v", err)
		}
	})
	return s, dbPath
}

func TestOpenCloseAndEmptyLoadAll(t *testing.T) {
	s, dbPath := openTestStore(t)

	docs, chunks, links, meta, err := s.LoadAll(context.Background())
	if err != nil {
		t.Fatalf("LoadAll on empty db failed: %v", err)
	}
	if len(docs) != 0 || len(chunks) != 0 || len(links) != 0 {
		t.Fatalf("expected empty slices, got docs=%d chunks=%d links=%d", len(docs), len(chunks), len(links))
	}
	if store.SchemaVersion != 3 {
		t.Fatalf("expected store.SchemaVersion=3, got %d", store.SchemaVersion)
	}
	if meta.SchemaVersion != store.SchemaVersion {
		t.Fatalf("expected SchemaVersion=%d, got %d", store.SchemaVersion, meta.SchemaVersion)
	}
	if meta.VaultRoot != "" || meta.EmbedFingerprint != "" || meta.LastSyncAt != nil {
		t.Fatalf("expected empty vault_root, embed fingerprint, and nil LastSyncAt, got %+v", meta)
	}

	// Verify WAL mode and foreign_keys via a separate check on the file.
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("raw sql.Open failed: %v", err)
	}
	defer rawDB.Close()

	var journalMode string
	if err := rawDB.QueryRow(`PRAGMA journal_mode;`).Scan(&journalMode); err != nil {
		t.Fatalf("query journal_mode: %v", err)
	}
	if journalMode != "wal" {
		t.Fatalf("expected journal_mode=wal, got %q", journalMode)
	}
}

func TestOpenEmptyPathFails(t *testing.T) {
	if _, err := store.Open(""); err == nil {
		t.Fatal("expected error when opening empty dbPath")
	}
}

func TestApplyDiffInsertUpdateDeleteAndReload(t *testing.T) {
	ctx := context.Background()
	s, dbPath := openTestStore(t)

	syncTime1 := time.Date(2026, 11, 27, 10, 30, 45, 123456789, time.UTC)
	docA := model.Document{
		Path:        "notes/a.md",
		ContentHash: "hash-a-1",
		Title:       "Doc A",
		Summary:     "Summary of A",
		Frontmatter: map[string]any{
			"tags":   []any{"go", "sqlite"},
			"draft":  false,
			"weight": json.Number("42"),
			"big_id": json.Number("9007199254740993"),
			"nested": map[string]any{"author": "alice"},
		},
		MtimeUnixNano: 1700000000123456789,
		Size:          512,
		TotalLines:    20,
	}
	docB := model.Document{
		Path:          "notes/b.md",
		ContentHash:   "hash-b-1",
		Title:         "Doc B",
		Summary:       "",
		Frontmatter:   nil,
		MtimeUnixNano: 1700000000999999999,
		Size:          128,
		TotalLines:    10,
	}

	embA0 := []float32{
		0.0,
		-0.0,
		1.0,
		-1.0,
		1.0 / 3.0,
		math.MaxFloat32,
		-math.MaxFloat32,
		math.SmallestNonzeroFloat32,
		0.12345679,
		-98765.43,
	}

	diff1 := store.Diff{
		UpsertDocs: []model.Document{docA, docB},
		UpsertChunks: map[string][]model.Chunk{
			"notes/a.md": {
				{
					DocPath:      "notes/a.md",
					Ordinal:      0,
					IsSummary:    true,
					HeadingChain: "Doc A",
					StartLine:    1,
					EndLine:      5,
					Text:         "Summary of A",
					IndexText:    "Doc A\nSummary of A",
					CacheKey:     "ck-a-0",
					Embedding:    embA0,
				},
				{
					DocPath:      "notes/a.md",
					Ordinal:      1,
					IsSummary:    false,
					HeadingChain: "Doc A › Section 1",
					StartLine:    6,
					EndLine:      20,
					Text:         "Body text of A",
					IndexText:    "Doc A › Section 1\nBody text of A",
					CacheKey:     "ck-a-1",
					Embedding:    nil, // NULL BLOB case
				},
			},
			"notes/b.md": {
				{
					DocPath:      "notes/b.md",
					Ordinal:      0,
					IsSummary:    false,
					HeadingChain: "Doc B",
					StartLine:    1,
					EndLine:      10,
					Text:         "Body of B",
					IndexText:    "Doc B\nBody of B",
					CacheKey:     "ck-b-0",
					Embedding:    []float32{0.5, -0.25},
				},
			},
		},
		UpsertLinks: map[string][]model.Link{
			"notes/a.md": {
				{
					FromPath:    "notes/a.md",
					ToPath:      "notes/b.md",
					ContextLine: "See [Doc B](b.md) for architecture details.",
				},
			},
			"notes/b.md": {
				{
					FromPath:    "notes/b.md",
					ToPath:      "notes/a.md",
					ContextLine: "Back-reference to [Doc A](a.md).",
				},
			},
		},
		Meta: model.Meta{
			SchemaVersion:    store.SchemaVersion,
			VaultRoot:        "/srv/vault/notes",
			EmbedFingerprint: "openai|text-embedding-3-small|1536",
			LastSyncAt:       &syncTime1,
		},
	}

	if err := s.ApplyDiff(ctx, diff1); err != nil {
		t.Fatalf("ApplyDiff(diff1) failed: %v", err)
	}

	// Verify everything round-trips accurately.
	docs, chunks, links, meta, err := s.LoadAll(ctx)
	if err != nil {
		t.Fatalf("LoadAll after diff1 failed: %v", err)
	}
	if len(docs) != 2 {
		t.Fatalf("expected 2 docs, got %d", len(docs))
	}
	if !reflect.DeepEqual(docs[0], docA) {
		t.Errorf("docA mismatch:\ngot:  %+v\nwant: %+v", docs[0], docA)
	}
	if !reflect.DeepEqual(docs[1], docB) {
		t.Errorf("docB mismatch:\ngot:  %+v\nwant: %+v", docs[1], docB)
	}

	if len(chunks) != 3 {
		t.Fatalf("expected 3 chunks, got %d", len(chunks))
	}
	if chunks[0].ID <= 0 || !chunks[0].IsSummary || chunks[0].DocPath != "notes/a.md" || chunks[0].Ordinal != 0 {
		t.Errorf("unexpected chunk[0]: %+v", chunks[0])
	}
	assertFloat32BitsEqual(t, chunks[0].Embedding, embA0)
	if chunks[1].IsSummary || chunks[1].Embedding != nil {
		t.Errorf("expected chunk[1] non-summary with nil embedding, got isSummary=%v emb=%v", chunks[1].IsSummary, chunks[1].Embedding)
	}
	assertFloat32BitsEqual(t, chunks[2].Embedding, []float32{0.5, -0.25})

	if len(links) != 2 {
		t.Fatalf("expected 2 links, got %d", len(links))
	}
	if links[0] != (model.Link{FromPath: "notes/a.md", ToPath: "notes/b.md", ContextLine: "See [Doc B](b.md) for architecture details."}) {
		t.Errorf("unexpected link[0]: %+v", links[0])
	}
	if links[1] != (model.Link{FromPath: "notes/b.md", ToPath: "notes/a.md", ContextLine: "Back-reference to [Doc A](a.md)."}) {
		t.Errorf("unexpected link[1]: %+v", links[1])
	}

	if meta.SchemaVersion != store.SchemaVersion || meta.VaultRoot != "/srv/vault/notes" || meta.EmbedFingerprint != "openai|text-embedding-3-small|1536" {
		t.Errorf("unexpected meta: %+v", meta)
	}
	if meta.LastSyncAt == nil || !meta.LastSyncAt.Equal(syncTime1) {
		t.Errorf("expected LastSyncAt=%v, got %v", syncTime1, meta.LastSyncAt)
	}

	// Update docA (metadata + chunks + links) and delete docB (testing cascade delete).
	syncTime2 := syncTime1.Add(5 * time.Minute)
	docAUpdated := docA
	docAUpdated.ContentHash = "hash-a-2"
	docAUpdated.Title = "Doc A Revised"
	docAUpdated.Frontmatter = map[string]any{"status": "published"}
	docAUpdated.TotalLines = 42

	diff2 := store.Diff{
		DeletePaths: []string{"notes/b.md"},
		UpsertDocs:  []model.Document{docAUpdated},
		UpsertChunks: map[string][]model.Chunk{
			"notes/a.md": {
				{
					DocPath:      "notes/a.md",
					Ordinal:      0,
					IsSummary:    false,
					HeadingChain: "Doc A Revised",
					StartLine:    1,
					EndLine:      12,
					Text:         "Updated body",
					IndexText:    "Doc A Revised\nUpdated body",
					CacheKey:     "ck-a-new",
					Embedding:    []float32{0.75, 0.25},
				},
			},
		},
		UpsertLinks: map[string][]model.Link{
			"notes/a.md": {}, // clear outgoing links
		},
		Meta: model.Meta{
			VaultRoot:        "/srv/vault/notes-v2",
			EmbedFingerprint: "openai|text-embedding-3-small|1536",
			LastSyncAt:       &syncTime2,
		},
	}

	if err := s.ApplyDiff(ctx, diff2); err != nil {
		t.Fatalf("ApplyDiff(diff2) failed: %v", err)
	}

	// Re-open the DB from disk to verify durability and schema preservation.
	if err := s.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	s2, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("re-Open failed: %v", err)
	}
	defer s2.Close()

	docs, chunks, links, meta, err = s2.LoadAll(ctx)
	if err != nil {
		t.Fatalf("LoadAll after re-Open failed: %v", err)
	}
	if len(docs) != 1 || !reflect.DeepEqual(docs[0], docAUpdated) {
		t.Fatalf("expected only docAUpdated, got %+v", docs)
	}
	if len(chunks) != 1 || chunks[0].DocPath != "notes/a.md" || chunks[0].CacheKey != "ck-a-new" {
		t.Fatalf("expected 1 updated chunk for docA (and docB chunks cascaded), got %+v", chunks)
	}
	if len(links) != 0 {
		t.Fatalf("expected 0 links (docA cleared, docB cascaded), got %+v", links)
	}
	if meta.VaultRoot != "/srv/vault/notes-v2" {
		t.Fatalf("expected VaultRoot=%q after reopen, got %q", "/srv/vault/notes-v2", meta.VaultRoot)
	}
	if meta.LastSyncAt == nil || !meta.LastSyncAt.Equal(syncTime2) {
		t.Fatalf("expected LastSyncAt=%v, got %v", syncTime2, meta.LastSyncAt)
	}
}

func TestUpsertDocPreservesExistingChunksAndLinks(t *testing.T) {
	ctx := context.Background()
	s, _ := openTestStore(t)

	// Insert doc + chunk + link.
	if err := s.ApplyDiff(ctx, store.Diff{
		UpsertDocs: []model.Document{{Path: "a.md", ContentHash: "h1", Title: "A"}},
		UpsertChunks: map[string][]model.Chunk{
			"a.md": {{DocPath: "a.md", Ordinal: 0, Text: "hello", IndexText: "A\nhello", CacheKey: "k1"}},
		},
		UpsertLinks: map[string][]model.Link{
			"a.md": {{FromPath: "a.md", ToPath: "b.md", ContextLine: "link"}},
		},
	}); err != nil {
		t.Fatalf("initial ApplyDiff failed: %v", err)
	}

	// Update document metadata only (no UpsertChunks / UpsertLinks).
	if err := s.ApplyDiff(ctx, store.Diff{
		UpsertDocs: []model.Document{{Path: "a.md", ContentHash: "h1", Title: "A", MtimeUnixNano: 999}},
	}); err != nil {
		t.Fatalf("metadata-only ApplyDiff failed: %v", err)
	}

	docs, chunks, links, _, err := s.LoadAll(ctx)
	if err != nil {
		t.Fatalf("LoadAll failed: %v", err)
	}
	if len(docs) != 1 || docs[0].MtimeUnixNano != 999 {
		t.Fatalf("expected updated mtime, got %+v", docs)
	}
	if len(chunks) != 1 {
		t.Fatalf("expected existing chunk to be preserved on doc upsert, got %d chunks", len(chunks))
	}
	if len(links) != 1 {
		t.Fatalf("expected existing link to be preserved on doc upsert, got %d links", len(links))
	}
}

func TestApplyDiffTransactionRollbackOnError(t *testing.T) {
	ctx := context.Background()
	s, _ := openTestStore(t)

	ts1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := s.ApplyDiff(ctx, store.Diff{
		UpsertDocs: []model.Document{{Path: "keep.md", ContentHash: "h1", Title: "Keep"}},
		UpsertChunks: map[string][]model.Chunk{
			"keep.md": {{DocPath: "keep.md", Ordinal: 0, Text: "original", IndexText: "Keep\noriginal", CacheKey: "k1"}},
		},
		UpsertLinks: map[string][]model.Link{
			"keep.md": {{FromPath: "keep.md", ToPath: "other.md", ContextLine: "keep link"}},
		},
		Meta: model.Meta{EmbedFingerprint: "fp1", LastSyncAt: &ts1},
	}); err != nil {
		t.Fatalf("seed ApplyDiff failed: %v", err)
	}

	// This diff deletes keep.md, inserts new.md, updates meta, AND fails with a
	// foreign-key violation when inserting a chunk for a non-existent document.
	// Everything must roll back atomically.
	ts2 := ts1.Add(time.Hour)
	err := s.ApplyDiff(ctx, store.Diff{
		DeletePaths: []string{"keep.md"},
		UpsertDocs:  []model.Document{{Path: "new.md", ContentHash: "h2", Title: "New"}},
		UpsertChunks: map[string][]model.Chunk{
			"does-not-exist.md": {
				{DocPath: "does-not-exist.md", Ordinal: 0, Text: "orphan", IndexText: "orphan", CacheKey: "k-orphan"},
			},
		},
		Meta: model.Meta{EmbedFingerprint: "fp2", LastSyncAt: &ts2},
	})
	if err == nil {
		t.Fatal("expected ApplyDiff to fail on foreign key violation, got nil")
	}

	docs, chunks, links, meta, err := s.LoadAll(ctx)
	if err != nil {
		t.Fatalf("LoadAll after rollback failed: %v", err)
	}
	if len(docs) != 1 || docs[0].Path != "keep.md" {
		t.Fatalf("expected keep.md intact after rollback, got %+v", docs)
	}
	if len(chunks) != 1 || chunks[0].DocPath != "keep.md" || chunks[0].Text != "original" {
		t.Fatalf("expected keep.md chunk intact after rollback, got %+v", chunks)
	}
	if len(links) != 1 || links[0].FromPath != "keep.md" {
		t.Fatalf("expected keep.md link intact after rollback, got %+v", links)
	}
	if meta.EmbedFingerprint != "fp1" || meta.LastSyncAt == nil || !meta.LastSyncAt.Equal(ts1) {
		t.Fatalf("expected original meta intact after rollback, got %+v", meta)
	}
}

func TestOpenResetsIncompatibleSchemaVersion(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "legacy.db")

	// Simulate an older v1 database with incompatible table schemas.
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("raw sql.Open failed: %v", err)
	}
	setup := []string{
		`CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);`,
		`INSERT INTO meta (key, value) VALUES ('schema_version', '1');`,
		`CREATE TABLE documents (id INTEGER PRIMARY KEY, legacy_name TEXT);`,
		`INSERT INTO documents (id, legacy_name) VALUES (1, 'old.md');`,
		`CREATE TABLE chunks (id INTEGER PRIMARY KEY, legacy_body TEXT);`,
		`CREATE TABLE links (src TEXT, dst TEXT);`,
	}
	for _, stmt := range setup {
		if _, err := rawDB.Exec(stmt); err != nil {
			t.Fatalf("legacy setup %q failed: %v", stmt, err)
		}
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("raw Close failed: %v", err)
	}

	// Opening with store.Open must detect schema_version=1 and recreate v2 tables cleanly.
	s, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open on legacy db failed: %v", err)
	}
	defer s.Close()

	docs, chunks, links, meta, err := s.LoadAll(ctx)
	if err != nil {
		t.Fatalf("LoadAll on reset db failed: %v", err)
	}
	if len(docs) != 0 || len(chunks) != 0 || len(links) != 0 {
		t.Fatalf("expected empty tables after schema reset, got docs=%d chunks=%d links=%d", len(docs), len(chunks), len(links))
	}
	if meta.SchemaVersion != store.SchemaVersion {
		t.Fatalf("expected SchemaVersion=%d after reset, got %d", store.SchemaVersion, meta.SchemaVersion)
	}

	// Verify current schema writes work on the recreated schema.
	if err := s.ApplyDiff(ctx, store.Diff{
		UpsertDocs: []model.Document{{Path: "fresh.md", ContentHash: "h", Title: "Fresh", TotalLines: 15}},
	}); err != nil {
		t.Fatalf("ApplyDiff after schema reset failed: %v", err)
	}
}

func TestOpenResetsV2SchemaToV3(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "v2.db")

	// Simulate an existing v2 cache DB whose documents table lacks total_lines.
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("raw sql.Open failed: %v", err)
	}
	setup := []string{
		`CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);`,
		`INSERT INTO meta (key, value) VALUES ('schema_version', '2');`,
		`INSERT INTO meta (key, value) VALUES ('vault_root', '/old/v2');`,
		`CREATE TABLE documents (
			path             TEXT PRIMARY KEY,
			content_hash     TEXT NOT NULL,
			title            TEXT NOT NULL,
			summary          TEXT NOT NULL,
			frontmatter_json TEXT NOT NULL,
			mtime_unix_nano  INTEGER NOT NULL,
			size             INTEGER NOT NULL
		);`,
		`INSERT INTO documents (path, content_hash, title, summary, frontmatter_json, mtime_unix_nano, size)
		 VALUES ('legacy.md', 'h1', 'Legacy', '', '{}', 100, 10);`,
		`CREATE TABLE chunks (id INTEGER PRIMARY KEY AUTOINCREMENT, doc_path TEXT NOT NULL);`,
		`CREATE TABLE links (from_path TEXT NOT NULL, to_path TEXT NOT NULL, context_line TEXT NOT NULL);`,
	}
	for _, stmt := range setup {
		if _, err := rawDB.Exec(stmt); err != nil {
			t.Fatalf("v2 setup %q failed: %v", stmt, err)
		}
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("raw Close failed: %v", err)
	}

	s, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open on v2 db failed: %v", err)
	}
	defer s.Close()

	docs, chunks, links, meta, err := s.LoadAll(ctx)
	if err != nil {
		t.Fatalf("LoadAll on reset v2 db failed: %v", err)
	}
	if len(docs) != 0 || len(chunks) != 0 || len(links) != 0 {
		t.Fatalf("expected empty tables after v2->v3 reset, got docs=%d chunks=%d links=%d", len(docs), len(chunks), len(links))
	}
	if meta.SchemaVersion != 3 {
		t.Fatalf("expected SchemaVersion=3 after v2 reset, got %d", meta.SchemaVersion)
	}
	if meta.VaultRoot != "" {
		t.Fatalf("expected old v2 meta cleared on reset, got VaultRoot=%q", meta.VaultRoot)
	}

	// Verify v3 total_lines column works after rebuild.
	want := model.Document{
		Path:        "rebuilt.md",
		ContentHash: "h3",
		Title:       "Rebuilt",
		TotalLines:  88,
	}
	if err := s.ApplyDiff(ctx, store.Diff{UpsertDocs: []model.Document{want}}); err != nil {
		t.Fatalf("ApplyDiff after v2->v3 reset failed: %v", err)
	}
	docs, _, _, _, err = s.LoadAll(ctx)
	if err != nil {
		t.Fatalf("LoadAll after v3 write failed: %v", err)
	}
	if len(docs) != 1 || docs[0].TotalLines != 88 {
		t.Fatalf("expected TotalLines=88 after v2->v3 rebuild, got %+v", docs)
	}
}

func TestOpenResetsMissingSchemaVersionRow(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "missing-version.db")

	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("raw sql.Open failed: %v", err)
	}
	if _, err := rawDB.Exec(`CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);`); err != nil {
		t.Fatalf("create meta failed: %v", err)
	}
	if _, err := rawDB.Exec(`INSERT INTO meta (key, value) VALUES ('vault_root', '/old');`); err != nil {
		t.Fatalf("insert meta failed: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("raw Close failed: %v", err)
	}

	s, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open failed: %v", err)
	}
	defer s.Close()

	_, _, _, meta, err := s.LoadAll(ctx)
	if err != nil {
		t.Fatalf("LoadAll failed: %v", err)
	}
	if store.SchemaVersion != 3 {
		t.Fatalf("expected store.SchemaVersion=3, got %d", store.SchemaVersion)
	}
	if meta.SchemaVersion != store.SchemaVersion {
		t.Fatalf("expected SchemaVersion=%d, got %d", store.SchemaVersion, meta.SchemaVersion)
	}
	if meta.VaultRoot != "" {
		t.Fatalf("expected old meta cleared on reset, got VaultRoot=%q", meta.VaultRoot)
	}
}

func TestOpenDoesNotOverwriteCorruptFile(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "corrupt.db")
	sentinel := []byte("this is definitely not a sqlite database file")
	if err := os.WriteFile(dbPath, sentinel, 0o600); err != nil {
		t.Fatalf("write corrupt file: %v", err)
	}

	if _, err := store.Open(dbPath); err == nil {
		t.Fatal("expected store.Open to fail on corrupt non-SQLite file")
	}

	got, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatalf("read corrupt file after Open: %v", err)
	}
	if !bytes.Equal(got, sentinel) {
		t.Fatalf("corrupt file was modified by failed Open: got %q, want %q", got, sentinel)
	}
}

func TestOpenSpecialCharactersInPathAndMemory(t *testing.T) {
	ctx := context.Background()

	// Path with spaces, '#', '?', and '%' must be properly URI-escaped in DSN.
	dbPath := filepath.Join(t.TempDir(), "my vault #1", "vela?cache%20test.db")
	s, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("Open(%q) failed: %v", dbPath, err)
	}
	defer s.Close()

	if err := s.ApplyDiff(ctx, store.Diff{
		UpsertDocs: []model.Document{{
			Path:        "id.md",
			ContentHash: "h1",
			Title:       "BigInt",
			Frontmatter: map[string]any{"snowflake": int64(9007199254740993)},
		}},
		Meta: model.Meta{VaultRoot: "/tmp/my vault #1"},
	}); err != nil {
		t.Fatalf("ApplyDiff failed: %v", err)
	}

	docs, _, _, meta, err := s.LoadAll(ctx)
	if err != nil {
		t.Fatalf("LoadAll failed: %v", err)
	}
	if meta.VaultRoot != "/tmp/my vault #1" {
		t.Fatalf("expected VaultRoot preserved, got %q", meta.VaultRoot)
	}
	if len(docs) != 1 {
		t.Fatalf("expected 1 doc, got %d", len(docs))
	}
	num, ok := docs[0].Frontmatter["snowflake"].(json.Number)
	if !ok {
		t.Fatalf("expected json.Number for snowflake, got %T (%#v)", docs[0].Frontmatter["snowflake"], docs[0].Frontmatter["snowflake"])
	}
	gotInt, err := num.Int64()
	if err != nil || gotInt != 9007199254740993 {
		t.Fatalf("expected exact int64 9007199254740993, got %v (err=%v)", gotInt, err)
	}

	// Verify :memory: also opens cleanly.
	memStore, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("Open(:memory:) failed: %v", err)
	}
	defer memStore.Close()
}

func assertFloat32BitsEqual(t *testing.T, got, want []float32) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("embedding length mismatch: got %d, want %d", len(got), len(want))
	}
	for i := range want {
		if math.Float32bits(got[i]) != math.Float32bits(want[i]) {
			t.Errorf("embedding[%d] bit mismatch: got %g (0x%08x), want %g (0x%08x)",
				i, got[i], math.Float32bits(got[i]), want[i], math.Float32bits(want[i]))
		}
	}
}
