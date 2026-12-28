package infer_test

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hx652/vela/internal/infer"
)

func TestCoordinateFingerprint_LengthPrefixedCollisionResistance(t *testing.T) {
	a := infer.CoordinateFingerprint("a|b", "c")
	b := infer.CoordinateFingerprint("a", "b|c")
	if a == "" || b == "" {
		t.Fatalf("fingerprints must be non-empty")
	}
	if a == b {
		t.Errorf("delimiter collision: %q == %q", a, b)
	}

	c := infer.CoordinateFingerprint("a:b", "c")
	d := infer.CoordinateFingerprint("a", "b:c")
	if c == d {
		t.Errorf("colon collision: %q == %q", c, d)
	}

	if infer.CoordinateFingerprint("ab", "") == infer.CoordinateFingerprint("a", "b") {
		t.Errorf("boundary collision between (ab, '') and (a, b)")
	}
	if infer.CoordinateFingerprint("x", "y") != infer.CoordinateFingerprint("x", "y") {
		t.Errorf("CoordinateFingerprint not deterministic")
	}
}

func TestDisabledClients(t *testing.T) {
	ctx := context.Background()

	emb, err := infer.NewHTTPEmbedder(infer.EmbedderOptions{Enabled: false})
	if err != nil {
		t.Fatalf("NewHTTPEmbedder disabled: %v", err)
	}
	if emb.Enabled() {
		t.Errorf("Embedder.Enabled() = true, want false")
	}
	if fp := emb.Fingerprint(); fp != "" {
		t.Errorf("disabled Embedder.Fingerprint() = %q, want empty", fp)
	}
	if _, err := emb.EmbedQuery(ctx, "hello"); !errors.Is(err, infer.ErrDisabled) {
		t.Errorf("EmbedQuery disabled err = %v, want ErrDisabled", err)
	}
	if _, err := emb.EmbedBatch(ctx, []string{"a"}); !errors.Is(err, infer.ErrDisabled) {
		t.Errorf("EmbedBatch disabled err = %v, want ErrDisabled", err)
	}
	if hs := emb.Health(ctx); hs.Enabled || hs.Healthy {
		t.Errorf("disabled Embedder.Health = %+v", hs)
	}

	rr, err := infer.NewHTTPReranker(infer.RerankerOptions{Enabled: false})
	if err != nil {
		t.Fatalf("NewHTTPReranker disabled: %v", err)
	}
	if rr.Enabled() {
		t.Errorf("Reranker.Enabled() = true, want false")
	}
	if _, err := rr.Rerank(ctx, "q", []string{"d"}); !errors.Is(err, infer.ErrDisabled) {
		t.Errorf("Rerank disabled err = %v, want ErrDisabled", err)
	}
	if hs := rr.Health(ctx); hs.Enabled || hs.Healthy {
		t.Errorf("disabled Reranker.Health = %+v", hs)
	}
}

func TestConstructors_InvalidConfig(t *testing.T) {
	embCases := []struct {
		name string
		opts infer.EmbedderOptions
	}{
		{"missing base_url", infer.EmbedderOptions{Enabled: true, Model: "m"}},
		{"invalid scheme", infer.EmbedderOptions{Enabled: true, BaseURL: "ftp://x", Model: "m"}},
		{"missing model", infer.EmbedderOptions{Enabled: true, BaseURL: "http://127.0.0.1:8080"}},
		{"negative timeout", infer.EmbedderOptions{Enabled: true, BaseURL: "http://127.0.0.1:8080", Model: "m", Timeout: -time.Second}},
		{"negative max_batch_size", infer.EmbedderOptions{Enabled: true, BaseURL: "http://127.0.0.1:8080", Model: "m", MaxBatchSize: -1}},
		{"negative max_sync_concurrency", infer.EmbedderOptions{Enabled: true, BaseURL: "http://127.0.0.1:8080", Model: "m", MaxSyncConcurrency: -1}},
	}
	for _, tc := range embCases {
		t.Run("embedder/"+tc.name, func(t *testing.T) {
			if _, err := infer.NewHTTPEmbedder(tc.opts); !errors.Is(err, infer.ErrInvalidConfig) {
				t.Fatalf("NewHTTPEmbedder(%s) err = %v, want ErrInvalidConfig", tc.name, err)
			}
		})
	}

	rrCases := []struct {
		name string
		opts infer.RerankerOptions
	}{
		{"missing base_url", infer.RerankerOptions{Enabled: true, Model: "m"}},
		{"invalid scheme", infer.RerankerOptions{Enabled: true, BaseURL: "file:///tmp", Model: "m"}},
		{"missing model", infer.RerankerOptions{Enabled: true, BaseURL: "http://127.0.0.1:8080"}},
		{"negative timeout", infer.RerankerOptions{Enabled: true, BaseURL: "http://127.0.0.1:8080", Model: "m", Timeout: -time.Second}},
	}
	for _, tc := range rrCases {
		t.Run("reranker/"+tc.name, func(t *testing.T) {
			if _, err := infer.NewHTTPReranker(tc.opts); !errors.Is(err, infer.ErrInvalidConfig) {
				t.Fatalf("NewHTTPReranker(%s) err = %v, want ErrInvalidConfig", tc.name, err)
			}
		})
	}
}

func assertUnitNorm(t *testing.T, v []float32) {
	t.Helper()
	var sum float64
	for _, x := range v {
		if math.IsNaN(float64(x)) || math.IsInf(float64(x), 0) {
			t.Fatalf("non-finite component in vector: %v", v)
		}
		sum += float64(x) * float64(x)
	}
	norm := math.Sqrt(sum)
	if math.Abs(norm-1.0) > 1e-5 {
		t.Errorf("vector norm = %v, want ~1.0 (vec=%v)", norm, v)
	}
}

func TestHTTPEmbedder_ValidNormalizationOrderAndIndependentSlices(t *testing.T) {
	var authHeader atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader.Store(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`{"status":"ok","data":[]}`))
			return
		}
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)

		// Detect batch vs single input.
		if arr, ok := req["input"].([]any); ok && len(arr) == 2 {
			// Return indices out of order (1 before 0) with unnormalized vectors.
			_, _ = w.Write([]byte(`{"data":[{"index":1,"embedding":[0,5]},{"index":0,"embedding":[3,4]}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"index":0,"embedding":[3,4]}]}`))
	}))
	defer srv.Close()

	emb, err := infer.NewHTTPEmbedder(infer.EmbedderOptions{
		Enabled:            true,
		BaseURL:            srv.URL,
		Model:              "test-embed",
		APIKey:             "tok-123",
		Timeout:            5 * time.Second,
		MaxBatchSize:       8,
		MaxSyncConcurrency: 2,
	})
	if err != nil {
		t.Fatalf("NewHTTPEmbedder: %v", err)
	}
	if !emb.Enabled() || emb.Fingerprint() == "" {
		t.Fatalf("expected enabled embedder with non-empty fingerprint")
	}

	ctx := context.Background()

	// Empty batch returns nil, nil.
	emptyVecs, err := emb.EmbedBatch(ctx, nil)
	if err != nil || emptyVecs != nil {
		t.Fatalf("EmbedBatch(nil) = (%v, %v), want (nil, nil)", emptyVecs, err)
	}

	// Single query normalized: [3, 4] -> [0.6, 0.8].
	qv, err := emb.EmbedQuery(ctx, "hello")
	if err != nil {
		t.Fatalf("EmbedQuery: %v", err)
	}
	if len(qv) != 2 {
		t.Fatalf("len(qv) = %d, want 2", len(qv))
	}
	assertUnitNorm(t, qv)
	if math.Abs(float64(qv[0])-0.6) > 1e-5 || math.Abs(float64(qv[1])-0.8) > 1e-5 {
		t.Errorf("qv = %v, want [0.6 0.8]", qv)
	}
	if gotAuth, _ := authHeader.Load().(string); gotAuth != "Bearer tok-123" {
		t.Errorf("Authorization = %q, want Bearer tok-123", gotAuth)
	}

	// Batch reordered and normalized: index 0 -> [0.6, 0.8], index 1 -> [0, 1].
	bvs, err := emb.EmbedBatch(ctx, []string{"first", "second"})
	if err != nil {
		t.Fatalf("EmbedBatch: %v", err)
	}
	if len(bvs) != 2 {
		t.Fatalf("len(bvs) = %d, want 2", len(bvs))
	}
	assertUnitNorm(t, bvs[0])
	assertUnitNorm(t, bvs[1])
	if math.Abs(float64(bvs[0][0])-0.6) > 1e-5 || math.Abs(float64(bvs[1][1])-1.0) > 1e-5 {
		t.Errorf("bvs = %v, want [[0.6 0.8] [0 1]]", bvs)
	}

	// Independent returned slices: mutating bvs[0] does not affect bvs[1] or future calls.
	bvs[0][0] = 999
	qv2, err := emb.EmbedQuery(ctx, "hello")
	if err != nil {
		t.Fatalf("second EmbedQuery: %v", err)
	}
	if qv2[0] == 999 {
		t.Errorf("returned slices shared backing array across calls")
	}

	// Health probe succeeds.
	hs := emb.Health(ctx)
	if !hs.Enabled || !hs.Healthy || hs.Model != "test-embed" || hs.Error != "" {
		t.Errorf("Health = %+v, want healthy", hs)
	}
}

func TestHTTPEmbedder_InvalidResponses(t *testing.T) {
	cases := []struct {
		name  string
		body  string
		batch bool
	}{
		{"malformed JSON", `{not json`, false},
		{"missing data field", `{}`, false},
		{"null index", `{"data":[{"index":null,"embedding":[1,0]}]}`, false},
		{"missing index", `{"data":[{"embedding":[1,0]}]}`, false},
		{"null embedding", `{"data":[{"index":0,"embedding":null}]}`, false},
		{"empty vector", `{"data":[{"index":0,"embedding":[]}]}`, false},
		{"zero-norm vector", `{"data":[{"index":0,"embedding":[0,0,0]}]}`, false},
		{"float32 Inf overflow", `{"data":[{"index":0,"embedding":[1e40,1]}]}`, false},
		{"literal NaN", `{"data":[{"index":0,"embedding":[NaN,1]}]}`, false},
		{"dimension mismatch in batch", `{"data":[{"index":0,"embedding":[1,0]},{"index":1,"embedding":[1,0,0]}]}`, true},
		{"duplicate index", `{"data":[{"index":0,"embedding":[1,0]},{"index":0,"embedding":[0,1]}]}`, true},
		{"out of range index", `{"data":[{"index":0,"embedding":[1,0]},{"index":5,"embedding":[0,1]}]}`, true},
		{"missing index count", `{"data":[{"index":0,"embedding":[1,0]}]}`, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			emb, err := infer.NewHTTPEmbedder(infer.EmbedderOptions{
				Enabled: true,
				BaseURL: srv.URL,
				Model:   "m",
				Timeout: 5 * time.Second,
			})
			if err != nil {
				t.Fatal(err)
			}

			if tc.batch {
				vecs, err := emb.EmbedBatch(context.Background(), []string{"a", "b"})
				if !errors.Is(err, infer.ErrInvalidResponse) || vecs != nil {
					t.Fatalf("EmbedBatch(%s) = (%v, %v), want (nil, ErrInvalidResponse)", tc.name, vecs, err)
				}
			} else {
				vec, err := emb.EmbedQuery(context.Background(), "a")
				if !errors.Is(err, infer.ErrInvalidResponse) || vec != nil {
					t.Fatalf("EmbedQuery(%s) = (%v, %v), want (nil, ErrInvalidResponse)", tc.name, vec, err)
				}
			}
		})
	}
}

func TestHTTPEmbedder_AllOrNothingAndCrossBatchDimMismatch(t *testing.T) {
	t.Run("second batch 500 returns nil and ErrUnavailable", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := calls.Add(1)
			if n == 1 {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"data":[{"index":0,"embedding":[1,0]},{"index":1,"embedding":[0,1]}]}`))
				return
			}
			http.Error(w, "boom", http.StatusInternalServerError)
		}))
		defer srv.Close()

		emb, err := infer.NewHTTPEmbedder(infer.EmbedderOptions{
			Enabled:            true,
			BaseURL:            srv.URL,
			Model:              "m",
			MaxBatchSize:       2,
			MaxSyncConcurrency: 1,
		})
		if err != nil {
			t.Fatal(err)
		}

		vecs, err := emb.EmbedBatch(context.Background(), []string{"1", "2", "3", "4"})
		if !errors.Is(err, infer.ErrUnavailable) || vecs != nil {
			t.Fatalf("EmbedBatch partial failure = (%v, %v), want (nil, ErrUnavailable)", vecs, err)
		}
	})

	t.Run("dimension mismatch across batches returns ErrInvalidResponse", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if calls.Add(1) == 1 {
				_, _ = w.Write([]byte(`{"data":[{"index":0,"embedding":[1,0]}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"data":[{"index":0,"embedding":[1,0,0]}]}`))
		}))
		defer srv.Close()

		emb, err := infer.NewHTTPEmbedder(infer.EmbedderOptions{
			Enabled:            true,
			BaseURL:            srv.URL,
			Model:              "m",
			MaxBatchSize:       1,
			MaxSyncConcurrency: 1,
		})
		if err != nil {
			t.Fatal(err)
		}

		vecs, err := emb.EmbedBatch(context.Background(), []string{"a", "b"})
		if !errors.Is(err, infer.ErrInvalidResponse) || vecs != nil {
			t.Fatalf("cross-batch dim mismatch = (%v, %v), want (nil, ErrInvalidResponse)", vecs, err)
		}
	})
}

func TestHTTPEmbedder_ContextCancelVsClientTimeout(t *testing.T) {
	unblock := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-unblock:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(unblock)

	t.Run("caller context.Canceled preserved and not ErrUnavailable", func(t *testing.T) {
		emb, err := infer.NewHTTPEmbedder(infer.EmbedderOptions{
			Enabled: true,
			BaseURL: srv.URL,
			Model:   "m",
			Timeout: 5 * time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = emb.EmbedQuery(ctx, "hello")
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if errors.Is(err, infer.ErrUnavailable) {
			t.Fatalf("caller cancel must not be masked as ErrUnavailable: %v", err)
		}
	})

	t.Run("caller context.DeadlineExceeded preserved", func(t *testing.T) {
		emb, err := infer.NewHTTPEmbedder(infer.EmbedderOptions{
			Enabled: true,
			BaseURL: srv.URL,
			Model:   "m",
			Timeout: 5 * time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()
		_, err = emb.EmbedQuery(ctx, "hello")
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want context.DeadlineExceeded", err)
		}
		if errors.Is(err, infer.ErrUnavailable) {
			t.Fatalf("caller deadline must not be masked as ErrUnavailable: %v", err)
		}
	})

	t.Run("internal client timeout returns ErrUnavailable", func(t *testing.T) {
		emb, err := infer.NewHTTPEmbedder(infer.EmbedderOptions{
			Enabled: true,
			BaseURL: srv.URL,
			Model:   "m",
			Timeout: 40 * time.Millisecond,
		})
		if err != nil {
			t.Fatal(err)
		}

		_, err = emb.EmbedQuery(context.Background(), "hello")
		if !errors.Is(err, infer.ErrUnavailable) {
			t.Fatalf("client timeout err = %v, want ErrUnavailable", err)
		}
	})
}

func TestHTTPEmbedder_SyncConcurrencyCapDoesNotBlockEmbedQuery(t *testing.T) {
	batchEntered := make(chan struct{}, 1)
	releaseBatch := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)

		// Distinguish the blocking batch item by its text payload.
		isBatch := false
		switch v := req["input"].(type) {
		case string:
			isBatch = v == "batch-slow"
		case []any:
			if len(v) > 0 && v[0] == "batch-slow" {
				isBatch = true
			}
		}

		if isBatch {
			select {
			case batchEntered <- struct{}{}:
			default:
			}
			select {
			case <-releaseBatch:
			case <-r.Context().Done():
				return
			}
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"index":0,"embedding":[1,0]}]}`))
	}))
	defer srv.Close()

	emb, err := infer.NewHTTPEmbedder(infer.EmbedderOptions{
		Enabled:            true,
		BaseURL:            srv.URL,
		Model:              "m",
		Timeout:            5 * time.Second,
		MaxBatchSize:       1,
		MaxSyncConcurrency: 1,
	})
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = emb.EmbedBatch(context.Background(), []string{"batch-slow", "batch-2"})
	}()

	// Wait until EmbedBatch holds the sole sync concurrency slot.
	select {
	case <-batchEntered:
	case <-time.After(2 * time.Second):
		close(releaseBatch)
		t.Fatalf("EmbedBatch did not reach server in time")
	}

	// EmbedQuery must NOT be blocked by the saturated sync semaphore.
	qCtx, qCancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer qCancel()
	vec, err := emb.EmbedQuery(qCtx, "live-query")
	close(releaseBatch)
	wg.Wait()

	if err != nil {
		t.Fatalf("EmbedQuery was blocked or failed while sync semaphore full: %v", err)
	}
	assertUnitNorm(t, vec)
}

func TestHTTPReranker_ValidAndInvalidResponses(t *testing.T) {
	t.Run("valid rerank and health", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodGet {
				_, _ = w.Write([]byte(`{"status":"ok"}`))
				return
			}
			_, _ = w.Write([]byte(`{"results":[{"index":1,"relevance_score":2.5},{"index":0,"relevance_score":-1.25}]}`))
		}))
		defer srv.Close()

		rr, err := infer.NewHTTPReranker(infer.RerankerOptions{
			Enabled: true,
			BaseURL: srv.URL,
			Model:   "bge-reranker",
			Timeout: 5 * time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}

		ctx := context.Background()
		empty, err := rr.Rerank(ctx, "q", nil)
		if err != nil || empty != nil {
			t.Fatalf("Rerank(nil) = (%v, %v), want (nil, nil)", empty, err)
		}

		scores, err := rr.Rerank(ctx, "query", []string{"doc0", "doc1"})
		if err != nil {
			t.Fatalf("Rerank: %v", err)
		}
		if len(scores) != 2 {
			t.Fatalf("len(scores) = %d, want 2", len(scores))
		}
		seen := map[int]float64{}
		for _, s := range scores {
			seen[s.Index] = s.RawScore
		}
		if seen[0] != -1.25 || seen[1] != 2.5 {
			t.Errorf("unexpected scores: %+v", scores)
		}

		hs := rr.Health(ctx)
		if !hs.Enabled || !hs.Healthy || hs.Model != "bge-reranker" {
			t.Errorf("Health = %+v, want healthy", hs)
		}
	})

	invalidPayloads := []struct {
		name string
		body string
	}{
		{"malformed JSON", `{bad`},
		{"missing results", `{}`},
		{"null index", `{"results":[{"index":null,"relevance_score":0.5},{"index":1,"relevance_score":0.2}]}`},
		{"missing score", `{"results":[{"index":0},{"index":1,"relevance_score":0.2}]}`},
		{"null score", `{"results":[{"index":0,"relevance_score":null},{"index":1,"relevance_score":0.2}]}`},
		{"duplicate index", `{"results":[{"index":0,"relevance_score":0.5},{"index":0,"relevance_score":0.2}]}`},
		{"out of range index", `{"results":[{"index":0,"relevance_score":0.5},{"index":2,"relevance_score":0.2}]}`},
		{"incomplete coverage", `{"results":[{"index":0,"relevance_score":0.5}]}`},
	}

	for _, tc := range invalidPayloads {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			rr, err := infer.NewHTTPReranker(infer.RerankerOptions{
				Enabled: true,
				BaseURL: srv.URL,
				Model:   "m",
				Timeout: 5 * time.Second,
			})
			if err != nil {
				t.Fatal(err)
			}

			scores, err := rr.Rerank(context.Background(), "q", []string{"a", "b"})
			if !errors.Is(err, infer.ErrInvalidResponse) || scores != nil {
				t.Fatalf("Rerank(%s) = (%v, %v), want (nil, ErrInvalidResponse)", tc.name, scores, err)
			}
		})
	}

	t.Run("unhealthy server and HTTP 500", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		}))
		defer srv.Close()

		rr, err := infer.NewHTTPReranker(infer.RerankerOptions{
			Enabled: true,
			BaseURL: srv.URL,
			Model:   "m",
			Timeout: 5 * time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}

		if _, err := rr.Rerank(context.Background(), "q", []string{"a"}); !errors.Is(err, infer.ErrUnavailable) {
			t.Fatalf("Rerank 503 err = %v, want ErrUnavailable", err)
		}
		hs := rr.Health(context.Background())
		if !hs.Enabled || hs.Healthy || hs.Error == "" {
			t.Errorf("unhealthy Health = %+v", hs)
		}
	})
}
