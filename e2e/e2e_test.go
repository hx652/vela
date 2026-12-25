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
	if len(tools) != 6 {
		t.Fatalf("expected 6 MCP tools, got %d", len(tools))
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

func TestEndToEndMetaFilesLifecycle(t *testing.T) {
	velaBin := buildBinary(t, "./cmd/vela", "vela")

	root := t.TempDir()
	kbsDir := filepath.Join(root, "kbs")
	kbA := filepath.Join(kbsDir, "alpha")
	cfgDir := filepath.Join(root, "config")

	writeFile(t, filepath.Join(kbA, "AGENTS.md"), "# Alpha Conventions\n\nRule tokenagentsonly.\n")
	writeFile(t, filepath.Join(kbA, "rules", "guide.md"), "# Guide Rules\n\nGuide rule.\n")
	writeFile(t, filepath.Join(kbA, "intro.md"), "# Intro\n\nLinks to [Extra](extra.md).\n")
	writeFile(t, filepath.Join(kbA, "extra.md"), "# Extra Doc\n\nUnique tokenextra.\n")

	kbsYAML := filepath.Join(cfgDir, "kbs.yaml")
	writeFile(t, kbsYAML, `kbs:
  - name: alpha
    path: ../kbs/alpha
    summary: Alpha KB with metadata
    meta_files:
      - AGENTS.md
      - rules/guide.md
`)

	port := freePort(t)
	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	serverYAML := filepath.Join(cfgDir, "server.yaml")
	writeFile(t, serverYAML, fmt.Sprintf(`listen: "127.0.0.1:%d"
index_dir: ../indexes
kbs_file: ./kbs.yaml
path_mappings:
  - container_prefix: ../kbs
    host_prefix: /host/kbs
`, port))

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

	// 1. list_kbs (MCP & CLI) exposes meta_files in declaration order.
	status, listKBsResp := mcpCall(t, baseURL, map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params":  map[string]any{"name": "list_kbs"},
	})
	if status != http.StatusOK {
		t.Fatalf("mcp list_kbs status=%d", status)
	}
	listKBsText := listKBsResp["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(listKBsText, `"meta_files":["AGENTS.md","rules/guide.md"]`) {
		t.Fatalf("expected meta_files in list_kbs, got: %s", listKBsText)
	}

	// 2. get_meta works before first sync, preserves declaration order, and maps host_path.
	status, metaResp := mcpCall(t, baseURL, map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params":  map[string]any{"name": "get_meta", "arguments": map[string]any{"kb": "alpha"}},
	})
	if status != http.StatusOK {
		t.Fatalf("mcp get_meta status=%d", status)
	}
	metaText := metaResp["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
	var metaRes struct {
		KB    string `json:"kb"`
		Files []struct {
			Path     string `json:"path"`
			HostPath string `json:"host_path"`
			Content  string `json:"content"`
		} `json:"files"`
	}
	if err := json.Unmarshal([]byte(metaText), &metaRes); err != nil {
		t.Fatalf("decode get_meta: %v (raw=%s)", err, metaText)
	}
	if len(metaRes.Files) != 2 ||
		metaRes.Files[0].Path != "AGENTS.md" || metaRes.Files[0].HostPath != "/host/kbs/alpha/AGENTS.md" ||
		metaRes.Files[1].Path != "rules/guide.md" {
		t.Fatalf("unexpected get_meta result: %+v", metaRes)
	}

	// CLI vela meta works too.
	metaCLIOut, stderr, err := runCLI(t, velaBin, "--addr", baseURL, "meta", "alpha")
	if err != nil {
		t.Fatalf("vela meta alpha failed: %v\nstderr=%s", err, stderr)
	}
	if !strings.Contains(metaCLIOut, "AGENTS.md") || !strings.Contains(metaCLIOut, "Rule tokenagentsonly.") {
		t.Fatalf("unexpected vela meta output:\n%s", metaCLIOut)
	}

	// 3. get rejects declared metadata file guiding callers to get_meta.
	status, getResp := mcpCall(t, baseURL, map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "tools/call",
		"params":  map[string]any{"name": "get", "arguments": map[string]any{"kb": "alpha", "path": "AGENTS.md"}},
	})
	if status != http.StatusOK {
		t.Fatalf("mcp get status=%d", status)
	}
	getResult := getResp["result"].(map[string]any)
	getErrText := getResult["content"].([]any)[0].(map[string]any)["text"].(string)
	if isErr, _ := getResult["isError"].(bool); !isErr || !strings.Contains(strings.ToLower(getErrText), "get_meta") {
		t.Fatalf("expected isError=true guiding to get_meta, got: %v", getResult)
	}

	// 4. Initial sync indexes content docs (intro.md, extra.md) but excludes meta_files.
	if _, stderr, err := runCLI(t, velaBin, "--addr", baseURL, "sync", "alpha"); err != nil {
		t.Fatalf("vela sync alpha failed: %v\nstderr=%s", err, stderr)
	}
	listOut, stderr, err := runCLI(t, velaBin, "--addr", baseURL, "--json", "list", "alpha")
	if err != nil {
		t.Fatalf("vela list alpha failed: %v\nstderr=%s", err, stderr)
	}
	if strings.Contains(listOut, "AGENTS.md") || strings.Contains(listOut, "rules/guide.md") || !strings.Contains(listOut, "extra.md") {
		t.Fatalf("unexpected initial list output: %s", listOut)
	}
	searchMetaOut, stderr, err := runCLI(t, velaBin, "--addr", baseURL, "--json", "search", "alpha", "tokenagentsonly")
	if err != nil {
		t.Fatalf("vela search tokenagentsonly failed: %v\nstderr=%s", err, stderr)
	}
	if strings.Contains(searchMetaOut, "AGENTS.md") {
		t.Fatalf("metadata file should be excluded from search: %s", searchMetaOut)
	}
	searchExtraOut, stderr, err := runCLI(t, velaBin, "--addr", baseURL, "--json", "search", "alpha", "tokenextra")
	if err != nil {
		t.Fatalf("vela search tokenextra failed: %v\nstderr=%s", err, stderr)
	}
	if !strings.Contains(searchExtraOut, "extra.md") {
		t.Fatalf("expected extra.md in search before promotion to meta_files: %s", searchExtraOut)
	}

	// 5. Promote extra.md into meta_files and run `vela reload --sync`.
	writeFile(t, kbsYAML, `kbs:
  - name: alpha
    path: ../kbs/alpha
    summary: Alpha KB with metadata
    meta_files:
      - AGENTS.md
      - rules/guide.md
      - extra.md
`)
	reloadOut, stderr, err := runCLI(t, velaBin, "--addr", baseURL, "--json", "reload", "--sync")
	if err != nil {
		t.Fatalf("vela reload --sync failed: %v\nstderr=%s\nlogs=%s", err, stderr, srvLogs.String())
	}
	if !strings.Contains(reloadOut, `"content_scope_changed"`) || !strings.Contains(reloadOut, `"alpha"`) {
		t.Fatalf("expected alpha in content_scope_changed, got: %s", reloadOut)
	}

	// extra.md is now excluded from list, search, and intro.md outlinks, rejected by get, and returned by get_meta.
	listOut, stderr, err = runCLI(t, velaBin, "--addr", baseURL, "--json", "list", "alpha")
	if err != nil {
		t.Fatalf("vela list after reload --sync failed: %v\nstderr=%s", err, stderr)
	}
	if strings.Contains(listOut, "extra.md") {
		t.Fatalf("expected extra.md excluded from list after reload --sync: %s", listOut)
	}
	searchExtraOut, stderr, err = runCLI(t, velaBin, "--addr", baseURL, "--json", "search", "alpha", "tokenextra")
	if err != nil {
		t.Fatalf("vela search after reload --sync failed: %v\nstderr=%s", err, stderr)
	}
	if strings.Contains(searchExtraOut, "extra.md") {
		t.Fatalf("expected extra.md excluded from search after reload --sync: %s", searchExtraOut)
	}
	if _, _, err := runCLI(t, velaBin, "--addr", baseURL, "get", "alpha", "extra.md"); err == nil {
		t.Fatalf("expected vela get alpha extra.md to fail after promoting to meta_files")
	}
	metaCLIOut, stderr, err = runCLI(t, velaBin, "--addr", baseURL, "meta", "alpha")
	if err != nil {
		t.Fatalf("vela meta alpha after reload failed: %v\nstderr=%s", err, stderr)
	}
	if !strings.Contains(metaCLIOut, "extra.md") || !strings.Contains(metaCLIOut, "Unique tokenextra.") {
		t.Fatalf("expected extra.md in vela meta after reload, got:\n%s", metaCLIOut)
	}
}
