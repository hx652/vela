package watcher

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/fsnotify/fsnotify"
)

type fsEventWatcher interface {
	Add(name string) error
	Close() error
	EventsChan() <-chan fsnotify.Event
	ErrorsChan() <-chan error
}

type fsnotifyAdapter struct {
	*fsnotify.Watcher
}

func (a fsnotifyAdapter) EventsChan() <-chan fsnotify.Event { return a.Events }
func (a fsnotifyAdapter) ErrorsChan() <-chan error          { return a.Errors }

func defaultNewFSWatcher() (fsEventWatcher, error) {
	w, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, err
	}
	return fsnotifyAdapter{Watcher: w}, nil
}

type runnerImpl struct {
	cfg        Config
	logger     *slog.Logger
	onReady    func()
	newWatcher func() (fsEventWatcher, error)
}

func newRunner(cfg Config, opts RunnerOptions) (*Runner, error) {
	validated, err := normalizeAndValidateConfig(cfg, "")
	if err != nil {
		return nil, err
	}

	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}

	return &Runner{
		impl: &runnerImpl{
			cfg:        validated,
			logger:     logger,
			onReady:    opts.OnReady,
			newWatcher: defaultNewFSWatcher,
		},
	}, nil
}

func (r *runnerImpl) run(ctx context.Context) error {
	newWatcher := r.newWatcher
	if newWatcher == nil {
		newWatcher = defaultNewFSWatcher
	}
	fsWatcher, err := newWatcher()
	if err != nil {
		return fmt.Errorf("watcher: create fsnotify watcher: %w", err)
	}
	defer fsWatcher.Close()

	workers := make([]*targetWorker, len(r.cfg.Targets))
	for i, t := range r.cfg.Targets {
		ignoreFilePath := filepath.Clean(filepath.Join(t.Path, t.IgnoreFile))
		matcher, err := loadIgnoreFile(ignoreFilePath)
		if err != nil {
			return fmt.Errorf("watcher: load ignore file %q for target %q: %w", ignoreFilePath, t.Name, err)
		}
		workers[i] = &targetWorker{
			cfg:            t,
			ignoreFilePath: ignoreFilePath,
			matcher:        matcher,
			notifyCh:       make(chan struct{}, 1),
			logger:         r.logger,
		}
	}

	// Register initial recursive watches across all configured targets.
	for _, w := range workers {
		if err := r.registerInitialWatches(fsWatcher, w); err != nil {
			return fmt.Errorf("watcher: register watches for target %q (%s): %w", w.cfg.Name, w.cfg.Path, err)
		}
	}

	workerCtx, cancelWorkers := context.WithCancel(ctx)
	defer cancelWorkers()

	var wg sync.WaitGroup
	wg.Add(len(workers))
	for _, w := range workers {
		go func(w *targetWorker) {
			defer wg.Done()
			w.run(workerCtx)
		}(w)
	}

	if r.onReady != nil {
		r.onReady()
	}

	for {
		select {
		case <-ctx.Done():
			cancelWorkers()
			wg.Wait()
			return nil
		case event, ok := <-fsWatcher.EventsChan():
			if !ok {
				cancelWorkers()
				wg.Wait()
				return nil
			}
			r.handleEvent(fsWatcher, workers, event)
		case err, ok := <-fsWatcher.ErrorsChan():
			if !ok {
				cancelWorkers()
				wg.Wait()
				return nil
			}
			if errors.Is(err, fsnotify.ErrEventOverflow) {
				r.handleOverflow(fsWatcher, workers)
				continue
			}
			r.logger.Error("watcher fsnotify error", "err", err)
		}
	}
}

func (r *runnerImpl) handleOverflow(fsWatcher fsEventWatcher, workers []*targetWorker) {
	r.logger.Warn("fsnotify event queue overflow; reconciling watches and marking targets dirty",
		"targets", len(workers),
	)
	for _, w := range workers {
		if newMatcher, err := loadIgnoreFile(w.ignoreFilePath); err != nil {
			r.logger.Error("failed to reload ignore file during overflow recovery; keeping prior rules",
				"target", w.cfg.Name,
				"path", w.ignoreFilePath,
				"err", err,
			)
		} else {
			w.matcher = newMatcher
		}
		r.watchSubtreeBestEffort(fsWatcher, w, w.cfg.Path)
		w.notify()
	}
}

func (r *runnerImpl) registerInitialWatches(fsWatcher fsEventWatcher, w *targetWorker) error {
	return filepath.WalkDir(w.cfg.Path, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			return nil
		}
		if p != w.cfg.Path {
			rel, relErr := filepath.Rel(w.cfg.Path, p)
			if relErr != nil {
				return relErr
			}
			if w.matcher.Match(rel, true) {
				return filepath.SkipDir
			}
		}
		return fsWatcher.Add(p)
	})
}

func (r *runnerImpl) watchSubtreeBestEffort(fsWatcher fsEventWatcher, w *targetWorker, root string) {
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if !os.IsNotExist(err) {
				r.logger.Warn("failed to walk directory for dynamic watch", "target", w.cfg.Name, "path", p, "err", err)
			}
			return nil
		}
		if !d.IsDir() {
			return nil
		}
		if p != w.cfg.Path {
			rel, relErr := filepath.Rel(w.cfg.Path, p)
			if relErr != nil {
				return nil
			}
			if w.matcher.Match(rel, true) {
				return filepath.SkipDir
			}
		}
		if addErr := fsWatcher.Add(p); addErr != nil && !os.IsNotExist(addErr) {
			r.logger.Warn("failed to add dynamic watch", "target", w.cfg.Name, "path", p, "err", addErr)
		}
		return nil
	})
}

func (r *runnerImpl) handleEvent(fsWatcher fsEventWatcher, workers []*targetWorker, event fsnotify.Event) {
	// Ignore pure Chmod events to avoid spurious command rounds.
	if event.Op&(fsnotify.Create|fsnotify.Write|fsnotify.Remove|fsnotify.Rename) == 0 {
		return
	}

	eventPath := filepath.Clean(event.Name)

	for _, w := range workers {
		if !isPathWithin(w.cfg.Path, eventPath) {
			continue
		}

		if eventPath == w.ignoreFilePath {
			r.reloadIgnoreFile(fsWatcher, w)
			continue
		}

		rel, err := filepath.Rel(w.cfg.Path, eventPath)
		if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
			continue
		}

		info, statErr := os.Stat(eventPath)
		isDir := statErr == nil && info.IsDir()

		if w.matcher.Match(rel, isDir) {
			continue
		}

		if event.Has(fsnotify.Create) && isDir {
			r.watchSubtreeBestEffort(fsWatcher, w, eventPath)
		}

		w.notify()
	}
}

func (r *runnerImpl) reloadIgnoreFile(fsWatcher fsEventWatcher, w *targetWorker) {
	newMatcher, err := loadIgnoreFile(w.ignoreFilePath)
	if err != nil {
		r.logger.Error("failed to reload ignore file; keeping prior rules",
			"target", w.cfg.Name,
			"path", w.ignoreFilePath,
			"err", err,
		)
		return
	}
	w.matcher = newMatcher
	r.logger.Info("reloaded ignore rules", "target", w.cfg.Name, "path", w.ignoreFilePath)
	// Watch any directories that may have been un-ignored by the new rules.
	r.watchSubtreeBestEffort(fsWatcher, w, w.cfg.Path)
}

func isPathWithin(root, p string) bool {
	if p == root {
		return true
	}
	sep := string(filepath.Separator)
	if root == sep {
		return strings.HasPrefix(p, sep)
	}
	return strings.HasPrefix(p, root+sep)
}

type targetWorker struct {
	cfg            TargetConfig
	ignoreFilePath string
	matcher        *ignoreMatcher
	notifyCh       chan struct{}
	logger         *slog.Logger
}

func (w *targetWorker) notify() {
	select {
	case w.notifyCh <- struct{}{}:
	default:
	}
}

func (w *targetWorker) run(ctx context.Context) {
	var timer *time.Timer
	var timerCh <-chan time.Time

	stopTimer := func() {
		if timer == nil {
			return
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer = nil
		timerCh = nil
	}

	resetTimer := func() {
		if timer == nil {
			timer = time.NewTimer(w.cfg.Debounce)
		} else {
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(w.cfg.Debounce)
		}
		timerCh = timer.C
	}

	defer stopTimer()

	for {
		select {
		case <-ctx.Done():
			return
		case <-w.notifyCh:
			resetTimer()
		case <-timerCh:
			timer = nil
			timerCh = nil

			if ctx.Err() != nil {
				return
			}

			w.runRound(ctx)

			if ctx.Err() != nil {
				return
			}

			// If any non-ignored event arrived while this round was running,
			// schedule another debounced round (even if the round failed).
			select {
			case <-w.notifyCh:
				resetTimer()
			default:
			}
		}
	}
}

const maxCommandOutputBytes = 64 * 1024

type limitedBuffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func newLimitedBuffer(limit int) *limitedBuffer {
	return &limitedBuffer{limit: limit}
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	rem := b.limit - b.buf.Len()
	if rem > 0 {
		if len(p) > rem {
			b.buf.Write(p[:rem])
			b.truncated = true
		} else {
			b.buf.Write(p)
		}
	} else if len(p) > 0 {
		b.truncated = true
	}
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	s := strings.TrimSpace(b.buf.String())
	if b.truncated {
		if s != "" {
			return s + " ... (truncated)"
		}
		return "... (truncated)"
	}
	return s
}

func killProcessGroup(pgid int) error {
	if pgid <= 0 {
		return nil
	}
	err := syscall.Kill(-pgid, syscall.SIGKILL)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}

func (w *targetWorker) runRound(ctx context.Context) {
	for _, command := range w.cfg.Commands {
		if ctx.Err() != nil {
			return
		}

		out := newLimitedBuffer(maxCommandOutputBytes)
		cmd := exec.CommandContext(ctx, "sh", "-c", command)
		cmd.Dir = w.cfg.Path
		cmd.Stdout = out
		cmd.Stderr = out
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Cancel = func() error {
			if cmd.Process == nil {
				return nil
			}
			// Terminate the entire process group (-pgid) to prevent orphaned child processes.
			return killProcessGroup(cmd.Process.Pid)
		}
		cmd.WaitDelay = 2 * time.Second

		if err := cmd.Start(); err != nil {
			if ctx.Err() != nil {
				w.logger.Info("target command terminated on shutdown",
					"target", w.cfg.Name,
					"command", command,
				)
				return
			}
			w.logger.Error("target command failed to start; stopping round",
				"target", w.cfg.Name,
				"command", command,
				"err", err,
			)
			return
		}

		pgid := cmd.Process.Pid
		err := cmd.Wait()
		// Terminate any remaining process-group members after each command
		// finishes so background children cannot linger.
		_ = killProcessGroup(pgid)

		if err != nil {
			if ctx.Err() != nil {
				w.logger.Info("target command terminated on shutdown",
					"target", w.cfg.Name,
					"command", command,
				)
				return
			}
			w.logger.Error("target command failed; stopping round",
				"target", w.cfg.Name,
				"command", command,
				"err", err,
				"output", out.String(),
			)
			return
		}
	}
}
