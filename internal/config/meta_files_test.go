package config_test

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/hx652/vela/internal/config"
)

func setupMetaConfigDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{"kb1", "kb2"} {
		if err := os.Mkdir(filepath.Join(dir, name), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", name, err)
		}
	}
	return dir
}

func TestLoadKBsMetaFilesEmptyNormalization(t *testing.T) {
	dir := setupMetaConfigDir(t)

	cases := []struct {
		name string
		yaml string
	}{
		{
			name: "omitted",
			yaml: "kbs:\n  - name: one\n    path: ./kb1\n    summary: ok\n",
		},
		{
			name: "null",
			yaml: "kbs:\n  - name: one\n    path: ./kb1\n    summary: ok\n    meta_files: null\n",
		},
		{
			name: "empty value",
			yaml: "kbs:\n  - name: one\n    path: ./kb1\n    summary: ok\n    meta_files:\n",
		},
		{
			name: "empty list",
			yaml: "kbs:\n  - name: one\n    path: ./kb1\n    summary: ok\n    meta_files: []\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := writeTempFile(t, dir, tc.name+".yaml", tc.yaml)
			cfg, err := config.LoadKBs(p)
			if err != nil {
				t.Fatalf("LoadKBs() unexpected error: %v", err)
			}
			if len(cfg.KBs) != 1 {
				t.Fatalf("len(KBs) = %d, want 1", len(cfg.KBs))
			}
			if cfg.KBs[0].MetaFiles == nil {
				t.Fatalf("MetaFiles is nil, want empty non-nil slice")
			}
			if len(cfg.KBs[0].MetaFiles) != 0 {
				t.Fatalf("MetaFiles = %v, want empty", cfg.KBs[0].MetaFiles)
			}
		})
	}
}

func TestLoadKBsMetaFilesValidOrderAndCase(t *testing.T) {
	dir := setupMetaConfigDir(t)

	// Paths are KB-relative (not resolved relative to kbs.yaml), preserve order
	// and exact casing, and allow the same path across different KBs.
	p := writeTempFile(t, dir, "kbs.yaml", `
kbs:
  - name: one
    path: ./kb1
    summary: first
    meta_files:
      - zeta.md
      - docs/RULES.MD
      - nested/deep/guide.Md
      - AGENTS.md
  - name: two
    path: ./kb2
    summary: second
    meta_files:
      - AGENTS.md
      - agents.md
`)
	cfg, err := config.LoadKBs(p)
	if err != nil {
		t.Fatalf("LoadKBs() unexpected error: %v", err)
	}
	if len(cfg.KBs) != 2 {
		t.Fatalf("len(KBs) = %d, want 2", len(cfg.KBs))
	}

	wantOne := []string{"zeta.md", "docs/RULES.MD", "nested/deep/guide.Md", "AGENTS.md"}
	if !reflect.DeepEqual(cfg.KBs[0].MetaFiles, wantOne) {
		t.Errorf("kb1 MetaFiles = %v, want %v", cfg.KBs[0].MetaFiles, wantOne)
	}

	wantTwo := []string{"AGENTS.md", "agents.md"}
	if !reflect.DeepEqual(cfg.KBs[1].MetaFiles, wantTwo) {
		t.Errorf("kb2 MetaFiles = %v, want %v", cfg.KBs[1].MetaFiles, wantTwo)
	}
}

func TestLoadKBsMetaFilesInvalid(t *testing.T) {
	dir := setupMetaConfigDir(t)

	cases := []struct {
		name string
		list string
	}{
		{name: "empty string", list: `[""]`},
		{name: "whitespace only", list: `["   "]`},
		{name: "leading space", list: `[" AGENTS.md"]`},
		{name: "trailing space", list: `["AGENTS.md "]`},
		{name: "leading tab", list: `["\tAGENTS.md"]`},
		{name: "absolute unix path", list: `["/AGENTS.md"]`},
		{name: "windows drive bare", list: `["C:AGENTS.md"]`},
		{name: "windows drive slash", list: `["c:/AGENTS.md"]`},
		{name: "windows drive backslash", list: `["D:\\AGENTS.md"]`},
		{name: "backslash separator", list: `["docs\\AGENTS.md"]`},
		{name: "dot file", list: `["."]`},
		{name: "leading dot slash", list: `["./AGENTS.md"]`},
		{name: "inner dot segment", list: `["docs/./a.md"]`},
		{name: "dotdot only", list: `[".."]`},
		{name: "parent traversal", list: `["../AGENTS.md"]`},
		{name: "inner dotdot segment", list: `["docs/../a.md"]`},
		{name: "trailing dotdot", list: `["docs/.."]`},
		{name: "double slash", list: `["a//b.md"]`},
		{name: "trailing slash", list: `["docs/"]`},
		{name: "glob star", list: `["*.md"]`},
		{name: "glob question", list: `["a?.md"]`},
		{name: "glob open bracket", list: `["a[0].md"]`},
		{name: "glob close bracket", list: `["a].md"]`},
		{name: "non-md txt", list: `["README.txt"]`},
		{name: "non-md no ext", list: `["AGENTS"]`},
		{name: "non-md markdown", list: `["AGENTS.markdown"]`},
		{name: "non-md trailing bak", list: `["AGENTS.md.bak"]`},
		{name: "exact duplicate adjacent", list: `["AGENTS.md", "AGENTS.md"]`},
		{name: "exact duplicate non-adjacent", list: `["docs/a.md", "docs/b.md", "docs/a.md"]`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			yaml := "kbs:\n  - name: one\n    path: ./kb1\n    summary: ok\n    meta_files: " + tc.list + "\n"
			p := writeTempFile(t, dir, tc.name+".yaml", yaml)
			_, err := config.LoadKBs(p)
			if err == nil {
				t.Fatalf("LoadKBs() succeeded for %s, want ErrInvalidConfig", tc.list)
			}
			if !errors.Is(err, config.ErrInvalidConfig) {
				t.Errorf("LoadKBs() error = %v, want wrapping ErrInvalidConfig", err)
			}
		})
	}
}
