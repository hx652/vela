package inference_test

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hx652/vela/internal/inference"
)

func TestNewEmbedClientValidationAndFingerprint(t *testing.T) {
	if _, err := inference.NewEmbedClient(inference.EmbedConfig{Model: "m"}); err == nil {
		t.Fatal("expected error for empty BaseURL")
	}
	if _, err := inference.NewEmbedClient(inference.EmbedConfig{BaseURL: "not-a-url", Model: "m"}); err == nil {
		t.Fatal("expected error for invalid BaseURL")
	}
	if _, err := inference.NewEmbedClient(inference.EmbedConfig{BaseURL: "http://localhost:8080"}); err == nil {
		t.Fatal("expected error for empty Model")
	}
	if _, err := inference.NewEmbedClient(inference.EmbedConfig{BaseURL: "http://localhost:8080", Model: "m", BatchSize: -1}); err == nil {
		t.Fatal("expected error for negative BatchSize")
	}
	if _, err := inference.NewEmbedClient(inference.EmbedConfig{BaseURL: "http://localhost:8080", Model: "m", Timeout: -time.Second}); err == nil {
		t.Fatal("expected error for negative Timeout")
	}

	c1, err := inference.NewEmbedClient(inference.EmbedConfig{
		BaseURL:     "http://localhost:8080/",
		Model:       "bge-m3",
		QueryPrefix: "query: ",
		DocPrefix:   "passage: ",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	c2, err := inference.NewEmbedClient(inference.EmbedConfig{
		BaseURL:     "http://localhost:8080",
		Model:       "bge-m3",
		QueryPrefix: "query: ",
		DocPrefix:   "passage: ",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if c1.Fingerprint() == "" || c1.Fingerprint() != c2.Fingerprint() {
		t.Fatalf("expected deterministic identical fingerprints, got %q and %q", c1.Fingerprint(), c2.Fingerprint())
	}
	if c1.ModelName() != "bge-m3" {
		t.Fatalf("ModelName() = %q, want bge-m3", c1.ModelName())
	}

	c3, err := inference.NewEmbedClient(inference.EmbedConfig{
		BaseURL:     "http://localhost:8080",
		Model:       "bge-m3",
		QueryPrefix: "search_query: ",
		DocPrefix:   "passage: ",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if c3.Fingerprint() == c1.Fingerprint() {
		t.Fatal("expected different fingerprint when QueryPrefix changes")
	}

	cCustom, err := inference.NewEmbedClient(inference.EmbedConfig{
		BaseURL:     "http://localhost:8080",
		Model:       "bge-m3",
		Fingerprint: "custom-fp-v1",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cCustom.Fingerprint() != "custom-fp-v1" {
		t.Fatalf("Fingerprint() = %q, want custom-fp-v1", cCustom.Fingerprint())
	}

	// Prefixes containing delimiter characters ('|') must not collide.
	cPipe1, err := inference.NewEmbedClient(inference.EmbedConfig{
		BaseURL:     "http://localhost:8080",
		Model:       "bge-m3",
		QueryPrefix: "a|b",
		DocPrefix:   "c",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	cPipe2, err := inference.NewEmbedClient(inference.EmbedConfig{
		BaseURL:     "http://localhost:8080",
		Model:       "bge-m3",
		QueryPrefix: "a",
		DocPrefix:   "b|c",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cPipe1.Fingerprint() == cPipe2.Fingerprint() {
		t.Fatalf("expected distinct fingerprints when '|' shifts between QueryPrefix and DocPrefix, both got %q", cPipe1.Fingerprint())
	}
}

func TestEmbedQueryAndDocumentsBatchingOrderPrefixAndNormalization(t *testing.T) {
	var calls atomic.Int32
	var receivedBatches [][]string
	var authHeader string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/embeddings" {
			http.NotFound(w, r)
			return
		}
		authHeader = r.Header.Get("Authorization")
		var req struct {
			Model string   `json:"model"`
			Input []string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if req.Model != "bge-m3" {
			http.Error(w, "unexpected model", http.StatusBadRequest)
			return
		}

		callNum := calls.Add(1)
		receivedBatches = append(receivedBatches, req.Input)

		type item struct {
			Index     int       `json:"index"`
			Embedding []float64 `json:"embedding"`
		}
		var data []item
		// Return items in reverse index order to verify reordering by index.
		for i := len(req.Input) - 1; i >= 0; i-- {
			// Produce distinct unnormalized vectors per input.
			v1 := float64(callNum)*3.0 + float64(i)
			v2 := 4.0
			data = append(data, item{
				Index:     i,
				Embedding: []float64{v1, v2},
			})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer srv.Close()

	client, err := inference.NewEmbedClient(inference.EmbedConfig{
		BaseURL:     srv.URL,
		Model:       "bge-m3",
		APIKey:      "secret-key",
		QueryPrefix: "query: ",
		DocPrefix:   "doc: ",
		BatchSize:   2,
	})
	if err != nil {
		t.Fatalf("NewEmbedClient: %v", err)
	}

	// Empty documents should make zero HTTP requests.
	emptyVecs, err := client.EmbedDocuments(context.Background(), nil)
	if err != nil || len(emptyVecs) != 0 {
		t.Fatalf("EmbedDocuments(nil) = (%v, %v), want empty, nil", emptyVecs, err)
	}
	if calls.Load() != 0 {
		t.Fatalf("expected 0 HTTP calls for empty documents, got %d", calls.Load())
	}

	// Query embedding with prefix and L2 normalization (call 1: [3, 4] -> [0.6, 0.8]).
	qVec, err := client.EmbedQuery(context.Background(), "what is vela")
	if err != nil {
		t.Fatalf("EmbedQuery: %v", err)
	}
	if authHeader != "Bearer secret-key" {
		t.Fatalf("Authorization = %q, want Bearer secret-key", authHeader)
	}
	if len(receivedBatches) != 1 || len(receivedBatches[0]) != 1 || receivedBatches[0][0] != "query: what is vela" {
		t.Fatalf("unexpected query batch: %#v", receivedBatches)
	}
	assertNormalized(t, qVec)
	if math.Abs(float64(qVec[0])-0.6) > 1e-5 || math.Abs(float64(qVec[1])-0.8) > 1e-5 {
		t.Fatalf("qVec = %v, want [0.6 0.8]", qVec)
	}

	// Document embedding: 5 docs with BatchSize=2 -> 3 sequential batches (2, 2, 1).
	docs := []string{"d0", "d1", "d2", "d3", "d4"}
	docVecs, err := client.EmbedDocuments(context.Background(), docs)
	if err != nil {
		t.Fatalf("EmbedDocuments: %v", err)
	}
	if len(docVecs) != 5 {
		t.Fatalf("len(docVecs) = %d, want 5", len(docVecs))
	}
	if len(receivedBatches) != 4 { // 1 query + 3 doc batches
		t.Fatalf("expected 4 total calls, got %d", len(receivedBatches))
	}
	wantDocBatches := [][]string{
		{"doc: d0", "doc: d1"},
		{"doc: d2", "doc: d3"},
		{"doc: d4"},
	}
	for i, want := range wantDocBatches {
		got := receivedBatches[i+1]
		if len(got) != len(want) {
			t.Fatalf("batch %d len = %d, want %d", i, len(got), len(want))
		}
		for j := range want {
			if got[j] != want[j] {
				t.Fatalf("batch %d[%d] = %q, want %q", i, j, got[j], want[j])
			}
		}
	}

	// Verify index reordering and L2 normalization on batch 1 (call 2: i=0 -> [6,4], i=1 -> [7,4]).
	for i, v := range docVecs {
		assertNormalized(t, v)
		if i > 0 && len(v) != len(docVecs[0]) {
			t.Fatalf("inconsistent dim at %d", i)
		}
	}
	// doc 0 had larger v2/v1 ratio than doc 1 ([6,4] vs [7,4]), so docVecs[0][0] < docVecs[1][0].
	if !(docVecs[0][0] < docVecs[1][0]) {
		t.Fatalf("expected docVecs[0] to correspond to index 0 ([6,4]) and docVecs[1] to index 1 ([7,4]), got %v vs %v", docVecs[0], docVecs[1])
	}
}

func TestEmbedFailFastErrors(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
	}{
		{
			name:   "http 500",
			status: http.StatusInternalServerError,
			body:   `{"error":"server exploded"}`,
		},
		{
			name:   "invalid json with NaN",
			status: http.StatusOK,
			body:   `{"data":[{"index":0,"embedding":[1.0, NaN]}]}`,
		},
		{
			name:   "float32 overflow to Inf",
			status: http.StatusOK,
			body:   `{"data":[{"index":0,"embedding":[1e308, 1.0]}]}`,
		},
		{
			name:   "zero norm vector",
			status: http.StatusOK,
			body:   `{"data":[{"index":0,"embedding":[0, 0, 0]}]}`,
		},
		{
			name:   "empty vector",
			status: http.StatusOK,
			body:   `{"data":[{"index":0,"embedding":[]}]}`,
		},
		{
			name:   "count mismatch",
			status: http.StatusOK,
			body:   `{"data":[{"index":0,"embedding":[1, 2]},{"index":1,"embedding":[3, 4]}]}`,
		},
		{
			name:   "index out of range",
			status: http.StatusOK,
			body:   `{"data":[{"index":5,"embedding":[1, 2]}]}`,
		},
		{
			name:   "missing index",
			status: http.StatusOK,
			body:   `{"data":[{"embedding":[1, 2]}]}`,
		},
		{
			name:   "null index",
			status: http.StatusOK,
			body:   `{"data":[{"index":null,"embedding":[1, 2]}]}`,
		},
		{
			name:   "null embedding element",
			status: http.StatusOK,
			body:   `{"data":[{"index":0,"embedding":[1.0, null]}]}`,
		},
		{
			name:   "trailing json object",
			status: http.StatusOK,
			body:   `{"data":[{"index":0,"embedding":[1.0, 2.0]}]}{"extra":true}`,
		},
		{
			name:   "trailing non-json garbage",
			status: http.StatusOK,
			body:   `{"data":[{"index":0,"embedding":[1.0, 2.0]}]}garbage`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			client, err := inference.NewEmbedClient(inference.EmbedConfig{
				BaseURL:   srv.URL,
				Model:     "bge-m3",
				BatchSize: 1,
			})
			if err != nil {
				t.Fatalf("NewEmbedClient: %v", err)
			}

			// Pass 2 docs with BatchSize=1; should fail fast on batch 1 without calling batch 2.
			if _, err := client.EmbedDocuments(context.Background(), []string{"a", "b"}); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
			if calls.Load() != 1 {
				t.Fatalf("expected fail-fast after 1 batch, got %d calls", calls.Load())
			}
		})
	}

	t.Run("duplicate index", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"data":[{"index":0,"embedding":[1,0]},{"index":0,"embedding":[0,1]}]}`))
		}))
		defer srv.Close()

		client, _ := inference.NewEmbedClient(inference.EmbedConfig{BaseURL: srv.URL, Model: "m"})
		if _, err := client.EmbedDocuments(context.Background(), []string{"a", "b"}); err == nil {
			t.Fatal("expected error for duplicate index")
		}
	})
}

func TestNewRerankClientValidation(t *testing.T) {
	if _, err := inference.NewRerankClient(inference.RerankConfig{Model: "r"}); err == nil {
		t.Fatal("expected error for empty BaseURL")
	}
	if _, err := inference.NewRerankClient(inference.RerankConfig{BaseURL: "http://localhost:8080"}); err == nil {
		t.Fatal("expected error for empty Model")
	}
	if _, err := inference.NewRerankClient(inference.RerankConfig{BaseURL: "http://localhost:8080", Model: "r", ScoreMode: "softmax"}); err == nil {
		t.Fatal("expected error for unsupported ScoreMode")
	}
	if _, err := inference.NewRerankClient(inference.RerankConfig{BaseURL: "http://localhost:8080", Model: "r", Timeout: -time.Second}); err == nil {
		t.Fatal("expected error for negative Timeout")
	}

	c, err := inference.NewRerankClient(inference.RerankConfig{
		BaseURL: "http://localhost:8080",
		Model:   "bge-reranker-v2-m3",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if c.ModelName() != "bge-reranker-v2-m3" {
		t.Fatalf("ModelName() = %q, want bge-reranker-v2-m3", c.ModelName())
	}
}

func TestRerankSigmoidAndRawModes(t *testing.T) {
	var lastAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/rerank" {
			http.NotFound(w, r)
			return
		}
		lastAuth = r.Header.Get("Authorization")
		var req struct {
			Model     string   `json:"model"`
			Query     string   `json:"query"`
			Documents []string `json:"documents"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		// Return out-of-order results with raw logits (like bge-reranker-v2-m3 on llama-server).
		_ = json.NewEncoder(w).Encode(map[string]any{
			"results": []map[string]any{
				{"index": 2, "relevance_score": 2.43},
				{"index": 0, "relevance_score": -11.04},
				{"index": 1, "relevance_score": 0.0},
			},
		})
	}))
	defer srv.Close()

	// Default score mode is sigmoid.
	sigmoidClient, err := inference.NewRerankClient(inference.RerankConfig{
		BaseURL: srv.URL,
		Model:   "bge-reranker-v2-m3",
		APIKey:  "rerank-key",
	})
	if err != nil {
		t.Fatalf("NewRerankClient: %v", err)
	}

	empty, err := sigmoidClient.Rerank(context.Background(), "q", nil)
	if err != nil || len(empty) != 0 {
		t.Fatalf("Rerank(nil) = (%v, %v), want empty, nil", empty, err)
	}

	scores, err := sigmoidClient.Rerank(context.Background(), "q", []string{"d0", "d1", "d2"})
	if err != nil {
		t.Fatalf("Rerank sigmoid: %v", err)
	}
	if lastAuth != "Bearer rerank-key" {
		t.Fatalf("Authorization = %q, want Bearer rerank-key", lastAuth)
	}
	if len(scores) != 3 {
		t.Fatalf("len(scores) = %d, want 3", len(scores))
	}
	wantSigmoid := []float64{
		1.0 / (1.0 + math.Exp(11.04)),
		0.5,
		1.0 / (1.0 + math.Exp(-2.43)),
	}
	for i, want := range wantSigmoid {
		if math.Abs(scores[i]-want) > 1e-9 {
			t.Fatalf("sigmoid scores[%d] = %.12f, want %.12f", i, scores[i], want)
		}
	}

	// Raw score mode passes scores through unchanged.
	rawClient, err := inference.NewRerankClient(inference.RerankConfig{
		BaseURL:   srv.URL,
		Model:     "bge-reranker-v2-m3",
		ScoreMode: inference.ScoreModeRaw,
	})
	if err != nil {
		t.Fatalf("NewRerankClient raw: %v", err)
	}
	rawScores, err := rawClient.Rerank(context.Background(), "q", []string{"d0", "d1", "d2"})
	if err != nil {
		t.Fatalf("Rerank raw: %v", err)
	}
	wantRaw := []float64{-11.04, 0.0, 2.43}
	for i, want := range wantRaw {
		if rawScores[i] != want {
			t.Fatalf("raw scores[%d] = %v, want %v", i, rawScores[i], want)
		}
	}
}

func TestRerankFailFastErrors(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
	}{
		{
			name:   "http 503",
			status: http.StatusServiceUnavailable,
			body:   `service unavailable`,
		},
		{
			name:   "count mismatch",
			status: http.StatusOK,
			body:   `{"results":[{"index":0,"relevance_score":1.0}]}`,
		},
		{
			name:   "duplicate index",
			status: http.StatusOK,
			body:   `{"results":[{"index":0,"relevance_score":1.0},{"index":0,"relevance_score":2.0}]}`,
		},
		{
			name:   "out of range index",
			status: http.StatusOK,
			body:   `{"results":[{"index":0,"relevance_score":1.0},{"index":2,"relevance_score":2.0}]}`,
		},
		{
			name:   "invalid json NaN",
			status: http.StatusOK,
			body:   `{"results":[{"index":0,"relevance_score":NaN},{"index":1,"relevance_score":1.0}]}`,
		},
		{
			name:   "missing index",
			status: http.StatusOK,
			body:   `{"results":[{"relevance_score":1.0},{"index":1,"relevance_score":2.0}]}`,
		},
		{
			name:   "null index",
			status: http.StatusOK,
			body:   `{"results":[{"index":null,"relevance_score":1.0},{"index":1,"relevance_score":2.0}]}`,
		},
		{
			name:   "missing relevance_score",
			status: http.StatusOK,
			body:   `{"results":[{"index":0},{"index":1,"relevance_score":2.0}]}`,
		},
		{
			name:   "null relevance_score",
			status: http.StatusOK,
			body:   `{"results":[{"index":0,"relevance_score":null},{"index":1,"relevance_score":2.0}]}`,
		},
		{
			name:   "trailing json garbage",
			status: http.StatusOK,
			body:   `{"results":[{"index":0,"relevance_score":1.0},{"index":1,"relevance_score":2.0}]}extra`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			c, err := inference.NewRerankClient(inference.RerankConfig{BaseURL: srv.URL, Model: "r"})
			if err != nil {
				t.Fatalf("NewRerankClient: %v", err)
			}
			if _, err := c.Rerank(context.Background(), "q", []string{"d0", "d1"}); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}
}

func TestHealthCheckPassFallbackAndFail(t *testing.T) {
	t.Run("health endpoint 200", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/health" {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"status":"ok"}`))
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()

		ec, _ := inference.NewEmbedClient(inference.EmbedConfig{BaseURL: srv.URL, Model: "m"})
		rc, _ := inference.NewRerankClient(inference.RerankConfig{BaseURL: srv.URL, Model: "r"})

		eh := ec.HealthCheck(context.Background())
		if !eh.Enabled || !eh.Healthy || eh.Error != "" {
			t.Fatalf("unexpected embed health: %+v", eh)
		}
		rh := rc.HealthCheck(context.Background())
		if !rh.Enabled || !rh.Healthy || rh.Error != "" {
			t.Fatalf("unexpected rerank health: %+v", rh)
		}
	})

	t.Run("fallback to /v1/models when /health is 404", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/models" {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"data":[]}`))
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()

		ec, _ := inference.NewEmbedClient(inference.EmbedConfig{BaseURL: srv.URL, Model: "m"})
		h := ec.HealthCheck(context.Background())
		if !h.Enabled || !h.Healthy || h.Error != "" {
			t.Fatalf("expected healthy via /v1/models fallback, got %+v", h)
		}
	})

	t.Run("health endpoint 503 fails without fallback", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`loading model`))
		}))
		defer srv.Close()

		rc, _ := inference.NewRerankClient(inference.RerankConfig{BaseURL: srv.URL, Model: "r"})
		h := rc.HealthCheck(context.Background())
		if !h.Enabled || h.Healthy || h.Error == "" {
			t.Fatalf("expected unhealthy state, got %+v", h)
		}
	})

	t.Run("unreachable server fails", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
		url := srv.URL
		srv.Close()

		ec, _ := inference.NewEmbedClient(inference.EmbedConfig{BaseURL: url, Model: "m"})
		h := ec.HealthCheck(context.Background())
		if !h.Enabled || h.Healthy || h.Error == "" {
			t.Fatalf("expected unhealthy state for closed server, got %+v", h)
		}
	})
}

func assertNormalized(t *testing.T, v []float32) {
	t.Helper()
	var sum float64
	for _, x := range v {
		sum += float64(x) * float64(x)
	}
	norm := math.Sqrt(sum)
	if math.Abs(norm-1.0) > 1e-5 {
		t.Fatalf("vector %v is not L2-normalized: norm=%v", v, norm)
	}
}
