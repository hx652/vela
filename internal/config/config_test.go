package config_test

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/hx652/vela/internal/config"
)

func writeTempFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(p), err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
	return p
}

func TestLoadServerConfig_ValidAndDefaults(t *testing.T) {
	dir := t.TempDir()
	cfgPath := writeTempFile(t, dir, "server.yaml", `
index_dir: ./indexes
`)

	got, err := config.LoadServerConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadServerConfig minimal valid: %v", err)
	}

	if got.Listen != config.DefaultListenAddr {
		t.Errorf("Listen = %q, want %q", got.Listen, config.DefaultListenAddr)
	}
	wantIndexDir := filepath.Join(dir, "indexes")
	if got.IndexDir != wantIndexDir {
		t.Errorf("IndexDir = %q, want %q", got.IndexDir, wantIndexDir)
	}
	if got.Inference.Embedder.Enabled {
		t.Errorf("Embedder.Enabled = true, want false")
	}
	if got.Inference.Embedder.Timeout != config.DefaultInferTimeout {
		t.Errorf("Embedder.Timeout = %v, want %v", got.Inference.Embedder.Timeout, config.DefaultInferTimeout)
	}
	if got.Inference.Embedder.MaxBatchSize != config.DefaultEmbedBatchSize {
		t.Errorf("Embedder.MaxBatchSize = %d, want %d", got.Inference.Embedder.MaxBatchSize, config.DefaultEmbedBatchSize)
	}
	if got.Inference.Embedder.MaxSyncConcurrency != config.DefaultMaxSyncConcurrency {
		t.Errorf("Embedder.MaxSyncConcurrency = %d, want %d", got.Inference.Embedder.MaxSyncConcurrency, config.DefaultMaxSyncConcurrency)
	}
	if got.Inference.Reranker.Enabled {
		t.Errorf("Reranker.Enabled = true, want false")
	}
	if got.Inference.Reranker.Timeout != config.DefaultInferTimeout {
		t.Errorf("Reranker.Timeout = %v, want %v", got.Inference.Reranker.Timeout, config.DefaultInferTimeout)
	}
}

func TestLoadServerConfig_FullValid(t *testing.T) {
	dir := t.TempDir()
	cfgPath := writeTempFile(t, dir, "server.yaml", `
listen: "127.0.0.1:9090"
index_dir: /var/lib/vela/index
inference:
  embedder:
    enabled: true
    base_url: "https://api.example.com/v1"
    model: "text-embedding-3-small"
    api_key: "secret-embed"
    timeout: 12s
    max_batch_size: 16
    max_sync_concurrency: 4
  reranker:
    enabled: true
    base_url: "http://127.0.0.1:8001/v1"
    model: "bge-reranker-v2-m3"
    api_key: "secret-rerank"
    timeout: 8s
host_path_map:
  - container_prefix: "/data/kbs"
    host_prefix: "/home/user/kbs"
`)

	got, err := config.LoadServerConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadServerConfig full valid: %v", err)
	}

	if got.Listen != "127.0.0.1:9090" {
		t.Errorf("Listen = %q, want 127.0.0.1:9090", got.Listen)
	}
	if got.IndexDir != "/var/lib/vela/index" {
		t.Errorf("IndexDir = %q, want /var/lib/vela/index", got.IndexDir)
	}
	if !got.Inference.Embedder.Enabled || got.Inference.Embedder.Model != "text-embedding-3-small" {
		t.Errorf("unexpected embedder config: %+v", got.Inference.Embedder)
	}
	if got.Inference.Embedder.Timeout != 12*time.Second || got.Inference.Embedder.MaxBatchSize != 16 || got.Inference.Embedder.MaxSyncConcurrency != 4 {
		t.Errorf("unexpected embedder limits: %+v", got.Inference.Embedder)
	}
	if !got.Inference.Reranker.Enabled || got.Inference.Reranker.Model != "bge-reranker-v2-m3" || got.Inference.Reranker.Timeout != 8*time.Second {
		t.Errorf("unexpected reranker config: %+v", got.Inference.Reranker)
	}
	if len(got.HostPathMap) != 1 || got.HostPathMap[0].ContainerPrefix != "/data/kbs" || got.HostPathMap[0].HostPrefix != "/home/user/kbs" {
		t.Errorf("unexpected HostPathMap: %+v", got.HostPathMap)
	}
}

func TestLoadServerConfig_Errors(t *testing.T) {
	dir := t.TempDir()

	// Missing file returns OS error, not ErrInvalidConfig.
	_, err := config.LoadServerConfig(filepath.Join(dir, "does-not-exist.yaml"))
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing file error = %v, want fs.ErrNotExist", err)
	}

	cases := []struct {
		name string
		yaml string
	}{
		{
			name: "invalid YAML syntax",
			yaml: "index_dir: [unclosed\n",
		},
		{
			name: "unknown top-level field",
			yaml: "index_dir: /tmp/idx\nextra_field: true\n",
		},
		{
			name: "unknown nested field",
			yaml: "index_dir: /tmp/idx\ninference:\n  embedder:\n    unknown_opt: 1\n",
		},
		{
			name: "multiple YAML documents",
			yaml: "index_dir: /tmp/idx\n---\nindex_dir: /tmp/idx2\n",
		},
		{
			name: "trailing YAML document",
			yaml: "index_dir: /tmp/idx\n---\n",
		},
		{
			name: "NaN float in numeric field",
			yaml: "index_dir: /tmp/idx\ninference:\n  embedder:\n    max_batch_size: .nan\n",
		},
		{
			name: "Inf float in numeric field",
			yaml: "index_dir: /tmp/idx\ninference:\n  embedder:\n    max_sync_concurrency: .inf\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := writeTempFile(t, dir, tc.name+".yaml", tc.yaml)
			_, err := config.LoadServerConfig(p)
			if !errors.Is(err, config.ErrInvalidConfig) {
				t.Fatalf("LoadServerConfig(%s) err = %v, want ErrInvalidConfig", tc.name, err)
			}
		})
	}
}

func TestValidateServerConfig_InferenceSwitchesAndLimits(t *testing.T) {
	base := config.ServerConfig{IndexDir: "/tmp/idx"}

	// Disabled services with populated BaseURL/Model are valid.
	t.Run("disabled with populated URL and model", func(t *testing.T) {
		cfg := base
		cfg.Inference.Embedder = config.EmbedderConfig{
			Enabled: false,
			BaseURL: "https://api.example.com/v1",
			Model:   "embed-model",
		}
		cfg.Inference.Reranker = config.RerankerConfig{
			Enabled: false,
			BaseURL: "https://api.example.com/v1",
			Model:   "rerank-model",
		}
		got, err := config.ValidateServerConfig(cfg, "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got.Inference.Embedder.Enabled || got.Inference.Reranker.Enabled {
			t.Fatalf("expected services to remain disabled")
		}
	})

	invalidCases := []struct {
		name string
		mod  func(*config.ServerConfig)
	}{
		{
			name: "empty index_dir",
			mod:  func(c *config.ServerConfig) { c.IndexDir = "" },
		},
		{
			name: "enabled embedder missing base_url",
			mod: func(c *config.ServerConfig) {
				c.Inference.Embedder = config.EmbedderConfig{Enabled: true, Model: "m"}
			},
		},
		{
			name: "enabled embedder missing model",
			mod: func(c *config.ServerConfig) {
				c.Inference.Embedder = config.EmbedderConfig{Enabled: true, BaseURL: "https://api.example.com"}
			},
		},
		{
			name: "enabled embedder non-http scheme",
			mod: func(c *config.ServerConfig) {
				c.Inference.Embedder = config.EmbedderConfig{Enabled: true, BaseURL: "ftp://api.example.com", Model: "m"}
			},
		},
		{
			name: "enabled reranker missing base_url",
			mod: func(c *config.ServerConfig) {
				c.Inference.Reranker = config.RerankerConfig{Enabled: true, Model: "m"}
			},
		},
		{
			name: "enabled reranker missing model",
			mod: func(c *config.ServerConfig) {
				c.Inference.Reranker = config.RerankerConfig{Enabled: true, BaseURL: "http://127.0.0.1:8000"}
			},
		},
		{
			name: "enabled reranker invalid scheme",
			mod: func(c *config.ServerConfig) {
				c.Inference.Reranker = config.RerankerConfig{Enabled: true, BaseURL: "file:///tmp", Model: "m"}
			},
		},
		{
			name: "negative embedder timeout",
			mod: func(c *config.ServerConfig) {
				c.Inference.Embedder.Timeout = -time.Second
			},
		},
		{
			name: "negative reranker timeout",
			mod: func(c *config.ServerConfig) {
				c.Inference.Reranker.Timeout = -time.Millisecond
			},
		},
		{
			name: "negative max_batch_size",
			mod: func(c *config.ServerConfig) {
				c.Inference.Embedder.MaxBatchSize = -1
			},
		},
		{
			name: "negative max_sync_concurrency",
			mod: func(c *config.ServerConfig) {
				c.Inference.Embedder.MaxSyncConcurrency = -2
			},
		},
		{
			name: "invalid host_path_map duplicate container_prefix",
			mod: func(c *config.ServerConfig) {
				c.HostPathMap = []config.PathMapping{
					{ContainerPrefix: "/data/kbs", HostPrefix: "/host/a"},
					{ContainerPrefix: "/data/kbs/", HostPrefix: "/host/b"},
				}
			},
		},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base
			tc.mod(&cfg)
			_, err := config.ValidateServerConfig(cfg, "")
			if !errors.Is(err, config.ErrInvalidConfig) {
				t.Fatalf("ValidateServerConfig(%s) err = %v, want ErrInvalidConfig", tc.name, err)
			}
		})
	}
}

func TestValidateServerConfig_DefensiveCopy(t *testing.T) {
	in := config.ServerConfig{
		IndexDir: "/tmp/idx",
		HostPathMap: []config.PathMapping{
			{ContainerPrefix: "/data/kb", HostPrefix: "/host/kb"},
		},
	}

	got, err := config.ValidateServerConfig(in, "")
	if err != nil {
		t.Fatalf("ValidateServerConfig: %v", err)
	}

	in.HostPathMap[0].HostPrefix = "/mutated"
	if got.HostPathMap[0].HostPrefix != "/host/kb" {
		t.Fatalf("returned HostPathMap aliased caller slice: got %q", got.HostPathMap[0].HostPrefix)
	}
}

func TestLoadKBsConfig_ValidAndNormalization(t *testing.T) {
	dir := t.TempDir()
	kb1Real := filepath.Join(dir, "kbs", "alpha")
	kb2Real := filepath.Join(dir, "kbs", "beta-real")
	kb2Link := filepath.Join(dir, "kbs", "beta-link")
	if err := os.MkdirAll(kb1Real, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(kb2Real, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(kb2Real, kb2Link); err != nil {
		t.Fatal(err)
	}

	cfgPath := writeTempFile(t, dir, "kbs.yaml", `
kbs:
  - name: alpha_1.0
    path: ./kbs/alpha
    summary: "Alpha KB"
    meta_files:
      - "./AGENTS.md"
      - "docs//conventions.md"
      - "rules/guide.md"
  - name: beta-2
    path: ./kbs/beta-link
    summary: "Beta KB"
`)

	got, err := config.LoadKBsConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadKBsConfig valid: %v", err)
	}
	if len(got.KBs) != 2 {
		t.Fatalf("len(KBs) = %d, want 2", len(got.KBs))
	}

	// Verify order, canonicalized symlink path, and MetaFiles normalization.
	wantKB1, _ := filepath.EvalSymlinks(kb1Real)
	wantKB2, _ := filepath.EvalSymlinks(kb2Real)

	if got.KBs[0].Name != "alpha_1.0" || got.KBs[0].Path != wantKB1 {
		t.Errorf("KB[0] = %+v, want name=alpha_1.0 path=%s", got.KBs[0], wantKB1)
	}
	wantMeta := []string{"AGENTS.md", "docs/conventions.md", "rules/guide.md"}
	if !reflect.DeepEqual(got.KBs[0].MetaFiles, wantMeta) {
		t.Errorf("KB[0].MetaFiles = %v, want %v", got.KBs[0].MetaFiles, wantMeta)
	}

	if got.KBs[1].Name != "beta-2" || got.KBs[1].Path != wantKB2 {
		t.Errorf("KB[1] = %+v, want name=beta-2 path=%s", got.KBs[1], wantKB2)
	}
	if got.KBs[1].MetaFiles == nil || len(got.KBs[1].MetaFiles) != 0 {
		t.Errorf("KB[1].MetaFiles = %#v, want empty non-nil slice", got.KBs[1].MetaFiles)
	}
}

func TestLoadKBsConfig_EmptyRosterAllowed(t *testing.T) {
	dir := t.TempDir()
	cfgPath := writeTempFile(t, dir, "kbs.yaml", "kbs: []\n")
	got, err := config.LoadKBsConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadKBsConfig empty roster: %v", err)
	}
	if len(got.KBs) != 0 {
		t.Fatalf("len(KBs) = %d, want 0", len(got.KBs))
	}
}

func TestLoadKBsConfig_StrictYAMLErrors(t *testing.T) {
	dir := t.TempDir()
	_, err := config.LoadKBsConfig(filepath.Join(dir, "missing.yaml"))
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing file err = %v, want fs.ErrNotExist", err)
	}

	for _, tc := range []struct {
		name string
		yaml string
	}{
		{"unknown field", "kbs: []\nextra: 1\n"},
		{"trailing document", "kbs: []\n---\nkbs: []\n"},
		{"syntax error", "kbs: [\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := writeTempFile(t, dir, tc.name+".yaml", tc.yaml)
			_, err := config.LoadKBsConfig(p)
			if !errors.Is(err, config.ErrInvalidConfig) {
				t.Fatalf("LoadKBsConfig(%s) err = %v, want ErrInvalidConfig", tc.name, err)
			}
		})
	}
}

func TestValidateKBsConfig_ValidationErrors(t *testing.T) {
	dir := t.TempDir()
	kbDir := filepath.Join(dir, "kb")
	if err := os.MkdirAll(kbDir, 0o755); err != nil {
		t.Fatal(err)
	}
	regularFile := writeTempFile(t, dir, "notadir.txt", "hello")

	cases := []struct {
		name string
		cfg  config.KBsConfig
	}{
		{
			name: "duplicate KB names",
			cfg: config.KBsConfig{KBs: []config.KBConfig{
				{Name: "dup", Path: kbDir},
				{Name: "dup", Path: kbDir},
			}},
		},
		{
			name: "empty KB name",
			cfg:  config.KBsConfig{KBs: []config.KBConfig{{Name: "", Path: kbDir}}},
		},
		{
			name: "KB name starting with dot",
			cfg:  config.KBsConfig{KBs: []config.KBConfig{{Name: ".hidden", Path: kbDir}}},
		},
		{
			name: "KB name starting with dash",
			cfg:  config.KBsConfig{KBs: []config.KBConfig{{Name: "-bad", Path: kbDir}}},
		},
		{
			name: "KB name with path separator",
			cfg:  config.KBsConfig{KBs: []config.KBConfig{{Name: "a/b", Path: kbDir}}},
		},
		{
			name: "KB name with dotdot",
			cfg:  config.KBsConfig{KBs: []config.KBConfig{{Name: "a..b", Path: kbDir}}},
		},
		{
			name: "KB name with space",
			cfg:  config.KBsConfig{KBs: []config.KBConfig{{Name: "my kb", Path: kbDir}}},
		},
		{
			name: "non-existent KB path",
			cfg:  config.KBsConfig{KBs: []config.KBConfig{{Name: "ok", Path: filepath.Join(dir, "missing")}}},
		},
		{
			name: "KB path is regular file",
			cfg:  config.KBsConfig{KBs: []config.KBConfig{{Name: "ok", Path: regularFile}}},
		},
		{
			name: "meta_files empty entry",
			cfg:  config.KBsConfig{KBs: []config.KBConfig{{Name: "ok", Path: kbDir, MetaFiles: []string{""}}}},
		},
		{
			name: "meta_files leading slash",
			cfg:  config.KBsConfig{KBs: []config.KBConfig{{Name: "ok", Path: kbDir, MetaFiles: []string{"/AGENTS.md"}}}},
		},
		{
			name: "meta_files dotdot traversal",
			cfg:  config.KBsConfig{KBs: []config.KBConfig{{Name: "ok", Path: kbDir, MetaFiles: []string{"../secret.md"}}}},
		},
		{
			name: "meta_files nested dotdot escape",
			cfg:  config.KBsConfig{KBs: []config.KBConfig{{Name: "ok", Path: kbDir, MetaFiles: []string{"a/../../secret.md"}}}},
		},
		{
			name: "meta_files duplicate after normalization",
			cfg:  config.KBsConfig{KBs: []config.KBConfig{{Name: "ok", Path: kbDir, MetaFiles: []string{"AGENTS.md", "./AGENTS.md"}}}},
		},
		{
			name: "meta_files non-md extension",
			cfg:  config.KBsConfig{KBs: []config.KBConfig{{Name: "ok", Path: kbDir, MetaFiles: []string{"rules/guide.txt"}}}},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := config.ValidateKBsConfig(tc.cfg, dir)
			if !errors.Is(err, config.ErrInvalidConfig) {
				t.Fatalf("ValidateKBsConfig(%s) err = %v, want ErrInvalidConfig", tc.name, err)
			}
		})
	}
}

func TestValidateKBsConfig_DefensiveCopy(t *testing.T) {
	dir := t.TempDir()
	in := config.KBsConfig{
		KBs: []config.KBConfig{
			{Name: "kb1", Path: dir, MetaFiles: []string{"AGENTS.md"}},
		},
	}

	got, err := config.ValidateKBsConfig(in, "")
	if err != nil {
		t.Fatalf("ValidateKBsConfig: %v", err)
	}

	in.KBs[0].Name = "mutated"
	in.KBs[0].MetaFiles[0] = "MUTATED.md"

	if got.KBs[0].Name != "kb1" {
		t.Errorf("KBs slice aliased: got Name=%q", got.KBs[0].Name)
	}
	if got.KBs[0].MetaFiles[0] != "AGENTS.md" {
		t.Errorf("MetaFiles slice aliased: got %q", got.KBs[0].MetaFiles[0])
	}
}

func TestHostPathMapper(t *testing.T) {
	// Zero value is identity.
	var zero config.HostPathMapper
	if got := zero.Map("/data/kbs/doc.md"); got != "/data/kbs/doc.md" {
		t.Fatalf("zero.Map = %q, want unchanged", got)
	}

	mappings := []config.PathMapping{
		{ContainerPrefix: "/data/kb/", HostPrefix: "/host/kb/"},
		{ContainerPrefix: "/data/kb/special", HostPrefix: "/mnt/special"},
	}
	mapper, err := config.NewHostPathMapper(mappings)
	if err != nil {
		t.Fatalf("NewHostPathMapper: %v", err)
	}

	// Mutate input slice after construction to verify defensive copy.
	mappings[0].HostPrefix = "/corrupted"

	cases := []struct {
		in   string
		want string
	}{
		{"/data/kb", "/host/kb"},
		{"/data/kb/notes/a.md", "/host/kb/notes/a.md"},
		{"/data/kb/special", "/mnt/special"},
		{"/data/kb/special/x.md", "/mnt/special/x.md"},
		// Path boundary: /data/kb must NOT match /data/kb2.
		{"/data/kb2/notes/a.md", "/data/kb2/notes/a.md"},
		{"/other/path.md", "/other/path.md"},
	}

	for _, tc := range cases {
		if got := mapper.Map(tc.in); got != tc.want {
			t.Errorf("Map(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	// Concurrent reads are safe.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				if got := mapper.Map("/data/kb/special/a.md"); got != "/mnt/special/a.md" {
					t.Errorf("concurrent Map = %q", got)
				}
			}
		}()
	}
	wg.Wait()
}

func TestNewHostPathMapper_Errors(t *testing.T) {
	cases := []struct {
		name     string
		mappings []config.PathMapping
	}{
		{
			name:     "empty container prefix",
			mappings: []config.PathMapping{{ContainerPrefix: "", HostPrefix: "/host"}},
		},
		{
			name:     "empty host prefix",
			mappings: []config.PathMapping{{ContainerPrefix: "/data", HostPrefix: ""}},
		},
		{
			name: "duplicate container prefix",
			mappings: []config.PathMapping{
				{ContainerPrefix: "/data/kb", HostPrefix: "/host/a"},
				{ContainerPrefix: "/data/kb/", HostPrefix: "/host/b"},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := config.NewHostPathMapper(tc.mappings)
			if !errors.Is(err, config.ErrInvalidConfig) {
				t.Fatalf("NewHostPathMapper(%s) err = %v, want ErrInvalidConfig", tc.name, err)
			}
		})
	}
}
