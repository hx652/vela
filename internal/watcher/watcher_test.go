package watcher_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/hx652/vela/internal/watcher"
)

// syncBuffer is a concurrency-safe buffer for capturing slog output in tests.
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

func newTestLogger() (*slog.Logger, *syncBuffer) {
	buf := &syncBuffer{}
	logger := slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	return logger, buf
}

func startRunner(t *testing.T, cfg watcher.Config, logger *slog.Logger) (context.CancelFunc, <-chan error) {
	t.Helper()

	ready := make(chan struct{})
	var once sync.Once
	runner, err := watcher.NewRunner(cfg, watcher.RunnerOptions{
		Logger: logger,
		OnReady: func() {
			once.Do(func() { close(ready) })
		},
	})
	if err != nil {
		t.Fatalf("NewRunner failed: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- runner.Run(ctx)
	}()

	select {
	case <-ready:
	case err := <-errCh:
		cancel()
		t.Fatalf("Runner exited before OnReady: %v", err)
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("timed out waiting for Runner OnReady")
	}

	t.Cleanup(func() {
		cancel()
		select {
		case err := <-errCh:
			if err != nil {
				t.Errorf("Runner.Run returned non-nil error on cleanup: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Errorf("timed out waiting for Runner.Run to exit on cleanup")
		}
	})

	return cancel, errCh
}

func waitForCondition(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out after %s waiting for: %s", timeout, desc)
}

func readLines(path string) []string {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" {
		return nil
	}
	return strings.Split(trimmed, "\n")
}

func TestLoadConfigValidAndDefaults(t *testing.T) {
	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "cfg")
	kbA := filepath.Join(cfgDir, "kb-a")
	kbB := filepath.Join(tmp, "kb-b")
	if err := os.MkdirAll(kbA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(kbB, 0o755); err != nil {
		t.Fatal(err)
	}

	yamlContent := fmt.Sprintf(`
targets:
  - name: alpha
    path: ./kb-a
    commands:
      - "echo alpha"
  - name: beta
    path: %s
    debounce: 2s
    ignore_file: ".customignore"
    commands:
      - "echo beta"
`, kbB)

	cfgPath := filepath.Join(cfgDir, "watcher.yaml")
	if err := os.WriteFile(cfgPath, []byte(yamlContent), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := watcher.LoadConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadConfig failed: %v", err)
	}

	if cfg.Defaults.Debounce != watcher.DefaultDebounce {
		t.Errorf("defaults.debounce = %v, want %v", cfg.Defaults.Debounce, watcher.DefaultDebounce)
	}
	if cfg.Defaults.IgnoreFile != watcher.DefaultIgnoreFile {
		t.Errorf("defaults.ignore_file = %q, want %q", cfg.Defaults.IgnoreFile, watcher.DefaultIgnoreFile)
	}
	if len(cfg.Targets) != 2 {
		t.Fatalf("len(targets) = %d, want 2", len(cfg.Targets))
	}

	if cfg.Targets[0].Path != kbA {
		t.Errorf("alpha.path = %q, want %q", cfg.Targets[0].Path, kbA)
	}
	if cfg.Targets[0].Debounce != watcher.DefaultDebounce {
		t.Errorf("alpha.debounce = %v, want %v", cfg.Targets[0].Debounce, watcher.DefaultDebounce)
	}
	if cfg.Targets[0].IgnoreFile != watcher.DefaultIgnoreFile {
		t.Errorf("alpha.ignore_file = %q, want %q", cfg.Targets[0].IgnoreFile, watcher.DefaultIgnoreFile)
	}

	if cfg.Targets[1].Path != kbB {
		t.Errorf("beta.path = %q, want %q", cfg.Targets[1].Path, kbB)
	}
	if cfg.Targets[1].Debounce != 2*time.Second {
		t.Errorf("beta.debounce = %v, want 2s", cfg.Targets[1].Debounce)
	}
	if cfg.Targets[1].IgnoreFile != ".customignore" {
		t.Errorf("beta.ignore_file = %q, want .customignore", cfg.Targets[1].IgnoreFile)
	}
}

func TestLoadConfigValidationErrors(t *testing.T) {
	tmp := t.TempDir()
	validDir := filepath.Join(tmp, "dir")
	if err := os.MkdirAll(validDir, 0o755); err != nil {
		t.Fatal(err)
	}
	regularFile := filepath.Join(tmp, "file.txt")
	if err := os.WriteFile(regularFile, []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		yaml string
	}{
		{
			name: "empty file",
			yaml: "",
		},
		{
			name: "unknown field",
			yaml: fmt.Sprintf("unknown_key: 1\ntargets:\n  - name: a\n    path: %s\n    commands: ['true']\n", validDir),
		},
		{
			name: "empty targets",
			yaml: "targets: []\n",
		},
		{
			name: "duplicate target names",
			yaml: fmt.Sprintf("targets:\n  - name: dup\n    path: %s\n    commands: ['true']\n  - name: dup\n    path: %s\n    commands: ['true']\n", validDir, validDir),
		},
		{
			name: "empty commands",
			yaml: fmt.Sprintf("targets:\n  - name: a\n    path: %s\n    commands: []\n", validDir),
		},
		{
			name: "blank command",
			yaml: fmt.Sprintf("targets:\n  - name: a\n    path: %s\n    commands: ['   ']\n", validDir),
		},
		{
			name: "negative defaults debounce",
			yaml: fmt.Sprintf("defaults:\n  debounce: -1s\ntargets:\n  - name: a\n    path: %s\n    commands: ['true']\n", validDir),
		},
		{
			name: "negative target debounce",
			yaml: fmt.Sprintf("targets:\n  - name: a\n    path: %s\n    debounce: -50ms\n    commands: ['true']\n", validDir),
		},
		{
			name: "missing target path",
			yaml: fmt.Sprintf("targets:\n  - name: a\n    path: %s\n    commands: ['true']\n", filepath.Join(tmp, "does-not-exist")),
		},
		{
			name: "target path is file not dir",
			yaml: fmt.Sprintf("targets:\n  - name: a\n    path: %s\n    commands: ['true']\n", regularFile),
		},
		{
			name: "trailing YAML document",
			yaml: fmt.Sprintf("targets:\n  - name: a\n    path: %s\n    commands: ['true']\n---\nextra: true\n", validDir),
		},
		{
			name: "trailing empty YAML document",
			yaml: fmt.Sprintf("targets:\n  - name: a\n    path: %s\n    commands: ['true']\n---\n", validDir),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(tmp, strings.ReplaceAll(tc.name, " ", "_")+".yaml")
			if err := os.WriteFile(p, []byte(tc.yaml), 0o644); err != nil {
				t.Fatal(err)
			}
			_, err := watcher.LoadConfig(p)
			if !errors.Is(err, watcher.ErrInvalidConfig) {
				t.Fatalf("LoadConfig(%s) error = %v, want wrapping ErrInvalidConfig", tc.name, err)
			}
		})
	}

	// Non-existent config file should return an error.
	if _, err := watcher.LoadConfig(filepath.Join(tmp, "nonexistent.yaml")); err == nil {
		t.Fatal("expected error for missing config file, got nil")
	}

	// NewRunner also validates Config directly.
	if _, err := watcher.NewRunner(watcher.Config{}, watcher.RunnerOptions{}); !errors.Is(err, watcher.ErrInvalidConfig) {
		t.Fatalf("NewRunner(empty) error = %v, want wrapping ErrInvalidConfig", err)
	}
}

func TestSymlinkedTargetRootWatched(t *testing.T) {
	tmp := t.TempDir()
	realDir := filepath.Join(tmp, "real-kb")
	nestedDir := filepath.Join(realDir, "sub")
	if err := os.MkdirAll(nestedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(tmp, "link-kb")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatal(err)
	}

	resolvedRealDir, err := filepath.EvalSymlinks(realDir)
	if err != nil {
		t.Fatal(err)
	}

	// Verify LoadConfig resolves symlinked target roots.
	cfgPath := filepath.Join(tmp, "watcher.yaml")
	yamlContent := fmt.Sprintf("targets:\n  - name: linked\n    path: %s\n    debounce: 50ms\n    commands: ['true']\n", linkDir)
	if err := os.WriteFile(cfgPath, []byte(yamlContent), 0o644); err != nil {
		t.Fatal(err)
	}
	loaded, err := watcher.LoadConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadConfig failed: %v", err)
	}
	if loaded.Targets[0].Path != resolvedRealDir {
		t.Fatalf("LoadConfig target path = %q, want resolved %q", loaded.Targets[0].Path, resolvedRealDir)
	}

	// Verify NewRunner + Run resolves symlinked target roots and watches nested dirs.
	outDir := t.TempDir()
	logFile := filepath.Join(outDir, "runs.log")
	cfg := watcher.Config{
		Targets: []watcher.TargetConfig{
			{
				Name:     "linked",
				Path:     linkDir,
				Debounce: 60 * time.Millisecond,
				Commands: []string{
					fmt.Sprintf("echo fired >> %s", logFile),
				},
			},
		},
	}
	logger, _ := newTestLogger()
	startRunner(t, cfg, logger)

	if err := os.WriteFile(filepath.Join(nestedDir, "note.md"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 3*time.Second, "event inside symlinked target root to trigger round", func() bool {
		return len(readLines(logFile)) >= 1
	})
}

func TestDebounceAndSerialExecutionAndWorkDir(t *testing.T) {
	watchDir := t.TempDir()
	outDir := t.TempDir()
	logFile := filepath.Join(outDir, "runs.log")

	cfg := watcher.Config{
		Targets: []watcher.TargetConfig{
			{
				Name:     "docs",
				Path:     watchDir,
				Debounce: 120 * time.Millisecond,
				Commands: []string{
					fmt.Sprintf("pwd >> %s && echo step1 >> %s", logFile, logFile),
					fmt.Sprintf("echo step2 >> %s", logFile),
				},
			},
		},
	}

	logger, _ := newTestLogger()
	startRunner(t, cfg, logger)

	// Burst multiple writes within the debounce window; should coalesce into one round.
	for i := 0; i < 5; i++ {
		if err := os.WriteFile(filepath.Join(watchDir, fmt.Sprintf("file%d.md", i)), []byte("hello"), 0o644); err != nil {
			t.Fatal(err)
		}
		time.Sleep(15 * time.Millisecond)
	}

	waitForCondition(t, 3*time.Second, "serial commands to complete", func() bool {
		return len(readLines(logFile)) >= 3
	})

	// Allow another debounce interval to ensure no duplicate round fired.
	time.Sleep(250 * time.Millisecond)

	lines := readLines(logFile)
	if len(lines) != 3 {
		t.Fatalf("expected 3 log lines from 1 coalesced round, got %d: %v", len(lines), lines)
	}
	if lines[0] != watchDir {
		t.Errorf("cmd.Dir = %q, want %q", lines[0], watchDir)
	}
	if lines[1] != "step1" || lines[2] != "step2" {
		t.Errorf("commands did not run serially in order: %v", lines)
	}
}

func TestMultiTargetIsolationAndFailureStopsRound(t *testing.T) {
	dirA := t.TempDir()
	dirB := t.TempDir()
	outDir := t.TempDir()
	logA := filepath.Join(outDir, "a.log")
	logB := filepath.Join(outDir, "b.log")

	cfg := watcher.Config{
		Targets: []watcher.TargetConfig{
			{
				Name:     "target-a",
				Path:     dirA,
				Debounce: 60 * time.Millisecond,
				Commands: []string{
					fmt.Sprintf("echo first-fail >> %s && exit 1", logA),
					fmt.Sprintf("echo should-not-run >> %s", logA),
				},
			},
			{
				Name:     "target-b",
				Path:     dirB,
				Debounce: 60 * time.Millisecond,
				Commands: []string{
					fmt.Sprintf("echo b-ok >> %s", logB),
				},
			},
		},
	}

	logger, logBuf := newTestLogger()
	startRunner(t, cfg, logger)

	if err := os.WriteFile(filepath.Join(dirA, "a.txt"), []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirB, "b.txt"), []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}

	waitForCondition(t, 3*time.Second, "both targets to execute", func() bool {
		return len(readLines(logA)) >= 1 && len(readLines(logB)) >= 1
	})
	time.Sleep(150 * time.Millisecond)

	linesA := readLines(logA)
	if len(linesA) != 1 || linesA[0] != "first-fail" {
		t.Errorf("target-a should stop on first failure, got lines: %v", linesA)
	}
	linesB := readLines(logB)
	if len(linesB) != 1 || linesB[0] != "b-ok" {
		t.Errorf("target-b should succeed independently, got lines: %v", linesB)
	}
	if !strings.Contains(logBuf.String(), "target command failed") {
		t.Errorf("expected error log for failed command, got logs:\n%s", logBuf.String())
	}
}

func TestDirtyFlagReschedulesAfterSuccessAndFailure(t *testing.T) {
	for _, failFirstRound := range []bool{false, true} {
		name := "after-success"
		if failFirstRound {
			name = "after-failure"
		}
		t.Run(name, func(t *testing.T) {
			watchDir := t.TempDir()
			outDir := t.TempDir()
			startedFile := filepath.Join(outDir, "started")
			releaseFile := filepath.Join(outDir, "release")
			countFile := filepath.Join(outDir, "count.log")

			exitCode := "0"
			if failFirstRound {
				exitCode = "1"
			}

			// First round touches startedFile, waits for releaseFile, logs "round", and exits with exitCode.
			// Subsequent rounds see startedFile already exists and immediately log "round" and exit 0.
			script := fmt.Sprintf(`
if [ ! -f %s ]; then
  touch %s
  while [ ! -f %s ]; do sleep 0.02; done
  echo round >> %s
  exit %s
else
  echo round >> %s
fi
`, startedFile, startedFile, releaseFile, countFile, exitCode, countFile)

			cfg := watcher.Config{
				Targets: []watcher.TargetConfig{
					{
						Name:     "dirty-test",
						Path:     watchDir,
						Debounce: 60 * time.Millisecond,
						Commands: []string{script},
					},
				},
			}

			logger, _ := newTestLogger()
			startRunner(t, cfg, logger)

			// Trigger round 1.
			if err := os.WriteFile(filepath.Join(watchDir, "trigger1.md"), []byte("1"), 0o644); err != nil {
				t.Fatal(err)
			}

			// Wait until round 1 is actively running.
			waitForCondition(t, 3*time.Second, "round 1 to start", func() bool {
				_, err := os.Stat(startedFile)
				return err == nil
			})

			// Emit a new event WHILE round 1 is running to set the dirty flag.
			if err := os.WriteFile(filepath.Join(watchDir, "trigger2.md"), []byte("2"), 0o644); err != nil {
				t.Fatal(err)
			}
			// Give fsnotify a moment to deliver trigger2.md to the worker before releasing round 1.
			time.Sleep(80 * time.Millisecond)

			// Release round 1.
			if err := os.WriteFile(releaseFile, []byte("go"), 0o644); err != nil {
				t.Fatal(err)
			}

			// Both round 1 and the dirty-rescheduled round 2 must run.
			waitForCondition(t, 3*time.Second, "2 rounds to complete", func() bool {
				return len(readLines(countFile)) >= 2
			})
		})
	}
}

func TestRecursiveStartupAndDynamicSubdirs(t *testing.T) {
	watchDir := t.TempDir()
	existingSub := filepath.Join(watchDir, "existing", "deep")
	if err := os.MkdirAll(existingSub, 0o755); err != nil {
		t.Fatal(err)
	}

	outDir := t.TempDir()
	logFile := filepath.Join(outDir, "runs.log")

	cfg := watcher.Config{
		Targets: []watcher.TargetConfig{
			{
				Name:     "recursive",
				Path:     watchDir,
				Debounce: 60 * time.Millisecond,
				Commands: []string{
					fmt.Sprintf("echo run >> %s", logFile),
				},
			},
		},
	}

	logger, _ := newTestLogger()
	startRunner(t, cfg, logger)

	// 1. Modify a file in an existing nested directory.
	if err := os.WriteFile(filepath.Join(existingSub, "a.md"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 3*time.Second, "existing subdir event to trigger round 1", func() bool {
		return len(readLines(logFile)) >= 1
	})

	// 2. Dynamically create a new nested directory after startup.
	newSub := filepath.Join(watchDir, "brandnew")
	if err := os.Mkdir(newSub, 0o755); err != nil {
		t.Fatal(err)
	}
	// Wait for the mkdir event round to settle.
	waitForCondition(t, 3*time.Second, "mkdir event to trigger round 2", func() bool {
		return len(readLines(logFile)) >= 2
	})
	beforeCount := len(readLines(logFile))

	// 3. Write a file inside the newly created directory; must trigger a new round.
	if err := os.WriteFile(filepath.Join(newSub, "inside.md"), []byte("b"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 3*time.Second, "file in dynamically watched subdir to trigger round", func() bool {
		return len(readLines(logFile)) > beforeCount
	})
}

func TestIgnoreRulesAndDynamicReloadAndInvalidSyntax(t *testing.T) {
	watchDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(watchDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(watchDir, ".hidden"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(watchDir, "build"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(watchDir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}

	ignorePath := filepath.Join(watchDir, ".watchignore")
	initialRules := `
# comment line
*.tmp
/rootonly.txt
build/
`
	if err := os.WriteFile(ignorePath, []byte(initialRules), 0o644); err != nil {
		t.Fatal(err)
	}

	outDir := t.TempDir()
	logFile := filepath.Join(outDir, "runs.log")

	cfg := watcher.Config{
		Targets: []watcher.TargetConfig{
			{
				Name:     "ignore-test",
				Path:     watchDir,
				Debounce: 60 * time.Millisecond,
				Commands: []string{
					fmt.Sprintf("echo run >> %s", logFile),
				},
			},
		},
	}

	logger, logBuf := newTestLogger()
	startRunner(t, cfg, logger)

	// Write ignored files: .git, .hidden, *.tmp, /rootonly.txt, build/out.txt.
	ignoredFiles := []string{
		filepath.Join(watchDir, ".git", "index"),
		filepath.Join(watchDir, ".hidden", "secret.md"),
		filepath.Join(watchDir, "scratch.tmp"),
		filepath.Join(watchDir, "sub", "nested.tmp"),
		filepath.Join(watchDir, "rootonly.txt"),
		filepath.Join(watchDir, "build", "artifact.o"),
	}
	for _, p := range ignoredFiles {
		if err := os.WriteFile(p, []byte("ignored"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	time.Sleep(220 * time.Millisecond)
	if got := len(readLines(logFile)); got != 0 {
		t.Fatalf("expected 0 runs for ignored files, got %d", got)
	}

	// sub/rootonly.txt is NOT ignored because /rootonly.txt is root-anchored.
	if err := os.WriteFile(filepath.Join(watchDir, "sub", "rootonly.txt"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 3*time.Second, "non-ignored sub/rootonly.txt to trigger round", func() bool {
		return len(readLines(logFile)) == 1
	})

	// Dynamically reload .watchignore to ignore *.log as well.
	updatedRules := "*.tmp\n*.log\n"
	if err := os.WriteFile(ignorePath, []byte(updatedRules), 0o644); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 3*time.Second, "ignore rules reload log", func() bool {
		return strings.Contains(logBuf.String(), "reloaded ignore rules")
	})

	if err := os.WriteFile(filepath.Join(watchDir, "app.log"), []byte("log"), 0o644); err != nil {
		t.Fatal(err)
	}
	time.Sleep(220 * time.Millisecond)
	if got := len(readLines(logFile)); got != 1 {
		t.Fatalf("expected *.log to be ignored after reload, got %d runs", got)
	}

	// Write invalid syntax to .watchignore; must log error and keep prior rules (*.log still ignored).
	if err := os.WriteFile(ignorePath, []byte("[unclosed-bracket\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 3*time.Second, "invalid ignore syntax error log", func() bool {
		return strings.Contains(logBuf.String(), "keeping prior rules")
	})

	if err := os.WriteFile(filepath.Join(watchDir, "still-ignored.log"), []byte("log"), 0o644); err != nil {
		t.Fatal(err)
	}
	time.Sleep(220 * time.Millisecond)
	if got := len(readLines(logFile)); got != 1 {
		t.Fatalf("expected prior rules to remain active after invalid reload, got %d runs", got)
	}

	// Normal file still triggers.
	if err := os.WriteFile(filepath.Join(watchDir, "real.md"), []byte("content"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 3*time.Second, "normal file to trigger round 2", func() bool {
		return len(readLines(logFile)) == 2
	})
}

func TestIgnoreFileBOMAndLineEndings(t *testing.T) {
	watchDir := t.TempDir()
	ignorePath := filepath.Join(watchDir, ".watchignore")
	// UTF-8 BOM + CRLF + lone CR line endings.
	raw := append([]byte{0xEF, 0xBB, 0xBF}, []byte("# comment\r\n*.bak\r*.swp\r\n")...)
	if err := os.WriteFile(ignorePath, raw, 0o644); err != nil {
		t.Fatal(err)
	}

	outDir := t.TempDir()
	logFile := filepath.Join(outDir, "runs.log")
	cfg := watcher.Config{
		Targets: []watcher.TargetConfig{
			{
				Name:     "bom-crlf",
				Path:     watchDir,
				Debounce: 60 * time.Millisecond,
				Commands: []string{fmt.Sprintf("echo run >> %s", logFile)},
			},
		},
	}

	logger, _ := newTestLogger()
	startRunner(t, cfg, logger)

	if err := os.WriteFile(filepath.Join(watchDir, "a.bak"), []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(watchDir, "b.swp"), []byte("2"), 0o644); err != nil {
		t.Fatal(err)
	}
	time.Sleep(220 * time.Millisecond)
	if got := len(readLines(logFile)); got != 0 {
		t.Fatalf("expected 0 runs for BOM/CRLF/CR ignored files, got %d", got)
	}

	if err := os.WriteFile(filepath.Join(watchDir, "keep.md"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 3*time.Second, "non-ignored file to trigger round", func() bool {
		return len(readLines(logFile)) == 1
	})
}

func TestIgnoreFileStartupFailFast(t *testing.T) {
	cases := []struct {
		name    string
		content string
	}{
		{name: "leading negation", content: "!keep.tmp\n"},
		{name: "globstar", content: "**/secret.txt\n"},
		{name: "invalid glob", content: "[unclosed\n"},
		{name: "invalid segment glob", content: "dir/[unclosed\n"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			watchDir := t.TempDir()
			if err := os.WriteFile(filepath.Join(watchDir, ".watchignore"), []byte(tc.content), 0o644); err != nil {
				t.Fatal(err)
			}
			cfg := watcher.Config{
				Targets: []watcher.TargetConfig{
					{
						Name:     "bad-ignore",
						Path:     watchDir,
						Debounce: 50 * time.Millisecond,
						Commands: []string{"true"},
					},
				},
			}
			readyCalled := false
			logger, _ := newTestLogger()
			runner, err := watcher.NewRunner(cfg, watcher.RunnerOptions{
				Logger:  logger,
				OnReady: func() { readyCalled = true },
			})
			if err != nil {
				t.Fatalf("NewRunner failed: %v", err)
			}

			err = runner.Run(context.Background())
			if err == nil {
				t.Fatalf("Runner.Run(%s) returned nil, want startup parse error", tc.name)
			}
			if readyCalled {
				t.Fatalf("OnReady should not be called when startup .watchignore fails to parse")
			}
		})
	}
}

func TestShutdownKillsProcessGroupNoOrphans(t *testing.T) {
	watchDir := t.TempDir()
	outDir := t.TempDir()
	pidFile := filepath.Join(outDir, "child.pid")

	// Spawn a background child process in the same process group and wait on it.
	cmd := fmt.Sprintf("sleep 30 & echo $! > %s; wait", pidFile)

	cfg := watcher.Config{
		Targets: []watcher.TargetConfig{
			{
				Name:     "pgid-test",
				Path:     watchDir,
				Debounce: 40 * time.Millisecond,
				Commands: []string{cmd},
			},
		},
	}

	ready := make(chan struct{})
	logger, _ := newTestLogger()
	runner, err := watcher.NewRunner(cfg, watcher.RunnerOptions{
		Logger:  logger,
		OnReady: func() { close(ready) },
	})
	if err != nil {
		t.Fatalf("NewRunner failed: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- runner.Run(ctx)
	}()

	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("timed out waiting for OnReady")
	}

	if err := os.WriteFile(filepath.Join(watchDir, "go.md"), []byte("go"), 0o644); err != nil {
		cancel()
		t.Fatal(err)
	}

	// Wait for the child PID file to be written.
	var childPID int
	waitForCondition(t, 3*time.Second, "child process to write pid file", func() bool {
		lines := readLines(pidFile)
		if len(lines) == 0 {
			return false
		}
		pid, err := strconv.Atoi(strings.TrimSpace(lines[0]))
		if err != nil || pid <= 0 {
			return false
		}
		childPID = pid
		return true
	})

	// Confirm the child process is alive before cancellation.
	if err := syscall.Kill(childPID, 0); err != nil {
		cancel()
		t.Fatalf("expected child process %d to be alive before cancel, got: %v", childPID, err)
	}

	// Cancel context and verify Runner exits cleanly with nil.
	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("Runner.Run returned %v on cancel, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Runner.Run to exit on cancel")
	}

	// Verify the background child process was killed (no orphan).
	waitForCondition(t, 2*time.Second, "child process to be terminated", func() bool {
		err := syscall.Kill(childPID, 0)
		return errors.Is(err, syscall.ESRCH)
	})
}

func TestCommandCompletionKillsLingeringBackgroundChildren(t *testing.T) {
	watchDir := t.TempDir()
	outDir := t.TempDir()
	pidFile := filepath.Join(outDir, "bg.pid")
	doneFile := filepath.Join(outDir, "done")

	// Start a detached background child with stdio redirected so the shell exits
	// immediately with status 0; watcher must still kill the remaining -pgid.
	cmd1 := fmt.Sprintf("sleep 30 </dev/null >/dev/null 2>&1 & echo $! > %s", pidFile)
	cmd2 := fmt.Sprintf("echo ok > %s", doneFile)

	cfg := watcher.Config{
		Targets: []watcher.TargetConfig{
			{
				Name:     "bg-cleanup",
				Path:     watchDir,
				Debounce: 40 * time.Millisecond,
				Commands: []string{cmd1, cmd2},
			},
		},
	}

	logger, _ := newTestLogger()
	startRunner(t, cfg, logger)

	if err := os.WriteFile(filepath.Join(watchDir, "trigger.md"), []byte("go"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Wait for the entire round (both commands) to finish.
	waitForCondition(t, 3*time.Second, "round to complete", func() bool {
		_, err := os.Stat(doneFile)
		return err == nil
	})

	lines := readLines(pidFile)
	if len(lines) == 0 {
		t.Fatal("expected background child pid file to be written")
	}
	childPID, err := strconv.Atoi(strings.TrimSpace(lines[0]))
	if err != nil || childPID <= 0 {
		t.Fatalf("invalid child pid %q: %v", lines[0], err)
	}

	// Background child must be terminated after cmd1 finished, even while Runner keeps running.
	waitForCondition(t, 2*time.Second, "lingering background child to be killed", func() bool {
		err := syscall.Kill(childPID, 0)
		return errors.Is(err, syscall.ESRCH)
	})
}

func TestCommandOutputBounded(t *testing.T) {
	watchDir := t.TempDir()
	outDir := t.TempDir()
	step2File := filepath.Join(outDir, "step2.log")

	// Step 1 produces 200 KiB and succeeds (must not fail with SIGPIPE).
	// Step 2 marks that step 1 succeeded, then produces 200 KiB and fails so
	// diagnostic output is logged and must be truncated to <= 64 KiB.
	cmd1 := "dd if=/dev/zero bs=1024 count=200 2>/dev/null | tr '\\0' 'A'"
	cmd2 := fmt.Sprintf("echo ok > %s && dd if=/dev/zero bs=1024 count=200 2>/dev/null | tr '\\0' 'B' && exit 1", step2File)

	cfg := watcher.Config{
		Targets: []watcher.TargetConfig{
			{
				Name:     "bounded-out",
				Path:     watchDir,
				Debounce: 40 * time.Millisecond,
				Commands: []string{cmd1, cmd2},
			},
		},
	}

	logger, logBuf := newTestLogger()
	startRunner(t, cfg, logger)

	if err := os.WriteFile(filepath.Join(watchDir, "noisy.md"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}

	waitForCondition(t, 3*time.Second, "failed noisy command to be logged", func() bool {
		return strings.Contains(logBuf.String(), "target command failed")
	})

	if _, err := os.Stat(step2File); err != nil {
		t.Fatalf("expected noisy succeeding cmd1 to allow cmd2 to run, stat error: %v", err)
	}

	logs := logBuf.String()
	if !strings.Contains(logs, "(truncated)") {
		t.Errorf("expected truncated marker in command failure log")
	}
	// Logged output must be bounded well below the 200 KiB emitted by cmd2.
	if len(logs) > 80*1024 {
		t.Errorf("log output length = %d bytes, want bounded near 64 KiB", len(logs))
	}
}
