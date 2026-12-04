package config_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/hx652/vela/internal/config"
)

func writeTempFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
	return p
}

func TestLoadServerDefaultsAndRelativePaths(t *testing.T) {
	dir := t.TempDir()
	cfgPath := writeTempFile(t, dir, "server.yaml", `
index_dir: ./indexes
kbs_file: ./kbs.yaml
path_mappings:
  - container_prefix: ./kbs
    host_prefix: /home/user/kbs
`)

	cfg, err := config.LoadServer(cfgPath)
	if err != nil {
		t.Fatalf("LoadServer() unexpected error: %v", err)
	}

	if cfg.Listen != "0.0.0.0:8180" {
		t.Errorf("Listen = %q, want %q", cfg.Listen, "0.0.0.0:8180")
	}
	wantIndexDir := filepath.Join(dir, "indexes")
	if cfg.IndexDir != wantIndexDir {
		t.Errorf("IndexDir = %q, want %q", cfg.IndexDir, wantIndexDir)
	}
	wantKBsFile := filepath.Join(dir, "kbs.yaml")
	if cfg.KBsFile != wantKBsFile {
		t.Errorf("KBsFile = %q, want %q", cfg.KBsFile, wantKBsFile)
	}
	if len(cfg.PathMappings) != 1 {
		t.Fatalf("len(PathMappings) = %d, want 1", len(cfg.PathMappings))
	}
	wantContainer := filepath.Join(dir, "kbs")
	if cfg.PathMappings[0].ContainerPrefix != wantContainer {
		t.Errorf("ContainerPrefix = %q, want %q", cfg.PathMappings[0].ContainerPrefix, wantContainer)
	}
	if cfg.PathMappings[0].HostPrefix != "/home/user/kbs" {
		t.Errorf("HostPrefix = %q, want %q", cfg.PathMappings[0].HostPrefix, "/home/user/kbs")
	}
	if cfg.Embedding.BatchSize != 32 {
		t.Errorf("Embedding.BatchSize = %d, want 32", cfg.Embedding.BatchSize)
	}
	if cfg.Embedding.Timeout != 30*time.Second {
		t.Errorf("Embedding.Timeout = %v, want 30s", cfg.Embedding.Timeout)
	}
	if cfg.Rerank.ScoreMode != "sigmoid" {
		t.Errorf("Rerank.ScoreMode = %q, want sigmoid", cfg.Rerank.ScoreMode)
	}
	if cfg.Rerank.LowConfidenceThreshold != 0.25 {
		t.Errorf("Rerank.LowConfidenceThreshold = %v, want 0.25", cfg.Rerank.LowConfidenceThreshold)
	}
	if cfg.Rerank.Timeout != 30*time.Second {
		t.Errorf("Rerank.Timeout = %v, want 30s", cfg.Rerank.Timeout)
	}
}

func TestLoadServerEnabledInferenceAndDisabledSubfieldsIgnored(t *testing.T) {
	dir := t.TempDir()

	// Enabled with custom valid values.
	cfgPath := writeTempFile(t, dir, "enabled.yaml", `
listen: "127.0.0.1:9000"
index_dir: /var/lib/vela/indexes
kbs_file: /etc/vela/kbs.yaml
embedding:
  enabled: true
  base_url: "http://llama-embed:8080"
  model: "Qwen3-Embedding-0.6B"
  api_key: "secret"
  query_prefix: "query: "
  document_prefix: "doc: "
  batch_size: 16
  timeout: 15s
rerank:
  enabled: true
  base_url: "http://llama-rerank:8080"
  model: "bge-reranker-v2-m3"
  score_mode: "raw"
  low_confidence_threshold: 0.5
  timeout: 45s
`)

	cfg, err := config.LoadServer(cfgPath)
	if err != nil {
		t.Fatalf("LoadServer(enabled) unexpected error: %v", err)
	}
	if cfg.Listen != "127.0.0.1:9000" {
		t.Errorf("Listen = %q, want 127.0.0.1:9000", cfg.Listen)
	}
	if cfg.Embedding.BatchSize != 16 || cfg.Embedding.Timeout != 15*time.Second {
		t.Errorf("Embedding = %+v, unexpected values", cfg.Embedding)
	}
	if cfg.Rerank.ScoreMode != "raw" || cfg.Rerank.LowConfidenceThreshold != 0.5 || cfg.Rerank.Timeout != 45*time.Second {
		t.Errorf("Rerank = %+v, unexpected values", cfg.Rerank)
	}

	// Disabled inference ignores invalid sub-fields.
	disabledPath := writeTempFile(t, dir, "disabled.yaml", `
index_dir: ./indexes
kbs_file: ./kbs.yaml
embedding:
  enabled: false
  batch_size: -5
  timeout: -1s
rerank:
  enabled: false
  score_mode: "invalid-mode"
  low_confidence_threshold: 99
  timeout: -2s
`)

	if _, err := config.LoadServer(disabledPath); err != nil {
		t.Fatalf("LoadServer(disabled) unexpected error: %v", err)
	}
}

func TestLoadServerValidationErrors(t *testing.T) {
	dir := t.TempDir()

	// Missing file.
	if _, err := config.LoadServer(filepath.Join(dir, "does-not-exist.yaml")); !errors.Is(err, config.ErrInvalidConfig) {
		t.Errorf("missing file error = %v, want ErrInvalidConfig", err)
	}

	cases := []struct {
		name string
		yaml string
	}{
		{
			name: "unknown field",
			yaml: "index_dir: ./idx\nkbs_file: ./kbs.yaml\nextra_key: true\n",
		},
		{
			name: "missing index_dir",
			yaml: "kbs_file: ./kbs.yaml\n",
		},
		{
			name: "missing kbs_file",
			yaml: "index_dir: ./idx\n",
		},
		{
			name: "relative host_prefix",
			yaml: "index_dir: ./idx\nkbs_file: ./kbs.yaml\npath_mappings:\n  - container_prefix: /kbs\n    host_prefix: relative/path\n",
		},
		{
			name: "empty container_prefix",
			yaml: "index_dir: ./idx\nkbs_file: ./kbs.yaml\npath_mappings:\n  - container_prefix: \"\"\n    host_prefix: /host\n",
		},
		{
			name: "enabled embedding missing base_url",
			yaml: "index_dir: ./idx\nkbs_file: ./kbs.yaml\nembedding:\n  enabled: true\n  model: m\n",
		},
		{
			name: "enabled embedding missing model",
			yaml: "index_dir: ./idx\nkbs_file: ./kbs.yaml\nembedding:\n  enabled: true\n  base_url: http://localhost:8080\n",
		},
		{
			name: "enabled embedding negative batch_size",
			yaml: "index_dir: ./idx\nkbs_file: ./kbs.yaml\nembedding:\n  enabled: true\n  base_url: http://localhost:8080\n  model: m\n  batch_size: -1\n",
		},
		{
			name: "enabled embedding negative timeout",
			yaml: "index_dir: ./idx\nkbs_file: ./kbs.yaml\nembedding:\n  enabled: true\n  base_url: http://localhost:8080\n  model: m\n  timeout: -5s\n",
		},
		{
			name: "enabled rerank missing base_url",
			yaml: "index_dir: ./idx\nkbs_file: ./kbs.yaml\nrerank:\n  enabled: true\n  model: m\n",
		},
		{
			name: "enabled rerank missing model",
			yaml: "index_dir: ./idx\nkbs_file: ./kbs.yaml\nrerank:\n  enabled: true\n  base_url: http://localhost:8080\n",
		},
		{
			name: "enabled rerank invalid score_mode",
			yaml: "index_dir: ./idx\nkbs_file: ./kbs.yaml\nrerank:\n  enabled: true\n  base_url: http://localhost:8080\n  model: m\n  score_mode: linear\n",
		},
		{
			name: "enabled rerank negative threshold",
			yaml: "index_dir: ./idx\nkbs_file: ./kbs.yaml\nrerank:\n  enabled: true\n  base_url: http://localhost:8080\n  model: m\n  low_confidence_threshold: -0.1\n",
		},
		{
			name: "enabled rerank threshold above 1",
			yaml: "index_dir: ./idx\nkbs_file: ./kbs.yaml\nrerank:\n  enabled: true\n  base_url: http://localhost:8080\n  model: m\n  low_confidence_threshold: 1.1\n",
		},
		{
			name: "enabled rerank NaN threshold",
			yaml: "index_dir: ./idx\nkbs_file: ./kbs.yaml\nrerank:\n  enabled: true\n  base_url: http://localhost:8080\n  model: m\n  low_confidence_threshold: .nan\n",
		},
		{
			name: "enabled rerank Inf threshold",
			yaml: "index_dir: ./idx\nkbs_file: ./kbs.yaml\nrerank:\n  enabled: true\n  base_url: http://localhost:8080\n  model: m\n  low_confidence_threshold: .inf\n",
		},
		{
			name: "enabled rerank negative timeout",
			yaml: "index_dir: ./idx\nkbs_file: ./kbs.yaml\nrerank:\n  enabled: true\n  base_url: http://localhost:8080\n  model: m\n  timeout: -1s\n",
		},
		{
			name: "invalid yaml syntax",
			yaml: "index_dir: [unclosed\n",
		},
		{
			name: "empty file",
			yaml: "",
		},
		{
			name: "comments only",
			yaml: "# just a comment\n",
		},
		{
			name: "trailing second yaml document",
			yaml: "index_dir: ./idx\nkbs_file: ./kbs.yaml\n---\nextra: true\n",
		},
		{
			name: "trailing empty yaml document",
			yaml: "index_dir: ./idx\nkbs_file: ./kbs.yaml\n---\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := writeTempFile(t, dir, tc.name+".yaml", tc.yaml)
			_, err := config.LoadServer(p)
			if err == nil {
				t.Fatalf("LoadServer() succeeded, want ErrInvalidConfig")
			}
			if !errors.Is(err, config.ErrInvalidConfig) {
				t.Errorf("LoadServer() error = %v, want wrapping ErrInvalidConfig", err)
			}
		})
	}
}

func TestLoadKBsValidAndSymlinks(t *testing.T) {
	dir := t.TempDir()
	realDir := filepath.Join(dir, "real-kb")
	if err := os.Mkdir(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(dir, "link-kb")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatal(err)
	}

	// Empty list is valid.
	emptyPath := writeTempFile(t, dir, "empty.yaml", "kbs: []\n")
	emptyCfg, err := config.LoadKBs(emptyPath)
	if err != nil {
		t.Fatalf("LoadKBs(empty) error: %v", err)
	}
	if len(emptyCfg.KBs) != 0 {
		t.Errorf("len(KBs) = %d, want 0", len(emptyCfg.KBs))
	}

	// Relative symlink path resolves to real canonical path.
	kbsPath := writeTempFile(t, dir, "kbs.yaml", `
kbs:
  - name: personal_kb-1
    path: ./link-kb
    summary: Personal notes
`)
	cfg, err := config.LoadKBs(kbsPath)
	if err != nil {
		t.Fatalf("LoadKBs() error: %v", err)
	}
	if len(cfg.KBs) != 1 {
		t.Fatalf("len(KBs) = %d, want 1", len(cfg.KBs))
	}
	wantReal, err := filepath.EvalSymlinks(realDir)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.KBs[0].Name != "personal_kb-1" {
		t.Errorf("Name = %q, want personal_kb-1", cfg.KBs[0].Name)
	}
	if cfg.KBs[0].Path != wantReal {
		t.Errorf("Path = %q, want %q", cfg.KBs[0].Path, wantReal)
	}
	if cfg.KBs[0].Summary != "Personal notes" {
		t.Errorf("Summary = %q, want %q", cfg.KBs[0].Summary, "Personal notes")
	}
}

func TestLoadKBsValidationErrors(t *testing.T) {
	dir := t.TempDir()
	kb1 := filepath.Join(dir, "kb1")
	kb2 := filepath.Join(dir, "kb2")
	if err := os.Mkdir(kb1, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(kb2, 0o755); err != nil {
		t.Fatal(err)
	}
	linkToKB1 := filepath.Join(dir, "kb1-link")
	if err := os.Symlink(kb1, linkToKB1); err != nil {
		t.Fatal(err)
	}
	regularFile := writeTempFile(t, dir, "not-a-dir.txt", "hello")

	if _, err := config.LoadKBs(filepath.Join(dir, "missing.yaml")); !errors.Is(err, config.ErrInvalidConfig) {
		t.Errorf("missing file error = %v, want ErrInvalidConfig", err)
	}

	cases := []struct {
		name string
		yaml string
	}{
		{
			name: "unknown field",
			yaml: "kbs: []\nunknown: 1\n",
		},
		{
			name: "invalid kb name with spaces",
			yaml: "kbs:\n  - name: bad name\n    path: ./kb1\n    summary: ok\n",
		},
		{
			name: "invalid kb name with dot",
			yaml: "kbs:\n  - name: bad.name\n    path: ./kb1\n    summary: ok\n",
		},
		{
			name: "empty kb name",
			yaml: "kbs:\n  - name: \"\"\n    path: ./kb1\n    summary: ok\n",
		},
		{
			name: "duplicate kb name",
			yaml: "kbs:\n  - name: dup\n    path: ./kb1\n    summary: one\n  - name: dup\n    path: ./kb2\n    summary: two\n",
		},
		{
			name: "duplicate resolved path via symlink",
			yaml: "kbs:\n  - name: one\n    path: ./kb1\n    summary: one\n  - name: two\n    path: ./kb1-link\n    summary: two\n",
		},
		{
			name: "whitespace only summary",
			yaml: "kbs:\n  - name: one\n    path: ./kb1\n    summary: \"   \"\n",
		},
		{
			name: "non-existent path",
			yaml: "kbs:\n  - name: one\n    path: ./no-such-dir\n    summary: ok\n",
		},
		{
			name: "path is a file not a directory",
			yaml: "kbs:\n  - name: one\n    path: " + regularFile + "\n    summary: ok\n",
		},
		{
			name: "zero byte file",
			yaml: "",
		},
		{
			name: "comments only",
			yaml: "# truncated or commented out\n",
		},
		{
			name: "missing kbs key",
			yaml: "{}\n",
		},
		{
			name: "null kbs value",
			yaml: "kbs:\n",
		},
		{
			name: "trailing second yaml document",
			yaml: "kbs: []\n---\nkbs: []\n",
		},
		{
			name: "trailing empty yaml document",
			yaml: "kbs: []\n---\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := writeTempFile(t, dir, tc.name+".yaml", tc.yaml)
			_, err := config.LoadKBs(p)
			if err == nil {
				t.Fatalf("LoadKBs() succeeded, want ErrInvalidConfig")
			}
			if !errors.Is(err, config.ErrInvalidConfig) {
				t.Errorf("LoadKBs() error = %v, want wrapping ErrInvalidConfig", err)
			}
		})
	}
}

func TestMapToHostPath(t *testing.T) {
	mappings := []config.PathMapping{
		{ContainerPrefix: "/kbs", HostPrefix: "/home/user/kbs"},
		{ContainerPrefix: "/kbs/work", HostPrefix: "/mnt/work-kb"},
		{ContainerPrefix: "/data/", HostPrefix: "/var/data/"},
	}

	cases := []struct {
		path   string
		want   string
		wantOK bool
	}{
		{"/kbs", "/home/user/kbs", true},
		{"/kbs/personal/note.md", "/home/user/kbs/personal/note.md", true},
		{"/kbs/work", "/mnt/work-kb", true},
		{"/kbs/work/spec.md", "/mnt/work-kb/spec.md", true},
		{"/kbs/work2/spec.md", "/home/user/kbs/work2/spec.md", true},
		{"/kbs2/note.md", "", false},
		{"/data/sub/file.md", "/var/data/sub/file.md", true},
		{"/other/file.md", "", false},
		{"", "", false},
	}

	for _, tc := range cases {
		got, ok := config.MapToHostPath(mappings, tc.path)
		if ok != tc.wantOK || got != tc.want {
			t.Errorf("MapToHostPath(%q) = (%q, %v), want (%q, %v)", tc.path, got, ok, tc.want, tc.wantOK)
		}
	}

	if got, ok := config.MapToHostPath(nil, "/kbs/a"); ok || got != "" {
		t.Errorf("MapToHostPath(nil, /kbs/a) = (%q, %v), want (\"\", false)", got, ok)
	}
}
