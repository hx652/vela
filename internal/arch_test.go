package internal_test

import (
	"bytes"
	"encoding/json"
	"io"
	"os/exec"
	"strings"
	"testing"
)

const (
	modulePath   = "github.com/hx652/vela"
	modulePrefix = modulePath + "/"
)

// allowedDeps defines the strict one-way internal package dependency DAG.
// Any internal import not listed here fails the architecture test.
var allowedDeps = map[string][]string{
	"internal/ignore":    {},
	"internal/markdown":  {},
	"internal/config":    {},
	"internal/infer":     {},
	"internal/retrieval": {},
	"internal/store":     {"internal/retrieval"},
	"internal/kb":        {"internal/ignore", "internal/markdown", "internal/retrieval", "internal/store", "internal/infer"},
	"internal/harbor":    {"internal/config", "internal/ignore", "internal/infer", "internal/kb"},
	"internal/transport": {"internal/harbor"},
	"internal/watcher":   {}, // zero coupling to any vela package
	"cmd/vela":           {"internal/config", "internal/infer", "internal/harbor", "internal/transport"},
	"cmd/watcher":        {"internal/watcher"},
	"e2e":                {}, // black-box binary E2E tests
}

type goListPackage struct {
	ImportPath string   `json:"ImportPath"`
	Imports    []string `json:"Imports"`
}

func TestPackageDependencyDAG(t *testing.T) {
	cmd := exec.Command("go", "list", "-json", "./...")
	cmd.Dir = ".."
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go list failed: %v\n%s", err, string(out))
	}

	dec := json.NewDecoder(bytes.NewReader(out))
	for {
		var pkg goListPackage
		if err := dec.Decode(&pkg); err != nil {
			if err == io.EOF {
				break
			}
			t.Fatalf("decode go list output: %v", err)
		}
		if pkg.ImportPath != modulePath && !strings.HasPrefix(pkg.ImportPath, modulePrefix) {
			continue
		}
		rel := strings.TrimPrefix(pkg.ImportPath, modulePrefix)
		if pkg.ImportPath == modulePath {
			rel = "."
		}
		if rel == "internal" {
			continue
		}
		allowed, ok := allowedDeps[rel]
		if !ok {
			t.Errorf("unexpected package %q not registered in allowedDeps", rel)
			continue
		}
		allowedSet := make(map[string]bool, len(allowed))
		for _, a := range allowed {
			allowedSet[a] = true
		}
		for _, imp := range pkg.Imports {
			if imp != modulePath && !strings.HasPrefix(imp, modulePrefix) {
				continue
			}
			impRel := strings.TrimPrefix(imp, modulePrefix)
			if !allowedSet[impRel] {
				t.Errorf("disallowed internal dependency: %s -> %s", rel, impRel)
			}
		}
	}
}
