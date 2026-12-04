package e2e_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func buildBinary(t *testing.T, pkg, name string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), name)
	cmd := exec.Command("go", "build", "-o", bin, pkg)
	cmd.Dir = ".."
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go build %s failed: %v\n%s", pkg, err, string(out))
	}
	return bin
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

func startFakeInference(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	mux.HandleFunc("/v1/embeddings", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		type item struct {
			Index     int       `json:"index"`
			Embedding []float64 `json:"embedding"`
		}
		resp := struct {
			Data []item `json:"data"`
		}{Data: make([]item, len(req.Input))}
		for i, text := range req.Input {
			v0, v1, v2 := 0.2, 0.2, 0.2
			lower := strings.ToLower(text)
			if strings.Contains(lower, "harbor") || strings.Contains(lower, "port") {
				v0 = 1.0
			}
			if strings.Contains(lower, "sqlite") || strings.Contains(lower, "wal") {
				v1 = 1.0
			}
			if strings.Contains(lower, "watcher") {
				v2 = 1.0
			}
			resp.Data[i] = item{Index: i, Embedding: []float64{v0, v1, v2}}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	})
	mux.HandleFunc("/v1/rerank", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query     string   `json:"query"`
			Documents []string `json:"documents"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		type item struct {
			Index          int     `json:"index"`
			RelevanceScore float64 `json:"relevance_score"`
		}
		resp := struct {
			Results []item `json:"results"`
		}{Results: make([]item, len(req.Documents))}
		qLower := strings.ToLower(req.Query)
		for i, doc := range req.Documents {
			score := -2.0 // low logit
			if strings.Contains(strings.ToLower(doc), "harbor") && strings.Contains(qLower, "harbor") {
				score = 3.0 // high logit -> sigmoid > 0.95
			} else if strings.Contains(strings.ToLower(doc), "sqlite") && strings.Contains(qLower, "sqlite") {
				score = 2.5
			}
			resp.Results[i] = item{Index: i, RelevanceScore: score}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func waitHealthy(t *testing.T, baseURL string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get(baseURL + "/health")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("server at %s did not become healthy in time", baseURL)
}

func runCLI(t *testing.T, bin string, args ...string) (string, string, error) {
	t.Helper()
	cmd := exec.Command(bin, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

func mcpCall(t *testing.T, baseURL string, payload any) (int, map[string]any) {
	t.Helper()
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal mcp payload: %v", err)
	}
	req, err := http.NewRequest(http.MethodPost, baseURL+"/mcp", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("new mcp request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "http://127.0.0.1:8180")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("mcp call failed: %v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read mcp body: %v", err)
	}
	if len(raw) == 0 {
		return resp.StatusCode, nil
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal mcp response: %v (raw=%s)", err, string(raw))
	}
	return resp.StatusCode, out
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestEndToEndMultiKBHarborMCPAndWatcher(t *testing.T) {
	velaBin := buildBinary(t, "./cmd/vela", "vela")
	watcherBin := buildBinary(t, "./cmd/watcher", "watcher")
	inferSrv := startFakeInference(t)

	root := t.TempDir()
	kbsDir := filepath.Join(root, "kbs")
	kbA := filepath.Join(kbsDir, "alpha")
	kbB := filepath.Join(kbsDir, "beta")
	cfgDir := filepath.Join(root, "config")
	indexDir := filepath.Join(root, "indexes")

	writeFile(t, filepath.Join(kbA, "assets", "diagram.png"), "png-bytes")
	writeFile(t, filepath.Join(kbA, "intro.md"), strings.Join([]string{
		"---",
		"title: Harbor Architecture",
		"summary: Overview of the multi-KB harbor design",
		"created: 2026-01-10",
		"updated: 2026-02-01",
		"---",
		"",
		"# Harbor Architecture",
		"",
		"The harbor routes requests to isolated knowledge bases.",
		"See [SQLite Guide](sqlite.md) and ![Diagram](assets/diagram.png) and [Missing](assets/missing.pdf).",
	}, "\n"))
	writeFile(t, filepath.Join(kbA, "sqlite.md"), strings.Join([]string{
		"---",
		"title: SQLite WAL Guide",
		"summary: Persistence details",
		"created: 2026-01-15",
		"updated: 2026-03-01",
		"topic: storage",
		"---",
		"",
		"# SQLite WAL Guide",
		"",
		"SQLite runs in WAL mode with foreign keys enabled.",
	}, "\n"))
	writeFile(t, filepath.Join(kbB, "notes.md"), "# Beta Notes\n\nWatcher triggers sync automatically.\n")

	kbsYAML := filepath.Join(cfgDir, "kbs.yaml")
	writeFile(t, kbsYAML, fmt.Sprintf(`kbs:
  - name: alpha
    path: ../kbs/alpha
    summary: Alpha knowledge base
`))

	port := freePort(t)
	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	serverYAML := filepath.Join(cfgDir, "server.yaml")
	writeFile(t, serverYAML, fmt.Sprintf(`listen: "127.0.0.1:%d"
index_dir: ../indexes
kbs_file: ./kbs.yaml
path_mappings:
  - container_prefix: ../kbs
    host_prefix: /host/kbs
embedding:
  enabled: true
  base_url: %q
  model: fake-embed
rerank:
  enabled: true
  base_url: %q
  model: fake-rerank
  score_mode: sigmoid
  low_confidence_threshold: 0.25
`, port, inferSrv.URL, inferSrv.URL))

	// Start vela serve.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srvCmd := exec.CommandContext(ctx, velaBin, "serve", "--config", serverYAML)
	var srvLogs bytes.Buffer
	srvCmd.Stdout = &srvLogs
	srvCmd.Stderr = &srvLogs
	if err := srvCmd.Start(); err != nil {
		t.Fatalf("start vela serve: %v", err)
	}
	t.Cleanup(func() {
		_ = srvCmd.Process.Signal(syscall.SIGTERM)
		_ = srvCmd.Wait()
	})
	waitHealthy(t, baseURL)

	// 1. Server does NOT auto-sync on startup: alpha has 0 docs initially.
	out, stderr, err := runCLI(t, velaBin, "--addr", baseURL, "--json", "kbs")
	if err != nil {
		t.Fatalf("vela kbs failed: %v\nstderr=%s\nlogs=%s", err, stderr, srvLogs.String())
	}
	var kbsList []struct {
		Name     string `json:"name"`
		Summary  string `json:"summary"`
		HostPath string `json:"host_path"`
		DocCount int    `json:"doc_count"`
	}
	if err := json.Unmarshal([]byte(out), &kbsList); err != nil {
		t.Fatalf("decode kbs: %v (out=%s)", err, out)
	}
	if len(kbsList) != 1 || kbsList[0].Name != "alpha" || kbsList[0].DocCount != 0 || kbsList[0].HostPath != "/host/kbs/alpha" {
		t.Fatalf("unexpected initial kbs: %+v", kbsList)
	}

	// 2. Sync alpha via thin CLI.
	if _, stderr, err := runCLI(t, velaBin, "--addr", baseURL, "sync", "alpha"); err != nil {
		t.Fatalf("vela sync alpha failed: %v\nstderr=%s", err, stderr)
	}

	// 3. MCP lifecycle: initialize -> tools/list (5 tools) -> list_kbs -> search -> get (with attachments + inlinks).
	status, initResp := mcpCall(t, baseURL, map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params":  map[string]any{"protocolVersion": "2025-03-26"},
	})
	if status != http.StatusOK || initResp["error"] != nil {
		t.Fatalf("mcp initialize failed: status=%d resp=%v", status, initResp)
	}

	status, toolsResp := mcpCall(t, baseURL, map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/list",
	})
	if status != http.StatusOK {
		t.Fatalf("mcp tools/list status=%d", status)
	}
	tools := toolsResp["result"].(map[string]any)["tools"].([]any)
	if len(tools) != 5 {
		t.Fatalf("expected 5 MCP tools, got %d", len(tools))
	}

	// MCP list on alpha with sort=updated & limit=1 verifies slim ListItem, promoted dates, and total/count.
	status, listResp := mcpCall(t, baseURL, map[string]any{
		"jsonrpc": "2.0",
		"id":      25,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "list",
			"arguments": map[string]any{
				"kb":    "alpha",
				"sort":  "updated",
				"limit": 1,
			},
		},
	})
	if status != http.StatusOK {
		t.Fatalf("mcp list status=%d", status)
	}
	listText := listResp["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
	var mcpList struct {
		Total int `json:"total"`
		Count int `json:"count"`
		Items []struct {
			Path        string          `json:"path"`
			Created     string          `json:"created"`
			Updated     string          `json:"updated"`
			Mtime       string          `json:"mtime"`
			Frontmatter json.RawMessage `json:"frontmatter"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(listText), &mcpList); err != nil {
		t.Fatalf("decode mcp list: %v (raw=%s)", err, listText)
	}
	if mcpList.Total != 2 || mcpList.Count != 1 || len(mcpList.Items) != 1 ||
		mcpList.Items[0].Path != "sqlite.md" || mcpList.Items[0].Updated != "2026-03-01" ||
		mcpList.Items[0].Created != "2026-01-15" || mcpList.Items[0].Mtime == "" ||
		!strings.Contains(string(mcpList.Items[0].Frontmatter), `"topic":"storage"`) {
		t.Fatalf("unexpected mcp list result: %+v (raw=%s)", mcpList, listText)
	}
	if strings.Contains(listText, `"size"`) || strings.Contains(listText, `"mtime_unix_nano"`) {
		t.Fatalf("expected slim ListItem without size/mtime_unix_nano, got: %s", listText)
	}

	// CLI list with --sort updated --limit 1 in text mode displays compact date and truncation footer.
	listCLIOut, stderr, err := runCLI(t, velaBin, "--addr", baseURL, "list", "alpha", "--sort", "updated", "--limit", "1")
	if err != nil {
		t.Fatalf("vela list failed: %v\nstderr=%s", err, stderr)
	}
	if !strings.Contains(listCLIOut, "sqlite.md") || !strings.Contains(listCLIOut, "2026-03-01") || !strings.Contains(listCLIOut, "Showing 1 of 2 documents.") {
		t.Fatalf("unexpected vela list output:\n%s", listCLIOut)
	}

	// MCP search on alpha.
	status, searchResp := mcpCall(t, baseURL, map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "search",
			"arguments": map[string]any{
				"kb":       "alpha",
				"question": "harbor architecture",
			},
		},
	})
	if status != http.StatusOK {
		t.Fatalf("mcp search status=%d", status)
	}
	searchText := searchResp["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(searchText, "intro.md") {
		t.Fatalf("expected intro.md in MCP search result, got: %s", searchText)
	}

	// CLI get on intro.md verifies attachments with host path mapping & live Exists flag.
	getOut, stderr, err := runCLI(t, velaBin, "--addr", baseURL, "--json", "get", "alpha", "intro.md")
	if err != nil {
		t.Fatalf("vela get failed: %v\nstderr=%s", err, stderr)
	}
	var getRes struct {
		Attachments []struct {
			Path     string `json:"path"`
			HostPath string `json:"host_path"`
			Exists   bool   `json:"exists"`
		} `json:"attachments"`
	}
	if err := json.Unmarshal([]byte(getOut), &getRes); err != nil {
		t.Fatalf("decode get result: %v", err)
	}
	if len(getRes.Attachments) != 2 ||
		getRes.Attachments[0].HostPath != "/host/kbs/alpha/assets/diagram.png" || !getRes.Attachments[0].Exists ||
		getRes.Attachments[1].Path != "assets/missing.pdf" || getRes.Attachments[1].Exists {
		t.Fatalf("unexpected attachments: %+v", getRes.Attachments)
	}

	// 4. Hot reload: add beta and update alpha summary via `vela reload --sync`.
	writeFile(t, kbsYAML, `kbs:
  - name: alpha
    path: ../kbs/alpha
    summary: Alpha updated summary
  - name: beta
    path: ../kbs/beta
    summary: Beta knowledge base
`)
	if _, stderr, err := runCLI(t, velaBin, "--addr", baseURL, "reload", "--sync"); err != nil {
		t.Fatalf("vela reload --sync failed: %v\nstderr=%s", err, stderr)
	}

	// Verify beta was synced by reload --sync and alpha summary updated.
	out, stderr, err = runCLI(t, velaBin, "--addr", baseURL, "--json", "kbs")
	if err != nil {
		t.Fatalf("vela kbs after reload failed: %v\nstderr=%s", err, stderr)
	}
	if err := json.Unmarshal([]byte(out), &kbsList); err != nil {
		t.Fatalf("decode kbs: %v", err)
	}
	if len(kbsList) != 2 || kbsList[0].Summary != "Alpha updated summary" || kbsList[1].Name != "beta" || kbsList[1].DocCount != 1 {
		t.Fatalf("unexpected kbs after reload --sync: %+v", kbsList)
	}

	// 5. Standalone Go watcher triggers real sync on beta when a new note is written.
	watcherYAML := filepath.Join(cfgDir, "watcher.yaml")
	writeFile(t, watcherYAML, fmt.Sprintf(`defaults:
  debounce: 150ms
targets:
  - name: beta
    path: ../kbs/beta
    commands:
      - "%s --addr %s sync beta"
`, velaBin, baseURL))

	wCtx, wCancel := context.WithCancel(context.Background())
	defer wCancel()
	wCmd := exec.CommandContext(wCtx, watcherBin, "--config", watcherYAML)
	var wLogs bytes.Buffer
	wCmd.Stdout = &wLogs
	wCmd.Stderr = &wLogs
	if err := wCmd.Start(); err != nil {
		t.Fatalf("start watcher: %v", err)
	}
	t.Cleanup(func() {
		_ = wCmd.Process.Signal(syscall.SIGTERM)
		_ = wCmd.Wait()
	})
	time.Sleep(300 * time.Millisecond)

	writeFile(t, filepath.Join(kbB, "live.md"), "# Live Note\n\nCreated while watcher is running.\n")
	deadline := time.Now().Add(5 * time.Second)
	syncedLive := false
	for time.Now().Before(deadline) {
		listOut, _, err := runCLI(t, velaBin, "--addr", baseURL, "--json", "list", "beta")
		if err == nil && strings.Contains(listOut, "live.md") {
			syncedLive = true
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !syncedLive {
		t.Fatalf("watcher did not trigger beta sync in time; watcher logs:\n%s", wLogs.String())
	}
	_ = wCmd.Process.Signal(syscall.SIGTERM)
	_ = wCmd.Wait()

	// 6. Hot reload removing beta deletes beta.db synchronously.
	betaDB := filepath.Join(indexDir, "beta.db")
	if _, err := os.Stat(betaDB); err != nil {
		t.Fatalf("expected beta.db to exist before removal: %v", err)
	}
	writeFile(t, kbsYAML, `kbs:
  - name: alpha
    path: ../kbs/alpha
    summary: Alpha updated summary
`)
	if _, stderr, err := runCLI(t, velaBin, "--addr", baseURL, "reload"); err != nil {
		t.Fatalf("vela reload remove beta failed: %v\nstderr=%s", err, stderr)
	}
	if _, err := os.Stat(betaDB); !os.IsNotExist(err) {
		t.Fatalf("expected beta.db to be removed after reload, stat err=%v", err)
	}
}
