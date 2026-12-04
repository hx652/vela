package watcher

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
)

type fakeFSWatcher struct {
	mu      sync.Mutex
	watched map[string]int
	events  chan fsnotify.Event
	errors  chan error
	closed  bool
}

func newFakeFSWatcher() *fakeFSWatcher {
	return &fakeFSWatcher{
		watched: make(map[string]int),
		events:  make(chan fsnotify.Event, 16),
		errors:  make(chan error, 16),
	}
}

func (f *fakeFSWatcher) Add(name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.watched[filepath.Clean(name)]++
	return nil
}

func (f *fakeFSWatcher) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.closed {
		f.closed = true
		close(f.events)
		close(f.errors)
	}
	return nil
}

func (f *fakeFSWatcher) EventsChan() <-chan fsnotify.Event { return f.events }
func (f *fakeFSWatcher) ErrorsChan() <-chan error          { return f.errors }

func (f *fakeFSWatcher) hasWatch(path string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.watched[filepath.Clean(path)] > 0
}

func TestEventOverflowReconcilesWatchesAndMarksTargetsDirty(t *testing.T) {
	dirA := t.TempDir()
	dirB := t.TempDir()
	outDir := t.TempDir()
	logA := filepath.Join(outDir, "a.log")
	logB := filepath.Join(outDir, "b.log")

	fake := newFakeFSWatcher()
	ready := make(chan struct{})
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	runner, err := NewRunner(Config{
		Targets: []TargetConfig{
			{
				Name:     "alpha",
				Path:     dirA,
				Debounce: 50 * time.Millisecond,
				Commands: []string{fmt.Sprintf("echo a >> %s", logA)},
			},
			{
				Name:     "beta",
				Path:     dirB,
				Debounce: 50 * time.Millisecond,
				Commands: []string{fmt.Sprintf("echo b >> %s", logB)},
			},
		},
	}, RunnerOptions{
		Logger:  logger,
		OnReady: func() { close(ready) },
	})
	if err != nil {
		t.Fatalf("NewRunner failed: %v", err)
	}
	runner.impl.newWatcher = func() (fsEventWatcher, error) {
		return fake, nil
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
		t.Fatal("timed out waiting for OnReady")
	}

	defer func() {
		cancel()
		select {
		case err := <-errCh:
			if err != nil {
				t.Errorf("Runner.Run returned error on cancel: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Errorf("timed out waiting for Runner.Run to exit")
		}
	}()

	// Create a new subdirectory while simulating dropped fsnotify events.
	missedDir := filepath.Join(dirA, "created-during-overflow", "nested")
	if err := os.MkdirAll(missedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if fake.hasWatch(missedDir) {
		t.Fatalf("expected %s not to be watched before overflow recovery", missedDir)
	}

	// Inject queue overflow error.
	fake.errors <- fsnotify.ErrEventOverflow

	// Both targets should be marked dirty and run a debounced round, and the
	// missed subdirectory should be re-registered on the watcher.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		aData, _ := os.ReadFile(logA)
		bData, _ := os.ReadFile(logB)
		if strings.TrimSpace(string(aData)) == "a" &&
			strings.TrimSpace(string(bData)) == "b" &&
			fake.hasWatch(missedDir) {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("overflow recovery incomplete: hasWatch(%s)=%v", missedDir, fake.hasWatch(missedDir))
}
