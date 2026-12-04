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
	ImportPath   string   `json:"ImportPath"`
	Imports      []string `json:"Imports"`
	TestImports  []string `json:"TestImports"`
	XTestImports []string `json:"XTestImports"`
}

func checkPackageDeps(pkg goListPackage) []string {
	if pkg.ImportPath != modulePath && !strings.HasPrefix(pkg.ImportPath, modulePrefix) {
		return nil
	}
	rel := strings.TrimPrefix(pkg.ImportPath, modulePrefix)
	if pkg.ImportPath == modulePath {
		rel = "."
	}
	if rel == "internal" {
		return nil
	}
	allowed, ok := allowedDeps[rel]
	if !ok {
		return []string{"unexpected package " + rel + " not registered in allowedDeps"}
	}
	allowedSet := make(map[string]bool, len(allowed))
	for _, a := range allowed {
		allowedSet[a] = true
	}

	var violations []string
	check := func(kind string, imports []string, allowSelf bool) {
		for _, imp := range imports {
			if imp != modulePath && !strings.HasPrefix(imp, modulePrefix) {
				continue
			}
			impRel := strings.TrimPrefix(imp, modulePrefix)
			if allowSelf && impRel == rel {
				continue
			}
			if !allowedSet[impRel] {
				violations = append(violations, "disallowed "+kind+" dependency: "+rel+" -> "+impRel)
			}
		}
	}

	check("internal", pkg.Imports, false)
	check("test", pkg.TestImports, false)
	check("xtest", pkg.XTestImports, true)
	return violations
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
		for _, v := range checkPackageDeps(pkg) {
			t.Error(v)
		}
	}
}

func TestCheckPackageDepsXTestImports(t *testing.T) {
	// e2e external tests must not import internal/* packages.
	violations := checkPackageDeps(goListPackage{
		ImportPath:   modulePrefix + "e2e",
		XTestImports: []string{modulePrefix + "internal/harbor"},
	})
	if len(violations) != 1 {
		t.Fatalf("expected 1 violation for e2e XTestImports internal/harbor, got %v", violations)
	}

	// Black-box tests of an internal package may import the package itself and its allowed deps.
	if v := checkPackageDeps(goListPackage{
		ImportPath:   modulePrefix + "internal/store",
		XTestImports: []string{modulePrefix + "internal/store", modulePrefix + "internal/retrieval"},
	}); len(v) != 0 {
		t.Fatalf("unexpected violations for valid internal/store XTestImports: %v", v)
	}

	// internal_test itself remains allowed.
	if v := checkPackageDeps(goListPackage{
		ImportPath:   modulePrefix + "internal",
		XTestImports: []string{"testing"},
	}); len(v) != 0 {
		t.Fatalf("unexpected violations for internal_test: %v", v)
	}
}
