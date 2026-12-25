package transport_test

import (
	"context"
	"sync"

	"github.com/hx652/vela/internal/harbor"
	"github.com/hx652/vela/internal/transport"
)

type fakeService struct {
	mu sync.Mutex

	listKBsFn func() []harbor.KBSummary
	healthFn  func(ctx context.Context) harbor.HealthResult
	reloadFn  func(ctx context.Context) (*harbor.ReloadReport, error)
	getMetaFn func(ctx context.Context, kbName string) (harbor.GetMetaResult, error)
	listFn    func(ctx context.Context, kbName string, req harbor.ListRequest) (harbor.ListResult, error)
	searchFn  func(ctx context.Context, kbName string, req harbor.SearchRequest) (harbor.SearchResult, error)
	getFn     func(ctx context.Context, kbName string, req harbor.GetRequest) (harbor.GetResult, error)
	statusFn  func(ctx context.Context, kbName string) (harbor.StatusResult, error)
	syncFn    func(ctx context.Context, kbName string, opts harbor.SyncOptions) (harbor.SyncResult, error)
}

var _ transport.Service = (*fakeService)(nil)

func (f *fakeService) ListKBs() []harbor.KBSummary {
	f.mu.Lock()
	fn := f.listKBsFn
	f.mu.Unlock()
	if fn != nil {
		return fn()
	}
	return []harbor.KBSummary{}
}

func (f *fakeService) Health(ctx context.Context) harbor.HealthResult {
	f.mu.Lock()
	fn := f.healthFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx)
	}
	return harbor.HealthResult{Status: "ok", KBCount: 1}
}

func (f *fakeService) Reload(ctx context.Context) (*harbor.ReloadReport, error) {
	f.mu.Lock()
	fn := f.reloadFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx)
	}
	return &harbor.ReloadReport{
		Added:               []string{},
		Updated:             []string{},
		Removed:             []string{},
		Unchanged:           []string{"docs"},
		ContentScopeChanged: []string{},
	}, nil
}

func (f *fakeService) GetMeta(ctx context.Context, kbName string) (harbor.GetMetaResult, error) {
	f.mu.Lock()
	fn := f.getMetaFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, kbName)
	}
	return harbor.GetMetaResult{KB: kbName, Files: []harbor.MetaFile{}}, nil
}

func (f *fakeService) List(ctx context.Context, kbName string, req harbor.ListRequest) (harbor.ListResult, error) {
	f.mu.Lock()
	fn := f.listFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, kbName, req)
	}
	return harbor.ListResult{KB: kbName, Total: 0, Count: 0, Items: []harbor.ListItem{}}, nil
}

func (f *fakeService) Search(ctx context.Context, kbName string, req harbor.SearchRequest) (harbor.SearchResult, error) {
	f.mu.Lock()
	fn := f.searchFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, kbName, req)
	}
	return harbor.SearchResult{KB: kbName, Hits: []harbor.Hit{}}, nil
}

func (f *fakeService) Get(ctx context.Context, kbName string, req harbor.GetRequest) (harbor.GetResult, error) {
	f.mu.Lock()
	fn := f.getFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, kbName, req)
	}
	return harbor.GetResult{KB: kbName, Path: req.Path}, nil
}

func (f *fakeService) Status(ctx context.Context, kbName string) (harbor.StatusResult, error) {
	f.mu.Lock()
	fn := f.statusFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, kbName)
	}
	var res harbor.StatusResult
	res.KB = kbName
	return res, nil
}

func (f *fakeService) Sync(ctx context.Context, kbName string, opts harbor.SyncOptions) (harbor.SyncResult, error) {
	f.mu.Lock()
	fn := f.syncFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, kbName, opts)
	}
	return harbor.SyncResult{KB: kbName, FullReembed: opts.Full}, nil
}

func intPtr(v int) *int {
	return &v
}
