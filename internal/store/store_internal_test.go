package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/hx652/vela/internal/model"
)

func TestDSNPragmasSurviveConnectionReopen(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "reconnect.db")
	s, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer s.Close()

	// Force database/sql to close the idle physical connection so the next query
	// opens a brand-new physical SQLite connection from the DSN.
	s.db.SetMaxIdleConns(0)

	var fk int
	if err := s.db.QueryRow(`PRAGMA foreign_keys;`).Scan(&fk); err != nil {
		t.Fatalf("query foreign_keys after reconnect: %v", err)
	}
	if fk != 1 {
		t.Fatalf("expected foreign_keys=1 on reopened connection, got %d", fk)
	}

	var busyTimeout int
	if err := s.db.QueryRow(`PRAGMA busy_timeout;`).Scan(&busyTimeout); err != nil {
		t.Fatalf("query busy_timeout after reconnect: %v", err)
	}
	if busyTimeout != 5000 {
		t.Fatalf("expected busy_timeout=5000 on reopened connection, got %d", busyTimeout)
	}

	var journalMode string
	if err := s.db.QueryRow(`PRAGMA journal_mode;`).Scan(&journalMode); err != nil {
		t.Fatalf("query journal_mode after reconnect: %v", err)
	}
	if journalMode != "wal" {
		t.Fatalf("expected journal_mode=wal on reopened connection, got %q", journalMode)
	}
}

func TestEnsureSchemaDoesNotResetOnLockError(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "locked.db")

	// Seed a valid v2 store with data.
	s, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	if err := s.ApplyDiff(ctx, Diff{
		UpsertDocs: []model.Document{{Path: "precious.md", ContentHash: "h1", Title: "Precious"}},
		Meta:       model.Meta{VaultRoot: "/srv/precious"},
	}); err != nil {
		t.Fatalf("ApplyDiff failed: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	// Hold an exclusive database lock on another connection so queries fail with SQLITE_BUSY.
	locker, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open locker: %v", err)
	}
	lockConn, err := locker.Conn(ctx)
	if err != nil {
		_ = locker.Close()
		t.Fatalf("locker conn: %v", err)
	}
	if _, err := lockConn.ExecContext(ctx, `PRAGMA locking_mode = EXCLUSIVE;`); err != nil {
		_ = lockConn.Close()
		_ = locker.Close()
		t.Fatalf("set locking_mode=EXCLUSIVE failed: %v", err)
	}
	if _, err := lockConn.ExecContext(ctx, `BEGIN EXCLUSIVE;`); err != nil {
		_ = lockConn.Close()
		_ = locker.Close()
		t.Fatalf("BEGIN EXCLUSIVE failed: %v", err)
	}
	if _, err := lockConn.ExecContext(ctx, `INSERT INTO meta (key, value) VALUES ('_lock_probe', '1');`); err != nil {
		_ = lockConn.Close()
		_ = locker.Close()
		t.Fatalf("lock write failed: %v", err)
	}

	// Open a test handle with a tiny busy_timeout so ensureSchema hits SQLITE_BUSY fast.
	probeDB, err := sql.Open("sqlite", "file:"+filepath.ToSlash(dbPath)+"?_pragma=busy_timeout(10)")
	if err != nil {
		_ = lockConn.Close()
		_ = locker.Close()
		t.Fatalf("open probeDB: %v", err)
	}
	defer probeDB.Close()

	if err := ensureSchema(probeDB); err == nil {
		_ = lockConn.Close()
		_ = locker.Close()
		t.Fatal("expected ensureSchema to return lock error while EXCLUSIVE lock is held")
	}

	// Release the lock and verify all existing data is completely intact.
	if _, err := lockConn.ExecContext(ctx, `ROLLBACK;`); err != nil {
		t.Fatalf("ROLLBACK failed: %v", err)
	}
	if err := lockConn.Close(); err != nil {
		t.Fatalf("close lockConn failed: %v", err)
	}
	if err := locker.Close(); err != nil {
		t.Fatalf("close locker failed: %v", err)
	}

	s2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("re-Open after lock release failed: %v", err)
	}
	defer s2.Close()

	docs, _, _, meta, err := s2.LoadAll(ctx)
	if err != nil {
		t.Fatalf("LoadAll after lock release failed: %v", err)
	}
	if len(docs) != 1 || docs[0].Path != "precious.md" {
		t.Fatalf("expected precious.md intact after lock error, got %+v", docs)
	}
	if meta.VaultRoot != "/srv/precious" {
		t.Fatalf("expected VaultRoot intact after lock error, got %q", meta.VaultRoot)
	}
}
