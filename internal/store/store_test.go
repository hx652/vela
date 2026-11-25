package store_test

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/hx652/vela/internal/model"
	"github.com/hx652/vela/internal/store"
	_ "modernc.org/sqlite"
)

func TestOpenFreshAndCreatesParentDir(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "nested", "dir", "vela.db")

	s, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("Open(%q) failed: %v", dbPath, err)
	}
	defer s.Close()

	if _, err := os.Stat(dbPath); err != nil {
		t.Fatalf("expected db file %q to exist: %v", dbPath, err)
	}

	ctx := context.Background()
	docCount, chunkCount, lastSyncAt, err := s.GetStats(ctx)
	if err != nil {
		t.Fatalf("GetStats failed: %v", err)
	}
	if docCount != 0 || chunkCount != 0 || lastSyncAt != "" {
		t.Fatalf("unexpected initial stats: got (%d, %d, %q), want (0, 0, \"\")", docCount, chunkCount, lastSyncAt)
	}

	hashes, err := s.GetDocumentHashes(ctx)
	if err != nil {
		t.Fatalf("GetDocumentHashes failed: %v", err)
	}
	if len(hashes) != 0 {
		t.Fatalf("expected empty hashes map, got %v", hashes)
	}

	hash, found, err := s.GetDocumentHash(ctx, "missing.md")
	if err != nil {
		t.Fatalf("GetDocumentHash failed: %v", err)
	}
	if found || hash != "" {
		t.Fatalf("expected (\"\", false), got (%q, %v)", hash, found)
	}
}

func TestOpenSchemaMismatch(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "vela.db")

	// Create a valid store first, then mutate schema_version externally.
	s, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("initial Open failed: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("raw sql.Open failed: %v", err)
	}
	if _, err := rawDB.Exec(`UPDATE meta SET value = '99' WHERE key = 'schema_version'`); err != nil {
		rawDB.Close()
		t.Fatalf("update schema_version failed: %v", err)
	}
	rawDB.Close()

	s2, err := store.Open(dbPath)
	if err == nil {
		s2.Close()
		t.Fatal("expected Open to fail on schema mismatch, got nil")
	}
	if !errors.Is(err, store.ErrSchemaMismatch) {
		t.Fatalf("expected ErrSchemaMismatch, got: %v", err)
	}
}

func TestOpenSchemaMismatchCheckedBeforeDDL(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "future.db")

	// Simulate a future database that only has meta(schema_version='2') and no v1 tables.
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("raw sql.Open failed: %v", err)
	}
	if _, err := rawDB.Exec(`
		CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);
		INSERT INTO meta (key, value) VALUES ('schema_version', '2');
	`); err != nil {
		rawDB.Close()
		t.Fatalf("seed future meta table failed: %v", err)
	}
	rawDB.Close()

	s, err := store.Open(dbPath)
	if err == nil {
		s.Close()
		t.Fatal("expected Open to fail with ErrSchemaMismatch, got nil")
	}
	if !errors.Is(err, store.ErrSchemaMismatch) {
		t.Fatalf("expected ErrSchemaMismatch, got: %v", err)
	}

	// Verify Open did NOT execute v1 DDL before rejecting the mismatched schema.
	checkDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("reopen raw sql.Open failed: %v", err)
	}
	defer checkDB.Close()

	rows, err := checkDB.Query(`SELECT name FROM sqlite_master WHERE type='table' ORDER BY name`)
	if err != nil {
		t.Fatalf("query sqlite_master failed: %v", err)
	}
	defer rows.Close()

	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan table name: %v", err)
		}
		tables = append(tables, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate table names: %v", err)
	}
	if !reflect.DeepEqual(tables, []string{"meta"}) {
		t.Fatalf("expected only [meta] table (no v1 DDL run), got %v", tables)
	}
}

func TestApplySyncIncrementalAndCascade(t *testing.T) {
	s, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("Open(:memory:) failed: %v", err)
	}
	defer s.Close()

	ctx := context.Background()
	t1 := time.Date(2026, 5, 1, 10, 0, 0, 123456789, time.FixedZone("UTC+8", 8*3600))

	b1 := model.DocumentBundle{
		Document: model.Document{
			Path:        "notes/a.md",
			ContentHash: "hash-a-1",
			Title:       "Doc A",
			Summary:     "Summary A",
			Created:     "2026-01-01",
			Updated:     "2026-01-02",
		},
		Chunks: []model.Chunk{
			{ChunkIndex: 0, HeadingPath: "summary", StartLine: 1, EndLine: 3, Content: "Summary A", ContentHash: "ch-a-0"},
			{ChunkIndex: 1, HeadingPath: "Intro", StartLine: 5, EndLine: 10, Content: "Body A", ContentHash: "ch-a-1"},
		},
		Links: []model.Link{
			{FromPath: "notes/a.md", ToPath: "notes/b.md"},
			{FromPath: "notes/a.md", ToPath: "missing/dangling.md"},
		},
	}
	b2 := model.DocumentBundle{
		Document: model.Document{
			Path:        "notes/b.md",
			ContentHash: "hash-b-1",
			Title:       "Doc B",
		},
		Chunks: []model.Chunk{
			{ChunkIndex: 0, HeadingPath: "Main", StartLine: 1, EndLine: 4, Content: "Body B", ContentHash: "ch-b-0"},
		},
		Links: []model.Link{
			{FromPath: "notes/b.md", ToPath: "notes/a.md"},
		},
	}

	if err := s.ApplySync(ctx, []model.DocumentBundle{b1, b2}, nil, t1); err != nil {
		t.Fatalf("initial ApplySync failed: %v", err)
	}

	// Verify hashes and stats after initial sync.
	hashes, err := s.GetDocumentHashes(ctx)
	if err != nil {
		t.Fatalf("GetDocumentHashes failed: %v", err)
	}
	wantHashes := map[string]string{"notes/a.md": "hash-a-1", "notes/b.md": "hash-b-1"}
	if !reflect.DeepEqual(hashes, wantHashes) {
		t.Fatalf("hashes = %v, want %v", hashes, wantHashes)
	}

	h, found, err := s.GetDocumentHash(ctx, "notes/a.md")
	if err != nil || !found || h != "hash-a-1" {
		t.Fatalf("GetDocumentHash(notes/a.md) = (%q, %v, %v), want (\"hash-a-1\", true, nil)", h, found, err)
	}

	docCount, chunkCount, lastSyncAt, err := s.GetStats(ctx)
	if err != nil {
		t.Fatalf("GetStats failed: %v", err)
	}
	if docCount != 2 || chunkCount != 3 || lastSyncAt != t1.UTC().Format(time.RFC3339) {
		t.Fatalf("stats = (%d, %d, %q), want (2, 3, %q)", docCount, chunkCount, lastSyncAt, t1.UTC().Format(time.RFC3339))
	}

	// Incremental sync: update notes/a.md (fewer chunks, different links) and delete notes/b.md.
	t2 := t1.Add(5 * time.Minute)
	b1Updated := model.DocumentBundle{
		Document: model.Document{
			Path:        "notes/a.md",
			ContentHash: "hash-a-2",
			Title:       "Doc A v2",
			Summary:     "Updated summary",
		},
		Chunks: []model.Chunk{
			{ChunkIndex: 0, HeadingPath: "Updated", StartLine: 1, EndLine: 6, Content: "New Body A", ContentHash: "ch-a-new"},
		},
		Links: []model.Link{
			{FromPath: "notes/a.md", ToPath: "other/c.md"},
		},
	}

	if err := s.ApplySync(ctx, []model.DocumentBundle{b1Updated}, []string{"notes/b.md"}, t2); err != nil {
		t.Fatalf("incremental ApplySync failed: %v", err)
	}

	hashes, err = s.GetDocumentHashes(ctx)
	if err != nil {
		t.Fatalf("GetDocumentHashes after update failed: %v", err)
	}
	if !reflect.DeepEqual(hashes, map[string]string{"notes/a.md": "hash-a-2"}) {
		t.Fatalf("hashes after update = %v", hashes)
	}

	docCount, chunkCount, lastSyncAt, err = s.GetStats(ctx)
	if err != nil {
		t.Fatalf("GetStats after update failed: %v", err)
	}
	if docCount != 1 || chunkCount != 1 || lastSyncAt != t2.UTC().Format(time.RFC3339) {
		t.Fatalf("stats after update = (%d, %d, %q), want (1, 1, %q)", docCount, chunkCount, lastSyncAt, t2.UTC().Format(time.RFC3339))
	}

	chunks, titles, err := s.LoadAllChunksAndTitles(ctx)
	if err != nil {
		t.Fatalf("LoadAllChunksAndTitles failed: %v", err)
	}
	if !reflect.DeepEqual(titles, map[string]string{"notes/a.md": "Doc A v2"}) {
		t.Fatalf("titles = %v", titles)
	}
	if len(chunks) != 1 || chunks[0].Content != "New Body A" || chunks[0].DocPath != "notes/a.md" {
		t.Fatalf("unexpected chunks after update/cascade: %+v", chunks)
	}

	// Verify deleted b.md links were cascaded and a.md links were replaced.
	items, err := s.ListDocuments(ctx, "")
	if err != nil {
		t.Fatalf("ListDocuments failed: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("expected 1 doc, got %d", len(items))
	}
	if !reflect.DeepEqual(items[0].OutLinks, []string{"other/c.md"}) {
		t.Fatalf("OutLinks = %v, want [other/c.md]", items[0].OutLinks)
	}
	if len(items[0].InLinks) != 0 {
		t.Fatalf("expected no InLinks after b.md cascade delete, got %v", items[0].InLinks)
	}
}

func TestLoadAllChunksAndTitlesOrdering(t *testing.T) {
	s, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer s.Close()

	ctx := context.Background()
	bundles := []model.DocumentBundle{
		{
			Document: model.Document{Path: "z.md", ContentHash: "hz", Title: "Zed"},
			Chunks: []model.Chunk{
				{ChunkIndex: 1, HeadingPath: "Second", StartLine: 5, EndLine: 8, Content: "z1", ContentHash: "cz1"},
				{ChunkIndex: 0, HeadingPath: "First", StartLine: 1, EndLine: 4, Content: "z0", ContentHash: "cz0"},
			},
		},
		{
			Document: model.Document{Path: "a.md", ContentHash: "ha", Title: "Alpha"},
			Chunks: []model.Chunk{
				{ChunkIndex: 0, HeadingPath: "Top", StartLine: 1, EndLine: 2, Content: "a0", ContentHash: "ca0"},
			},
		},
	}

	if err := s.ApplySync(ctx, bundles, nil, time.Now()); err != nil {
		t.Fatalf("ApplySync failed: %v", err)
	}

	chunks, titles, err := s.LoadAllChunksAndTitles(ctx)
	if err != nil {
		t.Fatalf("LoadAllChunksAndTitles failed: %v", err)
	}
	wantTitles := map[string]string{"a.md": "Alpha", "z.md": "Zed"}
	if !reflect.DeepEqual(titles, wantTitles) {
		t.Fatalf("titles = %v, want %v", titles, wantTitles)
	}
	if len(chunks) != 3 {
		t.Fatalf("len(chunks) = %d, want 3", len(chunks))
	}
	gotOrder := []string{
		chunks[0].DocPath + ":" + chunks[0].Content,
		chunks[1].DocPath + ":" + chunks[1].Content,
		chunks[2].DocPath + ":" + chunks[2].Content,
	}
	wantOrder := []string{"a.md:a0", "z.md:z0", "z.md:z1"}
	if !reflect.DeepEqual(gotOrder, wantOrder) {
		t.Fatalf("chunk order = %v, want %v", gotOrder, wantOrder)
	}
	for i, ch := range chunks {
		if ch.ID <= 0 {
			t.Fatalf("chunk %d has non-positive ID %d", i, ch.ID)
		}
	}
}

func TestListDocumentsFilteringAndLinks(t *testing.T) {
	s, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer s.Close()

	ctx := context.Background()
	bundles := []model.DocumentBundle{
		{
			Document: model.Document{Path: "README.md", ContentHash: "h1", Title: "Root"},
			Links: []model.Link{
				{FromPath: "README.md", ToPath: "notes/go/intro.md"},
				{FromPath: "README.md", ToPath: "notes/go/arch.md"},
				{FromPath: "README.md", ToPath: "does-not-exist.md"},
			},
		},
		{
			Document: model.Document{Path: "notes/go/intro.md", ContentHash: "h2", Title: "Go Intro"},
			Links: []model.Link{
				{FromPath: "notes/go/intro.md", ToPath: "notes/go/arch.md"},
				{FromPath: "notes/go/intro.md", ToPath: "missing.md"},
			},
		},
		{
			Document: model.Document{Path: "notes/go/arch.md", ContentHash: "h3", Title: "Go Arch"},
			Links: []model.Link{
				{FromPath: "notes/go/arch.md", ToPath: "notes/go/intro.md"},
			},
		},
		{
			Document: model.Document{Path: "notes/golang.md", ContentHash: "h4", Title: "Golang Trap"},
		},
		{
			Document: model.Document{Path: "special/a_b%c/doc.md", ContentHash: "h5", Title: "Special"},
		},
		{
			Document: model.Document{Path: "special/axbXc/doc.md", ContentHash: "h6", Title: "Wildcard Trap"},
		},
	}

	if err := s.ApplySync(ctx, bundles, nil, time.Now()); err != nil {
		t.Fatalf("ApplySync failed: %v", err)
	}

	// Empty filter returns all sorted by path with sorted OutLinks/InLinks.
	all, err := s.ListDocuments(ctx, "")
	if err != nil {
		t.Fatalf("ListDocuments(\"\") failed: %v", err)
	}
	if len(all) != 6 {
		t.Fatalf("len(all) = %d, want 6", len(all))
	}
	if all[0].Path != "README.md" {
		t.Fatalf("first item = %q, want README.md", all[0].Path)
	}
	wantReadmeOut := []string{"does-not-exist.md", "notes/go/arch.md", "notes/go/intro.md"}
	if !reflect.DeepEqual(all[0].OutLinks, wantReadmeOut) {
		t.Fatalf("README OutLinks = %v, want %v", all[0].OutLinks, wantReadmeOut)
	}

	// Directory prefix filter trims slashes and does not match sibling prefix ("notes/golang.md").
	goDocs, err := s.ListDocuments(ctx, "/notes/go/")
	if err != nil {
		t.Fatalf("ListDocuments(/notes/go/) failed: %v", err)
	}
	if len(goDocs) != 2 {
		t.Fatalf("len(goDocs) = %d, want 2: %+v", len(goDocs), goDocs)
	}
	if goDocs[0].Path != "notes/go/arch.md" || goDocs[1].Path != "notes/go/intro.md" {
		t.Fatalf("unexpected goDocs paths: %+v", goDocs)
	}
	// InLinks include links from documents outside the filter (README.md).
	wantArchIn := []string{"README.md", "notes/go/intro.md"}
	if !reflect.DeepEqual(goDocs[0].InLinks, wantArchIn) {
		t.Fatalf("arch.md InLinks = %v, want %v", goDocs[0].InLinks, wantArchIn)
	}
	wantIntroOut := []string{"missing.md", "notes/go/arch.md"}
	if !reflect.DeepEqual(goDocs[1].OutLinks, wantIntroOut) {
		t.Fatalf("intro.md OutLinks = %v, want %v", goDocs[1].OutLinks, wantIntroOut)
	}

	// Exact file filter.
	exact, err := s.ListDocuments(ctx, "notes/golang.md")
	if err != nil {
		t.Fatalf("ListDocuments(exact) failed: %v", err)
	}
	if len(exact) != 1 || exact[0].Path != "notes/golang.md" {
		t.Fatalf("exact filter returned %+v", exact)
	}

	// LIKE wildcards (% and _) in filter must be escaped literally.
	special, err := s.ListDocuments(ctx, "special/a_b%c")
	if err != nil {
		t.Fatalf("ListDocuments(special) failed: %v", err)
	}
	if len(special) != 1 || special[0].Path != "special/a_b%c/doc.md" {
		t.Fatalf("special filter returned %+v, want only special/a_b%%c/doc.md", special)
	}

	// "/" trims to empty and returns all documents.
	slashAll, err := s.ListDocuments(ctx, "///")
	if err != nil {
		t.Fatalf("ListDocuments(///) failed: %v", err)
	}
	if len(slashAll) != 6 {
		t.Fatalf("len(slashAll) = %d, want 6", len(slashAll))
	}
}

func TestReopenPersistenceAndTimestamps(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "vela.db")
	ctx := context.Background()
	syncTime := time.Date(2026, 5, 1, 12, 30, 45, 987654321, time.FixedZone("UTC+8", 8*3600))

	s1, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("first Open failed: %v", err)
	}
	err = s1.ApplySync(ctx, []model.DocumentBundle{
		{
			Document: model.Document{
				Path:        "doc.md",
				ContentHash: "hash1",
				Title:       "Doc",
			},
			Chunks: []model.Chunk{
				{ChunkIndex: 0, HeadingPath: "H1", StartLine: 1, EndLine: 2, Content: "hello", ContentHash: "ch1"},
			},
		},
	}, nil, syncTime)
	if err != nil {
		s1.Close()
		t.Fatalf("ApplySync failed: %v", err)
	}
	if err := s1.Close(); err != nil {
		t.Fatalf("first Close failed: %v", err)
	}

	// Reopen existing database and verify persisted state and schema_version check passes.
	s2, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("reopen failed: %v", err)
	}
	defer s2.Close()

	docCount, chunkCount, lastSyncAt, err := s2.GetStats(ctx)
	if err != nil {
		t.Fatalf("GetStats failed: %v", err)
	}
	if docCount != 1 || chunkCount != 1 || lastSyncAt != syncTime.UTC().Format(time.RFC3339) {
		t.Fatalf("reopened stats = (%d, %d, %q), want (1, 1, %q)", docCount, chunkCount, lastSyncAt, syncTime.UTC().Format(time.RFC3339))
	}

	// Verify documents.synced_at is stored as RFC3339Nano UTC and WAL mode is enabled.
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("raw sql.Open failed: %v", err)
	}
	defer rawDB.Close()

	var storedSyncedAt string
	if err := rawDB.QueryRow(`SELECT synced_at FROM documents WHERE path = 'doc.md'`).Scan(&storedSyncedAt); err != nil {
		t.Fatalf("query synced_at failed: %v", err)
	}
	wantNano := syncTime.UTC().Format(time.RFC3339Nano)
	if storedSyncedAt != wantNano {
		t.Fatalf("stored synced_at = %q, want %q", storedSyncedAt, wantNano)
	}

	var journalMode string
	if err := rawDB.QueryRow(`PRAGMA journal_mode;`).Scan(&journalMode); err != nil {
		t.Fatalf("query journal_mode failed: %v", err)
	}
	if journalMode != "wal" {
		t.Fatalf("journal_mode = %q, want \"wal\"", journalMode)
	}
}

