package store_test

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/hx652/vela/internal/retrieval"
	"github.com/hx652/vela/internal/store"
	_ "modernc.org/sqlite"
)

func TestOpenSpecialPathAndRootMismatch(t *testing.T) {
	base := t.TempDir()
	// Include spaces, '?', and '#' in parent dir and filename to verify url.URL DSN handling.
	dbPath := filepath.Join(base, "nested dir", "kb ?#1.db")
	rootPath := "/workspace/my-kb"

	st, err := store.Open(dbPath, rootPath)
	if err != nil {
		t.Fatalf("Open special path failed: %v", err)
	}

	ctx := context.Background()
	err = st.ApplySyncBatch(ctx, store.SyncBatch{
		Upserts: []store.UpsertDoc{
			{
				Document: retrieval.Document{
					Path:        "intro.md",
					Title:       "Intro",
					TotalLines:  10,
					ContentHash: "hash1",
				},
			},
		},
		LastSyncUnixNano:    1000,
		UpdateEmbedFP:       true,
		NewEmbedFingerprint: "model-v1",
	})
	if err != nil {
		t.Fatalf("ApplySyncBatch failed: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	// Re-open with mismatched root must fail with ErrRootMismatch and NOT wipe data.
	if _, err := store.Open(dbPath, "/workspace/other-kb"); !errors.Is(err, store.ErrRootMismatch) {
		t.Fatalf("Open with mismatched root = %v, want ErrRootMismatch", err)
	}

	// Re-open with original root succeeds and data is still intact.
	st2, err := store.Open(dbPath, rootPath)
	if err != nil {
		t.Fatalf("Re-open with original root failed: %v", err)
	}
	defer st2.Close()

	snap, err := st2.LoadSnapshotData(ctx)
	if err != nil {
		t.Fatalf("LoadSnapshotData failed: %v", err)
	}
	if snap.Meta.RootPath != rootPath || snap.Meta.SchemaVersion != store.CurrentSchemaVersion || snap.Meta.EmbedFingerprint != "model-v1" || snap.Meta.LastSyncUnixNano != 1000 {
		t.Fatalf("unexpected Meta: %+v", snap.Meta)
	}
	if len(snap.Documents) != 1 || snap.Documents[0].Path != "intro.md" {
		t.Fatalf("unexpected Documents: %+v", snap.Documents)
	}
}

func TestOpenInMemory(t *testing.T) {
	st, err := store.Open(":memory:", "/mem/kb")
	if err != nil {
		t.Fatalf("Open(:memory:) failed: %v", err)
	}
	defer st.Close()

	snap, err := st.LoadSnapshotData(context.Background())
	if err != nil {
		t.Fatalf("LoadSnapshotData failed: %v", err)
	}
	if snap.Meta.RootPath != "/mem/kb" || snap.Meta.SchemaVersion != store.CurrentSchemaVersion {
		t.Fatalf("unexpected Meta: %+v", snap.Meta)
	}
}

func TestApplySyncBatchUpsertTouchDeleteAndVectors(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "kb.db")
	st, err := store.Open(dbPath, "/kb")
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer st.Close()

	ctx := context.Background()
	vec1 := []float32{0.5, -0.25, 0.75, 0.0, float32(math.Sqrt(0.5))}

	// Batch 1: insert two docs, one with vector & dangling link, one with nil vector.
	err = st.ApplySyncBatch(ctx, store.SyncBatch{
		Upserts: []store.UpsertDoc{
			{
				Document: retrieval.Document{
					Path:            "a.md",
					Title:           "Doc A",
					Summary:         "Summary A",
					FrontmatterJSON: `{"tag":"go"}`,
					TotalLines:      20,
					MtimeUnixNano:   100,
					Size:            200,
					ContentHash:     "hashA",
				},
				Chunks: []retrieval.Chunk{
					{
						ID:           999, // must be ignored; SQLite assigns ID
						DocPath:      "a.md",
						Ordinal:      0,
						StartLine:    0,
						EndLine:      0,
						IsSummary:    true,
						Text:         "Summary A",
						IndexText:    "Summary A",
						Vector:       nil,
					},
					{
						ID:           888, // must be ignored
						DocPath:      "a.md",
						Ordinal:      1,
						StartLine:    1,
						EndLine:      10,
						HeadingChain: "Intro",
						IsSummary:    false,
						Text:         "Body A",
						IndexText:    "Intro\nBody A",
						Vector:       vec1,
					},
				},
				Outlinks: []retrieval.Link{
					{FromPath: "a.md", ToPath: "b.md", ContextLine: "link to b"},
					{FromPath: "a.md", ToPath: "future.md", ContextLine: "dangling link"},
				},
			},
			{
				Document: retrieval.Document{
					Path:          "b.md",
					Title:         "Doc B",
					TotalLines:    5,
					MtimeUnixNano: 110,
					Size:          50,
					ContentHash:   "hashB",
				},
				Chunks: []retrieval.Chunk{
					{
						DocPath:   "b.md",
						Ordinal:   0,
						StartLine: 1,
						EndLine:   5,
						Text:      "Body B",
						IndexText: "Body B",
					},
				},
			},
		},
		LastSyncUnixNano:    500,
		UpdateEmbedFP:       true,
		NewEmbedFingerprint: "fp-1",
	})
	if err != nil {
		t.Fatalf("Batch 1 failed: %v", err)
	}

	snap1, err := st.LoadSnapshotData(ctx)
	if err != nil {
		t.Fatalf("LoadSnapshotData failed: %v", err)
	}
	if len(snap1.Documents) != 2 || len(snap1.Chunks) != 3 || len(snap1.Links) != 2 {
		t.Fatalf("counts = (%d docs, %d chunks, %d links), want (2, 3, 2)", len(snap1.Documents), len(snap1.Chunks), len(snap1.Links))
	}
	for _, ch := range snap1.Chunks {
		if ch.ID <= 0 || ch.ID == 999 || ch.ID == 888 {
			t.Fatalf("expected SQLite-assigned chunk ID, got %d", ch.ID)
		}
		if ch.DocPath == "a.md" && ch.Ordinal == 1 {
			if !reflect.DeepEqual(ch.Vector, vec1) {
				t.Fatalf("vector round-trip mismatch: got %v, want %v", ch.Vector, vec1)
			}
		}
	}

	// Batch 2: Touch a.md (mtime/size only), no-op touch & delete on missing paths,
	// and do NOT update embed fingerprint.
	err = st.ApplySyncBatch(ctx, store.SyncBatch{
		Touches: []store.TouchDoc{
			{Path: "a.md", MtimeUnixNano: 999, Size: 205},
			{Path: "missing.md", MtimeUnixNano: 1, Size: 1},
		},
		Deletes:             []string{"also-missing.md"},
		LastSyncUnixNano:    600,
		UpdateEmbedFP:       false,
		NewEmbedFingerprint: "should-be-ignored",
	})
	if err != nil {
		t.Fatalf("Batch 2 failed: %v", err)
	}

	stats, err := st.ListDocumentStats(ctx)
	if err != nil {
		t.Fatalf("ListDocumentStats failed: %v", err)
	}
	if stats["a.md"].MtimeUnixNano != 999 || stats["a.md"].Size != 205 || stats["a.md"].ContentHash != "hashA" {
		t.Fatalf("Touch did not update mtime/size cleanly: %+v", stats["a.md"])
	}

	snap2, err := st.LoadSnapshotData(ctx)
	if err != nil {
		t.Fatalf("LoadSnapshotData failed: %v", err)
	}
	if snap2.Meta.EmbedFingerprint != "fp-1" || snap2.Meta.LastSyncUnixNano != 600 {
		t.Fatalf("Meta after UpdateEmbedFP=false: %+v", snap2.Meta)
	}
	// Touch must not have cascaded/deleted chunks or links of a.md.
	if len(snap2.Chunks) != 3 || len(snap2.Links) != 2 {
		t.Fatalf("Touch unexpectedly affected chunks/links: %d chunks, %d links", len(snap2.Chunks), len(snap2.Links))
	}

	// Batch 3: Upsert a.md (metadata+chunks update) and delete b.md.
	err = st.ApplySyncBatch(ctx, store.SyncBatch{
		Upserts: []store.UpsertDoc{
			{
				Document: retrieval.Document{
					Path:          "a.md",
					Title:         "Doc A Updated",
					TotalLines:    25,
					MtimeUnixNano: 1001,
					Size:          250,
					ContentHash:   "hashA2",
				},
				Chunks: []retrieval.Chunk{
					{DocPath: "a.md", Ordinal: 0, StartLine: 1, EndLine: 25, Text: "New Body A", IndexText: "New Body A"},
				},
				Outlinks: nil,
			},
		},
		Deletes:          []string{"b.md"},
		LastSyncUnixNano: 700,
	})
	if err != nil {
		t.Fatalf("Batch 3 failed: %v", err)
	}

	snap3, err := st.LoadSnapshotData(ctx)
	if err != nil {
		t.Fatalf("LoadSnapshotData failed: %v", err)
	}
	if len(snap3.Documents) != 1 || snap3.Documents[0].Title != "Doc A Updated" {
		t.Fatalf("unexpected Documents after Batch 3: %+v", snap3.Documents)
	}
	if len(snap3.Chunks) != 1 || snap3.Chunks[0].Text != "New Body A" {
		t.Fatalf("unexpected Chunks after Batch 3: %+v", snap3.Chunks)
	}
	if len(snap3.Links) != 0 {
		t.Fatalf("expected 0 links after Batch 3, got %+v", snap3.Links)
	}
}

func TestSchemaVersionMigrationAndCorruptionSafety(t *testing.T) {
	t.Run("mismatched schema version drops and recreates derived tables", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "migrate.db")
		st, err := store.Open(dbPath, "/kb")
		if err != nil {
			t.Fatalf("Open failed: %v", err)
		}
		err = st.ApplySyncBatch(context.Background(), store.SyncBatch{
			Upserts: []store.UpsertDoc{
				{
					Document: retrieval.Document{Path: "old.md", Title: "Old"},
					Chunks:   []retrieval.Chunk{{DocPath: "old.md", Ordinal: 0, StartLine: 1, EndLine: 2, Text: "old", IndexText: "old"}},
				},
			},
			LastSyncUnixNano: 123,
		})
		if err != nil {
			t.Fatalf("ApplySyncBatch failed: %v", err)
		}
		if err := st.Close(); err != nil {
			t.Fatalf("Close failed: %v", err)
		}

		// Simulate an older schema version directly in meta.
		rawDB, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatalf("sql.Open failed: %v", err)
		}
		if _, err := rawDB.Exec("UPDATE meta SET schema_version = ?", store.CurrentSchemaVersion+99); err != nil {
			rawDB.Close()
			t.Fatalf("UPDATE meta failed: %v", err)
		}
		rawDB.Close()

		// Re-opening must recreate derived tables cleanly and restore CurrentSchemaVersion.
		st2, err := store.Open(dbPath, "/kb")
		if err != nil {
			t.Fatalf("Open after schema version bump failed: %v", err)
		}
		defer st2.Close()

		snap, err := st2.LoadSnapshotData(context.Background())
		if err != nil {
			t.Fatalf("LoadSnapshotData failed: %v", err)
		}
		if snap.Meta.SchemaVersion != store.CurrentSchemaVersion || snap.Meta.RootPath != "/kb" {
			t.Fatalf("unexpected Meta after migration: %+v", snap.Meta)
		}
		if len(snap.Documents) != 0 || len(snap.Chunks) != 0 {
			t.Fatalf("expected derived tables to be recreated empty, got %d docs, %d chunks", len(snap.Documents), len(snap.Chunks))
		}
	})

	t.Run("corrupt file returns error without wiping data", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "corrupt.db")
		garbage := []byte("this is definitely not a sqlite database file")
		if err := os.WriteFile(dbPath, garbage, 0o644); err != nil {
			t.Fatalf("WriteFile failed: %v", err)
		}

		if _, err := store.Open(dbPath, "/kb"); err == nil {
			t.Fatalf("Open on corrupt file succeeded, want error")
		}
		after, err := os.ReadFile(dbPath)
		if err != nil {
			t.Fatalf("ReadFile failed: %v", err)
		}
		if !reflect.DeepEqual(after, garbage) {
			t.Fatalf("corrupt file was modified or wiped on Open error")
		}
	})
}

func TestCloseIdempotencyErrClosedAndRemoveFiles(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "close.db")
	st, err := store.Open(dbPath, "/kb")
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}

	if err := st.Close(); err != nil {
		t.Fatalf("first Close failed: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("second Close failed: %v", err)
	}

	ctx := context.Background()
	if _, err := st.LoadSnapshotData(ctx); !errors.Is(err, store.ErrClosed) {
		t.Fatalf("LoadSnapshotData after Close = %v, want ErrClosed", err)
	}
	if _, err := st.ListDocumentStats(ctx); !errors.Is(err, store.ErrClosed) {
		t.Fatalf("ListDocumentStats after Close = %v, want ErrClosed", err)
	}
	if err := st.ApplySyncBatch(ctx, store.SyncBatch{}); !errors.Is(err, store.ErrClosed) {
		t.Fatalf("ApplySyncBatch after Close = %v, want ErrClosed", err)
	}

	// Ensure sidecar files exist and are cleaned up by RemoveFiles.
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := os.WriteFile(dbPath+suffix, []byte("sidecar"), 0o644); err != nil {
			t.Fatalf("WriteFile %s failed: %v", suffix, err)
		}
	}
	if err := store.RemoveFiles(dbPath); err != nil {
		t.Fatalf("RemoveFiles failed: %v", err)
	}
	for _, path := range []string{dbPath, dbPath + "-wal", dbPath + "-shm"} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("expected %s to be removed, stat err = %v", path, err)
		}
	}

	// Calling RemoveFiles again when files are missing must succeed.
	if err := store.RemoveFiles(dbPath); err != nil {
		t.Fatalf("RemoveFiles on missing files failed: %v", err)
	}
}

func TestApplySyncBatchValidatesChildPaths(t *testing.T) {
	st, err := store.Open(":memory:", "/kb")
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer st.Close()

	ctx := context.Background()

	// Empty DocPath and FromPath default to parent Document.Path.
	err = st.ApplySyncBatch(ctx, store.SyncBatch{
		Upserts: []store.UpsertDoc{
			{
				Document: retrieval.Document{Path: "a.md", Title: "A"},
				Chunks: []retrieval.Chunk{
					{Ordinal: 0, StartLine: 1, EndLine: 2, Text: "body", IndexText: "body"},
				},
				Outlinks: []retrieval.Link{
					{ToPath: "b.md", ContextLine: "see b"},
				},
			},
		},
		LastSyncUnixNano: 100,
	})
	if err != nil {
		t.Fatalf("ApplySyncBatch with empty child paths failed: %v", err)
	}

	snap, err := st.LoadSnapshotData(ctx)
	if err != nil {
		t.Fatalf("LoadSnapshotData failed: %v", err)
	}
	if len(snap.Chunks) != 1 || snap.Chunks[0].DocPath != "a.md" {
		t.Fatalf("chunk DocPath = %+v, want a.md", snap.Chunks)
	}
	if len(snap.Links) != 1 || snap.Links[0].FromPath != "a.md" {
		t.Fatalf("link FromPath = %+v, want a.md", snap.Links)
	}

	// Mismatched Chunk.DocPath must fail without committing any changes.
	err = st.ApplySyncBatch(ctx, store.SyncBatch{
		Upserts: []store.UpsertDoc{
			{
				Document: retrieval.Document{Path: "b.md", Title: "B"},
				Chunks: []retrieval.Chunk{
					{DocPath: "a.md", Ordinal: 0, StartLine: 1, EndLine: 2, Text: "rogue", IndexText: "rogue"},
				},
			},
		},
		Deletes:          []string{"a.md"},
		LastSyncUnixNano: 200,
	})
	if err == nil {
		t.Fatalf("ApplySyncBatch with mismatched chunk DocPath succeeded, want error")
	}

	// Mismatched Link.FromPath must fail without committing any changes.
	err = st.ApplySyncBatch(ctx, store.SyncBatch{
		Upserts: []store.UpsertDoc{
			{
				Document: retrieval.Document{Path: "b.md", Title: "B"},
				Outlinks: []retrieval.Link{
					{FromPath: "a.md", ToPath: "c.md", ContextLine: "rogue"},
				},
			},
		},
		Deletes:          []string{"a.md"},
		LastSyncUnixNano: 300,
	})
	if err == nil {
		t.Fatalf("ApplySyncBatch with mismatched link FromPath succeeded, want error")
	}

	// Verify earlier state is untouched (a.md still present, b.md not inserted, LastSyncUnixNano still 100).
	snapAfter, err := st.LoadSnapshotData(ctx)
	if err != nil {
		t.Fatalf("LoadSnapshotData after rejected batches failed: %v", err)
	}
	if snapAfter.Meta.LastSyncUnixNano != 100 || len(snapAfter.Documents) != 1 || snapAfter.Documents[0].Path != "a.md" {
		t.Fatalf("rejected batches mutated store state: meta=%+v docs=%+v", snapAfter.Meta, snapAfter.Documents)
	}
}
