package internal_test

import (
	"encoding/json"
	"os/exec"
	"strings"
	"testing"
)

const modulePrefix = "github.com/hx652/vela/internal/"

// TestArchitectureBoundaries enforces the one-way package dependency DAG:
//   - internal/model: imports no other internal/* package
//   - leaf packages (markdown, index, store, inference): may only import internal/model
//   - internal/server: may only import internal/engine and internal/model
//   - internal/engine: may not import internal/server
func TestArchitectureBoundaries(t *testing.T) {
	cmd := exec.Command("go", "list", "-json", "./...")
	cmd.Dir = ".."
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list -json ./... failed: %v", err)
	}

	allowed := map[string]map[string]bool{
		"model":     {},
		"markdown":  {"model": true},
		"index":     {"model": true},
		"store":     {"model": true},
		"inference": {"model": true},
		"engine": {
			"model":     true,
			"markdown":  true,
			"index":     true,
			"store":     true,
			"inference": true,
		},
		"server": {
			"model":  true,
			"engine": true,
		},
	}

	type pkgInfo struct {
		ImportPath string   `json:"ImportPath"`
		Imports    []string `json:"Imports"`
	}

	dec := json.NewDecoder(strings.NewReader(string(out)))
	for dec.More() {
		var p pkgInfo
		if err := dec.Decode(&p); err != nil {
			t.Fatalf("decode go list output: %v", err)
		}
		if !strings.HasPrefix(p.ImportPath, modulePrefix) {
			continue
		}
		pkgName := strings.TrimPrefix(p.ImportPath, modulePrefix)
		rules, ok := allowed[pkgName]
		if !ok {
			continue
		}
		for _, imp := range p.Imports {
			if !strings.HasPrefix(imp, modulePrefix) {
				continue
			}
			depName := strings.TrimPrefix(imp, modulePrefix)
			if !rules[depName] {
				t.Errorf("architecture violation: internal/%s must not import internal/%s", pkgName, depName)
			}
		}
	}
}
