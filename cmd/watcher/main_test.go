package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRunFlagsAndMissingConfig(t *testing.T) {
	var stderr bytes.Buffer

	if code := runWithContext(context.Background(), []string{"--help"}, &stderr, nil, nil); code != 0 {
		t.Errorf("--help exit code = %d, want 0", code)
	}

	stderr.Reset()
	if code := runWithContext(context.Background(), []string{"--unknown-flag"}, &stderr, nil, nil); code != 2 {
		t.Errorf("--unknown-flag exit code = %d, want 2", code)
	}

	stderr.Reset()
	if code := runWithContext(context.Background(), []string{"extra-arg"}, &stderr, nil, nil); code != 2 {
		t.Errorf("positional arg exit code = %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), "unexpected positional arguments") || !strings.Contains(stderr.String(), "Usage of watcher") {
		t.Errorf("expected usage error on stderr for positional arg, got: %q", stderr.String())
	}

	stderr.Reset()
	missing := filepath.Join(t.TempDir(), "missing.yaml")
	if code := runWithContext(context.Background(), []string{"--config", missing, "extra"}, &stderr, nil, nil); code != 2 {
		t.Errorf("--config with positional arg exit code = %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), "unexpected positional arguments") {
		t.Errorf("expected positional argument error on stderr, got: %q", stderr.String())
	}

	stderr.Reset()
	if code := runWithContext(context.Background(), []string{"--config", missing}, &stderr, nil, nil); code != 1 {
		t.Errorf("missing config exit code = %d, want 1", code)
	}
}

func TestRunValidConfigAndGracefulShutdown(t *testing.T) {
	tmp := t.TempDir()
	watchDir := filepath.Join(tmp, "kb")
	if err := os.MkdirAll(watchDir, 0o755); err != nil {
		t.Fatal(err)
	}

	cfgPath := filepath.Join(tmp, "watcher.yaml")
	content := fmt.Sprintf(`
targets:
  - name: test-kb
    path: ./kb
    debounce: 50ms
    commands:
      - "true"
`)
	if err := os.WriteFile(cfgPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan struct{})
	exitCh := make(chan int, 1)
	var stderr bytes.Buffer

	go func() {
		exitCh <- runWithContext(ctx, []string{"--config", cfgPath}, &stderr, nil, func() {
			close(ready)
		})
	}()

	select {
	case <-ready:
	case code := <-exitCh:
		cancel()
		t.Fatalf("watcher exited prematurely with code %d: %s", code, stderr.String())
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("timed out waiting for cmd/watcher to become ready")
	}

	cancel()
	select {
	case code := <-exitCh:
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr: %s)", code, stderr.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for cmd/watcher to exit")
	}
}
