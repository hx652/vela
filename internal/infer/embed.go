package infer

import (
	"context"
	"fmt"
	"math"
	"sync"
)

type httpEmbedder struct {
	enabled            bool
	http               httpClient
	endpointURL        string
	queryPrefix        string
	fingerprint        string
	maxBatchSize       int
	maxSyncConcurrency int
	syncSem            chan struct{}
}

type embeddingRequest struct {
	Model string   `json:"model"`
	Input []string `json:"input"`
}

type embeddingResponse struct {
	Data *[]*embeddingItem `json:"data"`
}

type embeddingItem struct {
	Index     *int        `json:"index"`
	Embedding *[]*float64 `json:"embedding"`
}

func newHTTPEmbedder(opts EmbedderOptions) (Embedder, error) {
	if !opts.Enabled {
		return &httpEmbedder{enabled: false}, nil
	}

	// Validate options fail-fast before constructing client state.
	hc, err := newHTTPClient(opts.BaseURL, opts.Model, opts.APIKey, opts.Timeout)
	if err != nil {
		return nil, err
	}
	if opts.MaxBatchSize < 0 {
		return nil, fmt.Errorf("%w: max_batch_size must not be negative", ErrInvalidConfig)
	}
	if opts.MaxSyncConcurrency < 0 {
		return nil, fmt.Errorf("%w: max_sync_concurrency must not be negative", ErrInvalidConfig)
	}

	maxBatchSize := opts.MaxBatchSize
	if maxBatchSize == 0 {
		maxBatchSize = defaultMaxBatchSize
	}
	maxSyncConcurrency := opts.MaxSyncConcurrency
	if maxSyncConcurrency == 0 {
		maxSyncConcurrency = defaultMaxSyncConcurrency
	}

	return &httpEmbedder{
		enabled:            true,
		http:               hc,
		endpointURL:        hc.v1Endpoint("/embeddings"),
		queryPrefix:        opts.QueryPrefix,
		fingerprint:        coordinateFingerprint("http", hc.baseURL, hc.model),
		maxBatchSize:       maxBatchSize,
		maxSyncConcurrency: maxSyncConcurrency,
		syncSem:            make(chan struct{}, maxSyncConcurrency),
	}, nil
}

func (e *httpEmbedder) Enabled() bool {
	return e.enabled
}

func (e *httpEmbedder) Fingerprint() string {
	if !e.enabled {
		return ""
	}
	return e.fingerprint
}

func (e *httpEmbedder) EmbedQuery(ctx context.Context, text string) ([]float32, error) {
	if !e.enabled {
		return nil, ErrDisabled
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// Runs outside syncSem so live search queries are never starved by sync batches.
	input := text
	if e.queryPrefix != "" {
		input = e.queryPrefix + text
	}
	vecs, err := e.embedRequest(ctx, []string{input})
	if err != nil {
		return nil, err
	}
	return vecs[0], nil
}

func (e *httpEmbedder) EmbedBatch(ctx context.Context, texts []string) ([][]float32, error) {
	if !e.enabled {
		return nil, ErrDisabled
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(texts) == 0 {
		return nil, nil
	}

	numBatches := (len(texts) + e.maxBatchSize - 1) / e.maxBatchSize
	if numBatches == 1 {
		if err := e.acquireSync(ctx); err != nil {
			return nil, err
		}
		defer e.releaseSync()
		return e.embedRequest(ctx, texts)
	}

	results := make([][]float32, len(texts))
	batchCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		mu       sync.Mutex
		firstErr error
		wg       sync.WaitGroup
	)
	recordErr := func(err error) {
		mu.Lock()
		if firstErr == nil {
			firstErr = err
			cancel()
		}
		mu.Unlock()
	}

	jobs := make(chan int, numBatches)
	for i := 0; i < numBatches; i++ {
		jobs <- i
	}
	close(jobs)

	workers := e.maxSyncConcurrency
	if workers > numBatches {
		workers = numBatches
	}
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for batchIdx := range jobs {
				if err := batchCtx.Err(); err != nil {
					return
				}
				if err := e.acquireSync(batchCtx); err != nil {
					return
				}
				start := batchIdx * e.maxBatchSize
				end := start + e.maxBatchSize
				if end > len(texts) {
					end = len(texts)
				}
				vecs, err := e.embedRequest(batchCtx, texts[start:end])
				e.releaseSync()
				if err != nil {
					recordErr(err)
					return
				}
				copy(results[start:end], vecs)
			}
		}()
	}
	wg.Wait()

	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	if firstErr != nil {
		return nil, firstErr
	}

	// Verify cross-batch dimension consistency.
	dim := len(results[0])
	for i := 1; i < len(results); i++ {
		if len(results[i]) != dim {
			return nil, fmt.Errorf("%w: inconsistent embedding dimension across batches: index %d has %d, want %d", ErrInvalidResponse, i, len(results[i]), dim)
		}
	}
	return results, nil
}

func (e *httpEmbedder) Health(ctx context.Context) HealthStatus {
	if !e.enabled {
		return HealthStatus{Enabled: false, Healthy: false}
	}
	return e.http.health(ctx)
}

func (e *httpEmbedder) acquireSync(ctx context.Context) error {
	select {
	case e.syncSem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (e *httpEmbedder) releaseSync() {
	<-e.syncSem
}

func (e *httpEmbedder) embedRequest(ctx context.Context, texts []string) ([][]float32, error) {
	body, err := e.http.postJSON(ctx, e.endpointURL, embeddingRequest{
		Model: e.http.model,
		Input: texts,
	})
	if err != nil {
		return nil, err
	}
	return decodeEmbeddingResponse(body, len(texts))
}

func decodeEmbeddingResponse(body []byte, expectedCount int) ([][]float32, error) {
	var resp embeddingResponse
	if err := decodeStrictJSON(body, &resp); err != nil {
		return nil, err
	}

	// Validate response structure, index coverage, and dimension consistency.
	if resp.Data == nil {
		return nil, fmt.Errorf("%w: missing or null data field", ErrInvalidResponse)
	}
	items := *resp.Data
	if len(items) != expectedCount {
		return nil, fmt.Errorf("%w: expected %d embeddings, got %d", ErrInvalidResponse, expectedCount, len(items))
	}

	out := make([][]float32, expectedCount)
	seen := make([]bool, expectedCount)
	dim := 0
	for i, item := range items {
		if item == nil {
			return nil, fmt.Errorf("%w: null embedding item at position %d", ErrInvalidResponse, i)
		}
		if item.Index == nil {
			return nil, fmt.Errorf("%w: missing or null index at position %d", ErrInvalidResponse, i)
		}
		if item.Embedding == nil {
			return nil, fmt.Errorf("%w: missing or null embedding at position %d", ErrInvalidResponse, i)
		}
		idx := *item.Index
		if idx < 0 || idx >= expectedCount {
			return nil, fmt.Errorf("%w: embedding index %d out of range [0, %d)", ErrInvalidResponse, idx, expectedCount)
		}
		if seen[idx] {
			return nil, fmt.Errorf("%w: duplicate embedding index %d", ErrInvalidResponse, idx)
		}
		seen[idx] = true

		vec, err := normalizeVector(*item.Embedding)
		if err != nil {
			return nil, fmt.Errorf("%w (index %d)", err, idx)
		}
		if dim == 0 {
			dim = len(vec)
		} else if len(vec) != dim {
			return nil, fmt.Errorf("%w: inconsistent embedding dimension at index %d: got %d, want %d", ErrInvalidResponse, idx, len(vec), dim)
		}
		out[idx] = vec
	}
	return out, nil
}

// normalizeVector validates non-empty, non-null, finite, non-zero input values
// and returns a freshly allocated L2-normalized float32 unit vector.
func normalizeVector(raw []*float64) ([]float32, error) {
	if len(raw) == 0 {
		return nil, fmt.Errorf("%w: empty embedding vector", ErrInvalidResponse)
	}

	// Validate elements and compute max magnitude for overflow/underflow-safe scaling.
	var maxAbs float64
	for i, v := range raw {
		if v == nil {
			return nil, fmt.Errorf("%w: null value at dimension %d", ErrInvalidResponse, i)
		}
		x := *v
		if math.IsNaN(x) || math.IsInf(x, 0) || math.Abs(x) > math.MaxFloat32 {
			return nil, fmt.Errorf("%w: non-finite value at dimension %d", ErrInvalidResponse, i)
		}
		if a := math.Abs(x); a > maxAbs {
			maxAbs = a
		}
	}
	if maxAbs == 0 {
		return nil, fmt.Errorf("%w: zero-norm embedding vector", ErrInvalidResponse)
	}

	var sumSq float64
	for _, v := range raw {
		s := *v / maxAbs
		sumSq += s * s
	}
	denom := math.Sqrt(sumSq)
	if denom == 0 || math.IsNaN(denom) || math.IsInf(denom, 0) {
		return nil, fmt.Errorf("%w: invalid embedding vector norm", ErrInvalidResponse)
	}

	out := make([]float32, len(raw))
	for i, v := range raw {
		f := float32((*v / maxAbs) / denom)
		if math.IsNaN(float64(f)) || math.IsInf(float64(f), 0) {
			return nil, fmt.Errorf("%w: non-finite normalized value at dimension %d", ErrInvalidResponse, i)
		}
		out[i] = f
	}
	return out, nil
}
