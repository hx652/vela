package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hx652/vela/internal/model"
	"github.com/hx652/vela/internal/server"
)

func TestParseServeFlags_Validation(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{
			name:    "missing root",
			args:    []string{"--db", "/tmp/vela.db"},
			wantErr: "--root is required",
		},
		{
			name:    "missing db",
			args:    []string{"--root", "/tmp/kb"},
			wantErr: "--db is required",
		},
		{
			name:    "unexpected positional arg",
			args:    []string{"--root", "/tmp/kb", "--db", "/tmp/vela.db", "extra"},
			wantErr: "unexpected arguments",
		},
		{
			name:    "embed url without model",
			args:    []string{"--root", "/tmp/kb", "--db", "/tmp/vela.db", "--embed-url", "http://localhost:8000"},
			wantErr: "both --embed-url and --embed-model are required",
		},
		{
			name:    "embed model without url",
			args:    []string{"--root", "/tmp/kb", "--db", "/tmp/vela.db", "--embed-model", "bge-m3"},
			wantErr: "both --embed-url and --embed-model are required",
		},
		{
			name:    "embed api key alone triggers fail-fast",
			args:    []string{"--root", "/tmp/kb", "--db", "/tmp/vela.db", "--embed-api-key", "secret"},
			wantErr: "both --embed-url and --embed-model are required",
		},
		{
			name:    "embed batch size alone triggers fail-fast",
			args:    []string{"--root", "/tmp/kb", "--db", "/tmp/vela.db", "--embed-batch-size", "16"},
			wantErr: "both --embed-url and --embed-model are required",
		},
		{
			name:    "embed batch size non-positive",
			args:    []string{"--root", "/tmp/kb", "--db", "/tmp/vela.db", "--embed-url", "http://localhost:8000", "--embed-model", "m", "--embed-batch-size", "0"},
			wantErr: "--embed-batch-size must be positive",
		},
		{
			name:    "rerank url without model",
			args:    []string{"--root", "/tmp/kb", "--db", "/tmp/vela.db", "--rerank-url", "http://localhost:8001"},
			wantErr: "both --rerank-url and --rerank-model are required",
		},
		{
			name:    "rerank model without url",
			args:    []string{"--root", "/tmp/kb", "--db", "/tmp/vela.db", "--rerank-model", "bge-reranker"},
			wantErr: "both --rerank-url and --rerank-model are required",
		},
		{
			name:    "rerank score mode alone triggers fail-fast",
			args:    []string{"--root", "/tmp/kb", "--db", "/tmp/vela.db", "--rerank-score-mode", "raw"},
			wantErr: "both --rerank-url and --rerank-model are required",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseServeFlags(tc.args, io.Discard)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantErr)
			}
		})
	}
}

func TestParseServeFlags_Valid(t *testing.T) {
	cfg, err := parseServeFlags([]string{
		"--root", "/tmp/kb",
		"--db", "/tmp/vela.db",
	}, io.Discard)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Listen != "127.0.0.1:8182" {
		t.Fatalf("Listen = %q, want 127.0.0.1:8182", cfg.Listen)
	}
	if cfg.NoStartupSync {
		t.Fatal("NoStartupSync = true, want false")
	}
	if cfg.EmbedEnabled || cfg.RerankEnabled {
		t.Fatalf("expected embed/rerank disabled by default, got embed=%v rerank=%v", cfg.EmbedEnabled, cfg.RerankEnabled)
	}

	cfgFull, err := parseServeFlags([]string{
		"--root", "/tmp/kb",
		"--db", "/tmp/vela.db",
		"--listen", "127.0.0.1:9090",
		"--no-startup-sync",
		"--embed-url", "http://127.0.0.1:8000",
		"--embed-model", "bge-m3",
		"--embed-api-key", "ekey",
		"--embed-query-prefix", "q: ",
		"--embed-doc-prefix", "d: ",
		"--embed-batch-size", "16",
		"--embed-fingerprint", "fp-1",
		"--rerank-url", "http://127.0.0.1:8001",
		"--rerank-model", "bge-reranker",
		"--rerank-api-key", "rkey",
		"--rerank-score-mode", "raw",
	}, io.Discard)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !cfgFull.NoStartupSync || cfgFull.Listen != "127.0.0.1:9090" {
		t.Fatalf("unexpected basic config: %+v", cfgFull)
	}
	if !cfgFull.EmbedEnabled || cfgFull.Embed.BatchSize != 16 || cfgFull.Embed.Fingerprint != "fp-1" {
		t.Fatalf("unexpected embed config: %+v", cfgFull.Embed)
	}
	if !cfgFull.RerankEnabled || cfgFull.Rerank.ScoreMode != "raw" || cfgFull.Rerank.APIKey != "rkey" {
		t.Fatalf("unexpected rerank config: %+v", cfgFull.Rerank)
	}
}

func TestRunServe_GracefulShutdown(t *testing.T) {
	dir := t.TempDir()
	kbDir := filepath.Join(dir, "kb")
	if err := os.MkdirAll(kbDir, 0o755); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(dir, "vela.db")

	ctx, cancel := context.WithCancel(context.Background())
	var stderr bytes.Buffer
	errCh := make(chan error, 1)
	go func() {
		errCh <- run(ctx, []string{
			"serve",
			"--root", kbDir,
			"--db", dbPath,
			"--listen", "127.0.0.1:0",
			"--no-startup-sync",
		}, io.Discard, &stderr)
	}()

	time.Sleep(100 * time.Millisecond)
	cancel()

	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("serve returned error on shutdown: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for serve shutdown")
	}

	if !strings.Contains(stderr.String(), "vela serving") {
		t.Fatalf("expected startup log on stderr, got %q", stderr.String())
	}
}

type fakeService struct {
	lastListReq   model.ListRequest
	lastSearchReq model.SearchRequest
	lastGetReq    model.GetRequest
	failSearch    bool
}

func (f *fakeService) List(_ context.Context, req model.ListRequest) (model.ListResult, error) {
	f.lastListReq = req
	return model.ListResult{
		Root:  "/kb",
		Count: 1,
		Items: []model.ListItem{{Path: "notes/a.md", Title: "Alpha", Summary: "Short summary"}},
	}, nil
}

func (f *fakeService) Search(_ context.Context, req model.SearchRequest) (model.SearchResult, error) {
	f.lastSearchReq = req
	if f.failSearch {
		return model.SearchResult{}, errors.New("embedder unavailable")
	}
	return model.SearchResult{
		Hits: []model.SearchHit{{
			Path:         "notes/a.md",
			Title:        "Alpha",
			HeadingChain: "Overview",
			StartLine:    1,
			EndLine:      5,
			Snippet:      "hello world",
			Score:        0.9123,
			MatchedBy:    []string{"bm25", "vector"},
		}},
		Capabilities: model.Capabilities{BM25: true, Embedding: true, EmbedModel: "m1"},
	}, nil
}

func (f *fakeService) Get(_ context.Context, req model.GetRequest) (model.GetResult, error) {
	f.lastGetReq = req
	return model.GetResult{
		Path:       req.Path,
		Title:      "Alpha",
		Content:    "line 2\nline 3",
		TotalLines: 10,
		StartLine:  2,
		EndLine:    3,
		Inlinks:    []model.GetLink{{Path: "index.md", ContextLines: []string{"See [Alpha](notes/a.md)"}}},
	}, nil
}

func (f *fakeService) Status(_ context.Context) (model.StatusResult, error) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	return model.StatusResult{
		Root:            "/kb",
		DocCount:        2,
		ChunkCount:      5,
		LinkCount:       1,
		LastSyncAt:      &now,
		Capabilities:    model.Capabilities{BM25: true},
		PendingModified: 1,
	}, nil
}

func (f *fakeService) Sync(_ context.Context) (model.SyncResult, error) {
	return model.SyncResult{
		Added:          2,
		ChunksTotal:    5,
		ChunksEmbedded: 5,
		DurationMs:     12,
	}, nil
}

func TestCLISubcommands_HTTPAndJSON(t *testing.T) {
	svc := &fakeService{}
	ts := httptest.NewServer(server.NewHandler(svc))
	defer ts.Close()

	ctx := context.Background()

	// sync --json
	var out bytes.Buffer
	if err := run(ctx, []string{"sync", "--addr", ts.URL, "--json"}, &out, io.Discard); err != nil {
		t.Fatalf("sync --json failed: %v", err)
	}
	var syncRes model.SyncResult
	if err := json.Unmarshal(out.Bytes(), &syncRes); err != nil || syncRes.Added != 2 {
		t.Fatalf("unexpected sync json %q (err=%v)", out.String(), err)
	}

	// status human-readable using VELA_ADDR env var
	t.Setenv("VELA_ADDR", ts.URL)
	out.Reset()
	if err := run(ctx, []string{"status"}, &out, io.Discard); err != nil {
		t.Fatalf("status failed: %v", err)
	}
	if !strings.Contains(out.String(), "2 docs, 5 chunks, 1 links") || !strings.Contains(out.String(), "~1 modified") {
		t.Fatalf("unexpected status output:\n%s", out.String())
	}

	// list with --path
	out.Reset()
	if err := run(ctx, []string{"list", "--path", "notes"}, &out, io.Discard); err != nil {
		t.Fatalf("list failed: %v", err)
	}
	if svc.lastListReq.Path != "notes" {
		t.Fatalf("list path = %q, want notes", svc.lastListReq.Path)
	}
	if !strings.Contains(out.String(), "notes/a.md") {
		t.Fatalf("unexpected list output:\n%s", out.String())
	}

	// search with repeated --keyword and --limit
	out.Reset()
	if err := run(ctx, []string{"search", "--limit", "5", "--keyword", "alpha", "--keyword", "beta", "what", "is", "alpha?"}, &out, io.Discard); err != nil {
		t.Fatalf("search failed: %v", err)
	}
	if svc.lastSearchReq.Question != "what is alpha?" || svc.lastSearchReq.Limit != 5 || len(svc.lastSearchReq.Keywords) != 2 {
		t.Fatalf("unexpected search req: %+v", svc.lastSearchReq)
	}
	if !strings.Contains(out.String(), "notes/a.md:1-5") || !strings.Contains(out.String(), "bm25+vector") {
		t.Fatalf("unexpected search output:\n%s", out.String())
	}

	// get with --start and --end
	out.Reset()
	if err := run(ctx, []string{"get", "--start", "2", "--end", "3", "notes/a.md"}, &out, io.Discard); err != nil {
		t.Fatalf("get failed: %v", err)
	}
	if svc.lastGetReq.Path != "notes/a.md" || svc.lastGetReq.StartLine != 2 || svc.lastGetReq.EndLine != 3 {
		t.Fatalf("unexpected get req: %+v", svc.lastGetReq)
	}
	if !strings.Contains(out.String(), "Inlinks:") || !strings.Contains(out.String(), "index.md") {
		t.Fatalf("unexpected get output:\n%s", out.String())
	}

	// search server error propagation
	svc.failSearch = true
	if err := run(ctx, []string{"search", "fail me"}, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "embedder unavailable") {
		t.Fatalf("expected embedder unavailable error, got %v", err)
	}
}
