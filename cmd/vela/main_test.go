package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hx652/vela/internal/model"
)

func TestRunVersion(t *testing.T) {
	var buf bytes.Buffer
	if err := run([]string{"version"}, &buf); err != nil {
		t.Fatalf("run(version) returned unexpected error: %v", err)
	}
	got := strings.TrimSpace(buf.String())
	if !strings.HasPrefix(got, "vela ") {
		t.Fatalf("expected output starting with %q, got %q", "vela ", got)
	}
}

func TestRunUsageAndServeValidation(t *testing.T) {
	t.Run("help prints usage without error", func(t *testing.T) {
		var buf bytes.Buffer
		if err := runWithContext(context.Background(), []string{"help"}, &buf); err != nil {
			t.Fatalf("help returned error: %v", err)
		}
		if !strings.Contains(buf.String(), "Usage: vela") {
			t.Fatalf("expected usage output, got %q", buf.String())
		}
	})

	t.Run("missing subcommand returns error and prints usage", func(t *testing.T) {
		var buf bytes.Buffer
		if err := runWithContext(context.Background(), nil, &buf); err == nil {
			t.Fatal("expected error for missing subcommand")
		}
		if !strings.Contains(buf.String(), "Usage: vela") {
			t.Fatalf("expected usage output, got %q", buf.String())
		}
	})

	t.Run("unknown subcommand returns error and prints usage", func(t *testing.T) {
		var buf bytes.Buffer
		if err := runWithContext(context.Background(), []string{"nope"}, &buf); err == nil {
			t.Fatal("expected error for unknown subcommand")
		}
		if !strings.Contains(buf.String(), "Usage: vela") {
			t.Fatalf("expected usage output, got %q", buf.String())
		}
	})

	t.Run("serve requires root and db", func(t *testing.T) {
		t.Setenv("VELA_ROOT", "")
		t.Setenv("VELA_DB", "")

		var buf bytes.Buffer
		if err := runWithContext(context.Background(), []string{"serve"}, &buf); err == nil || !strings.Contains(err.Error(), "--root") {
			t.Fatalf("expected --root required error, got %v", err)
		}
		if err := runWithContext(context.Background(), []string{"serve", "--root", t.TempDir()}, &buf); err == nil || !strings.Contains(err.Error(), "--db") {
			t.Fatalf("expected --db required error, got %v", err)
		}
		if err := runWithContext(context.Background(), []string{"serve", "--root", t.TempDir(), "--db", filepath.Join(t.TempDir(), "a.db"), "extra"}, &buf); err == nil {
			t.Fatal("expected error for positional args on serve")
		}
	})
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestServeAndClientCLIEndToEnd(t *testing.T) {
	kbDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(kbDir, "intro.md"), []byte("# Vela Intro\n\nLocal markdown search with aurora."), 0o644); err != nil {
		t.Fatalf("write intro.md: %v", err)
	}
	dbPath := filepath.Join(t.TempDir(), "vela.db")

	t.Setenv("VELA_ROOT", kbDir)
	t.Setenv("VELA_DB", dbPath)
	t.Setenv("VELA_LISTEN", "127.0.0.1:0")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var serveOut syncBuffer
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- runWithContext(ctx, []string{"serve"}, &serveOut)
	}()

	var serverURL string
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		out := serveOut.String()
		if idx := strings.Index(out, "http://"); idx >= 0 {
			serverURL = strings.TrimSpace(out[idx:])
			break
		}
		select {
		case err := <-serveDone:
			t.Fatalf("serve exited early: %v (output=%q)", err, out)
		case <-time.After(10 * time.Millisecond):
		}
	}
	if serverURL == "" {
		t.Fatalf("timed out waiting for serve startup line; output=%q", serveOut.String())
	}

	// Delegate client subcommands using VELA_ADDR fallback.
	t.Setenv("VELA_ADDR", serverURL)

	var out bytes.Buffer
	if err := runWithContext(ctx, []string{"status"}, &out); err != nil {
		t.Fatalf("status cmd: %v", err)
	}
	var st model.StatusResponse
	if err := json.Unmarshal(out.Bytes(), &st); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if !st.Pending.Stale || st.Pending.Added != 1 {
		t.Fatalf("expected Added=1 Stale=true before sync, got %+v", st.Pending)
	}

	out.Reset()
	if err := runWithContext(ctx, []string{"sync"}, &out); err != nil {
		t.Fatalf("sync cmd: %v", err)
	}
	var syncRes model.SyncResult
	if err := json.Unmarshal(out.Bytes(), &syncRes); err != nil {
		t.Fatalf("decode sync: %v", err)
	}
	if syncRes.Added != 1 {
		t.Fatalf("expected Added=1, got %+v", syncRes)
	}

	out.Reset()
	if err := runWithContext(ctx, []string{"list"}, &out); err != nil {
		t.Fatalf("list cmd: %v", err)
	}
	var listRes model.ListResponse
	if err := json.Unmarshal(out.Bytes(), &listRes); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(listRes.Items) != 1 || listRes.Items[0].Path != "intro.md" {
		t.Fatalf("unexpected list items: %+v", listRes.Items)
	}

	out.Reset()
	if err := runWithContext(ctx, []string{"search", "aurora"}, &out); err != nil {
		t.Fatalf("search cmd: %v", err)
	}
	var searchRes model.SearchResponse
	if err := json.Unmarshal(out.Bytes(), &searchRes); err != nil {
		t.Fatalf("decode search: %v", err)
	}
	if len(searchRes.Hits) != 1 || searchRes.Hits[0].Path != "intro.md" {
		t.Fatalf("unexpected search hits: %+v", searchRes.Hits)
	}

	out.Reset()
	if err := runWithContext(ctx, []string{"get", "--start", "1", "--end", "3", "intro.md"}, &out); err != nil {
		t.Fatalf("get cmd: %v", err)
	}
	var getRes model.GetResult
	if err := json.Unmarshal(out.Bytes(), &getRes); err != nil {
		t.Fatalf("decode get: %v", err)
	}
	if getRes.Stale || !strings.Contains(getRes.Content, "Vela Intro") {
		t.Fatalf("unexpected get result: %+v", getRes)
	}

	cancel()
	if err := <-serveDone; err != nil {
		t.Fatalf("expected graceful shutdown nil error, got %v", err)
	}
}

func TestRunWithContextPropagatesCancellationToClient(t *testing.T) {
	started := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
	}))
	defer srv.Close()

	t.Setenv("VELA_ADDR", srv.URL)

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		var out bytes.Buffer
		errCh <- runWithContext(ctx, []string{"status"}, &out)
	}()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("timed out waiting for client request to reach server")
	}

	cancel()
	err := <-errCh
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}
