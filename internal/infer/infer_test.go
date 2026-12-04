package infer_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hx652/vela/internal/infer"
)

func TestNewHTTPClientOptionsAndCapabilities(t *testing.T) {
	t.Run("all disabled ignores sub-fields", func(t *testing.T) {
		c, err := infer.NewHTTPClient(infer.Options{
			EmbedEnabled:           false,
			EmbedBaseURL:           "://invalid",
			EmbedBatchSize:         -5,
			EmbedTimeout:           -time.Second,
			RerankEnabled:          false,
			RerankBaseURL:          "://invalid",
			RerankScoreMode:        "bogus",
			LowConfidenceThreshold: -1,
			RerankTimeout:          -time.Second,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		caps := c.Capabilities()
		if !caps.BM25 || caps.Embedding || caps.Rerank || caps.RerankCalibrated {
			t.Fatalf("unexpected capabilities: %+v", caps)
		}
		if caps.EmbedModel != "" || caps.RerankModel != "" || caps.LowConfidenceThreshold != 0 {
			t.Fatalf("expected empty disabled metadata, got %+v", caps)
		}
		if fp := c.VectorFingerprint(); fp != "" {
			t.Fatalf("expected empty fingerprint when disabled, got %q", fp)
		}
	})

	t.Run("defaults when enabled and unreachable at construction", func(t *testing.T) {
		c, err := infer.NewHTTPClient(infer.Options{
			EmbedEnabled:  true,
			EmbedBaseURL:  "http://127.0.0.1:1/",
			EmbedModel:    "bge-m3",
			RerankEnabled: true,
			RerankBaseURL: "http://127.0.0.1:1/",
			RerankModel:   "bge-reranker",
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		caps := c.Capabilities()
		if !caps.BM25 || !caps.Embedding || !caps.Rerank || !caps.RerankCalibrated {
			t.Fatalf("unexpected capabilities: %+v", caps)
		}
		if caps.EmbedModel != "bge-m3" || caps.RerankModel != "bge-reranker" {
			t.Fatalf("unexpected models: %+v", caps)
		}
		if caps.LowConfidenceThreshold != 0.25 {
			t.Fatalf("got threshold %v, want 0.25", caps.LowConfidenceThreshold)
		}
	})

	t.Run("raw rerank mode is not calibrated", func(t *testing.T) {
		c, err := infer.NewHTTPClient(infer.Options{
			RerankEnabled:          true,
			RerankBaseURL:          "http://127.0.0.1:1",
			RerankModel:            "reranker",
			RerankScoreMode:        "raw",
			LowConfidenceThreshold: 1.0,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		caps := c.Capabilities()
		if !caps.Rerank || caps.RerankCalibrated {
			t.Fatalf("expected uncalibrated rerank, got %+v", caps)
		}
		if caps.LowConfidenceThreshold != 1.0 {
			t.Fatalf("got threshold %v, want 1.0", caps.LowConfidenceThreshold)
		}
	})

	invalidCases := []struct {
		name string
		opts infer.Options
	}{
		{
			name: "embed missing base URL",
			opts: infer.Options{EmbedEnabled: true, EmbedModel: "m"},
		},
		{
			name: "embed invalid scheme",
			opts: infer.Options{EmbedEnabled: true, EmbedBaseURL: "ftp://localhost:8080", EmbedModel: "m"},
		},
		{
			name: "embed URL with query",
			opts: infer.Options{EmbedEnabled: true, EmbedBaseURL: "http://localhost:8080?x=1", EmbedModel: "m"},
		},
		{
			name: "embed missing model",
			opts: infer.Options{EmbedEnabled: true, EmbedBaseURL: "http://localhost:8080", EmbedModel: "   "},
		},
		{
			name: "embed negative batch size",
			opts: infer.Options{EmbedEnabled: true, EmbedBaseURL: "http://localhost:8080", EmbedModel: "m", EmbedBatchSize: -1},
		},
		{
			name: "embed negative timeout",
			opts: infer.Options{EmbedEnabled: true, EmbedBaseURL: "http://localhost:8080", EmbedModel: "m", EmbedTimeout: -time.Millisecond},
		},
		{
			name: "rerank missing base URL",
			opts: infer.Options{RerankEnabled: true, RerankModel: "r"},
		},
		{
			name: "rerank missing model",
			opts: infer.Options{RerankEnabled: true, RerankBaseURL: "http://localhost:8080"},
		},
		{
			name: "rerank invalid score mode",
			opts: infer.Options{RerankEnabled: true, RerankBaseURL: "http://localhost:8080", RerankModel: "r", RerankScoreMode: "softmax"},
		},
		{
			name: "rerank negative threshold",
			opts: infer.Options{RerankEnabled: true, RerankBaseURL: "http://localhost:8080", RerankModel: "r", LowConfidenceThreshold: -0.1},
		},
		{
			name: "rerank threshold > 1",
			opts: infer.Options{RerankEnabled: true, RerankBaseURL: "http://localhost:8080", RerankModel: "r", LowConfidenceThreshold: 1.01},
		},
		{
			name: "rerank NaN threshold",
			opts: infer.Options{RerankEnabled: true, RerankBaseURL: "http://localhost:8080", RerankModel: "r", LowConfidenceThreshold: math.NaN()},
		},
		{
			name: "rerank Inf threshold",
			opts: infer.Options{RerankEnabled: true, RerankBaseURL: "http://localhost:8080", RerankModel: "r", LowConfidenceThreshold: math.Inf(1)},
		},
		{
			name: "rerank negative timeout",
			opts: infer.Options{RerankEnabled: true, RerankBaseURL: "http://localhost:8080", RerankModel: "r", RerankTimeout: -time.Millisecond},
		},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := infer.NewHTTPClient(tc.opts)
			if !errors.Is(err, infer.ErrInvalidOptions) {
				t.Fatalf("got err %v, want ErrInvalidOptions", err)
			}
		})
	}
}

func TestVectorFingerprintLengthPrefixed(t *testing.T) {
	makeFP := func(model, qPfx, dPfx string) string {
		t.Helper()
		c, err := infer.NewHTTPClient(infer.Options{
			EmbedEnabled:        true,
			EmbedBaseURL:        "http://localhost:8080",
			EmbedModel:          model,
			EmbedQueryPrefix:    qPfx,
			EmbedDocumentPrefix: dPfx,
		})
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}
		return c.VectorFingerprint()
	}

	fp1 := makeFP("a|b", "", "")
	fp2 := makeFP("a", "b", "")
	fp3 := makeFP("a", "", "b")
	fp4 := makeFP("m", "q:", "d")
	fp5 := makeFP("m", "q", ":d")

	if fp1 == "" {
		t.Fatal("expected non-empty fingerprint")
	}
	if fp1 != makeFP("a|b", "", "") {
		t.Fatal("fingerprint is not deterministic")
	}
	seen := map[string]string{
		fp1: "fp1",
		fp2: "fp2",
		fp3: "fp3",
		fp4: "fp4",
		fp5: "fp5",
	}
	if len(seen) != 5 {
		t.Fatalf("expected 5 distinct fingerprints, got collision: %q %q %q %q %q", fp1, fp2, fp3, fp4, fp5)
	}
}

func TestEmbedDisabledAndEmpty(t *testing.T) {
	disabled, err := infer.NewHTTPClient(infer.Options{})
	if err != nil {
		t.Fatalf("NewHTTPClient: %v", err)
	}
	if _, err := disabled.Embed(context.Background(), infer.EmbedDocument, []string{"hello"}); !errors.Is(err, infer.ErrDisabled) {
		t.Fatalf("got err %v, want ErrDisabled", err)
	}

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	enabled, err := infer.NewHTTPClient(infer.Options{
		EmbedEnabled: true,
		EmbedBaseURL: srv.URL,
		EmbedModel:   "m",
	})
	if err != nil {
		t.Fatalf("NewHTTPClient: %v", err)
	}
	vecs, err := enabled.Embed(context.Background(), infer.EmbedQuery, nil)
	if err != nil {
		t.Fatalf("unexpected error for empty input: %v", err)
	}
	if len(vecs) != 0 {
		t.Fatalf("expected empty slice, got %d vectors", len(vecs))
	}
	if calls.Load() != 0 {
		t.Fatalf("expected 0 HTTP calls for empty input, got %d", calls.Load())
	}
}

func TestEmbedBatchingPrefixesOrderingAndNormalization(t *testing.T) {
	var mu sync.Mutex
	var gotInputs [][]string
	var gotAuth []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/embeddings" || r.Method != http.MethodPost {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var req struct {
			Model string   `json:"model"`
			Input []string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if req.Model != "test-embed" {
			t.Errorf("got model %q, want test-embed", req.Model)
		}

		mu.Lock()
		gotInputs = append(gotInputs, req.Input)
		gotAuth = append(gotAuth, r.Header.Get("Authorization"))
		mu.Unlock()

		// Return items in reverse index order to verify order restoration.
		type item struct {
			Index     int       `json:"index"`
			Embedding []float64 `json:"embedding"`
		}
		data := make([]item, 0, len(req.Input))
		for i := len(req.Input) - 1; i >= 0; i-- {
			// Distinguish each vector by index + 1 on the first component.
			data = append(data, item{
				Index:     i,
				Embedding: []float64{3 * float64(i+1), 4 * float64(i+1)},
			})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer srv.Close()

	c, err := infer.NewHTTPClient(infer.Options{
		EmbedEnabled:        true,
		EmbedBaseURL:        srv.URL + "/",
		EmbedModel:          "test-embed",
		EmbedAPIKey:         "secret-key",
		EmbedQueryPrefix:    "query: ",
		EmbedDocumentPrefix: "passage: ",
		EmbedBatchSize:      2,
	})
	if err != nil {
		t.Fatalf("NewHTTPClient: %v", err)
	}

	vecs, err := c.Embed(context.Background(), infer.EmbedDocument, []string{"a", "b", "c", "d", "e"})
	if err != nil {
		t.Fatalf("Embed document: %v", err)
	}
	if len(vecs) != 5 {
		t.Fatalf("got %d vectors, want 5", len(vecs))
	}
	for i, v := range vecs {
		if len(v) != 2 {
			t.Fatalf("vec[%d] len = %d, want 2", i, len(v))
		}
		if math.Abs(float64(v[0])-0.6) > 1e-5 || math.Abs(float64(v[1])-0.8) > 1e-5 {
			t.Fatalf("vec[%d] = %v, want [0.6, 0.8]", i, v)
		}
	}

	if _, err := c.Embed(context.Background(), infer.EmbedQuery, []string{"q1"}); err != nil {
		t.Fatalf("Embed query: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(gotInputs) != 4 {
		t.Fatalf("got %d requests, want 4", len(gotInputs))
	}
	wantBatches := [][]string{
		{"passage: a", "passage: b"},
		{"passage: c", "passage: d"},
		{"passage: e"},
		{"query: q1"},
	}
	for i, want := range wantBatches {
		if strings.Join(gotInputs[i], "|") != strings.Join(want, "|") {
			t.Fatalf("batch %d = %v, want %v", i, gotInputs[i], want)
		}
		if gotAuth[i] != "Bearer secret-key" {
			t.Fatalf("auth[%d] = %q, want Bearer secret-key", i, gotAuth[i])
		}
	}
}

func TestEmbedStrictValidation(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{name: "malformed json", body: `{not json`},
		{name: "trailing json object", body: `{"data":[{"index":0,"embedding":[1,0]}]}{"extra":1}`},
		{name: "trailing garbage", body: `{"data":[{"index":0,"embedding":[1,0]}]} trailing`},
		{name: "top-level null", body: `null`},
		{name: "missing data field", body: `{}`},
		{name: "null data field", body: `{"data":null}`},
		{name: "null item", body: `{"data":[null]}`},
		{name: "missing index", body: `{"data":[{"embedding":[1,0]}]}`},
		{name: "null index", body: `{"data":[{"index":null,"embedding":[1,0]}]}`},
		{name: "negative index", body: `{"data":[{"index":-1,"embedding":[1,0]}]}`},
		{name: "out of range index", body: `{"data":[{"index":1,"embedding":[1,0]}]}`},
		{name: "missing embedding", body: `{"data":[{"index":0}]}`},
		{name: "null embedding", body: `{"data":[{"index":0,"embedding":null}]}`},
		{name: "empty embedding", body: `{"data":[{"index":0,"embedding":[]}]}`},
		{name: "null element in embedding", body: `{"data":[{"index":0,"embedding":[1.0,null]}]}`},
		{name: "float32 overflow", body: `{"data":[{"index":0,"embedding":[1e300,0]}]}`},
		{name: "zero norm vector", body: `{"data":[{"index":0,"embedding":[0,0,0]}]}`},
		{name: "wrong item count", body: `{"data":[{"index":0,"embedding":[1,0]},{"index":1,"embedding":[0,1]}]}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			c, err := infer.NewHTTPClient(infer.Options{
				EmbedEnabled: true,
				EmbedBaseURL: srv.URL,
				EmbedModel:   "m",
			})
			if err != nil {
				t.Fatalf("NewHTTPClient: %v", err)
			}
			_, err = c.Embed(context.Background(), infer.EmbedDocument, []string{"x"})
			if !errors.Is(err, infer.ErrInvalidResponse) {
				t.Fatalf("got err %v, want ErrInvalidResponse", err)
			}
		})
	}

	t.Run("duplicate index", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"data":[{"index":0,"embedding":[1,0]},{"index":0,"embedding":[0,1]}]}`))
		}))
		defer srv.Close()

		c, _ := infer.NewHTTPClient(infer.Options{EmbedEnabled: true, EmbedBaseURL: srv.URL, EmbedModel: "m"})
		_, err := c.Embed(context.Background(), infer.EmbedDocument, []string{"a", "b"})
		if !errors.Is(err, infer.ErrInvalidResponse) {
			t.Fatalf("got err %v, want ErrInvalidResponse", err)
		}
	})

	t.Run("cross-batch dimension drift", func(t *testing.T) {
		var reqNum atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if reqNum.Add(1) == 1 {
				_, _ = w.Write([]byte(`{"data":[{"index":0,"embedding":[1,0,0]}]}`))
			} else {
				_, _ = w.Write([]byte(`{"data":[{"index":0,"embedding":[1,0,0,0]}]}`))
			}
		}))
		defer srv.Close()

		c, _ := infer.NewHTTPClient(infer.Options{
			EmbedEnabled:   true,
			EmbedBaseURL:   srv.URL,
			EmbedModel:     "m",
			EmbedBatchSize: 1,
		})
		_, err := c.Embed(context.Background(), infer.EmbedDocument, []string{"a", "b"})
		if !errors.Is(err, infer.ErrInvalidResponse) {
			t.Fatalf("got err %v, want ErrInvalidResponse", err)
		}
	})

	t.Run("response exceeds 64 MiB", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			chunk := make([]byte, 1<<20) // 1 MiB of spaces
			for i := range chunk {
				chunk[i] = ' '
			}
			for i := 0; i < 65; i++ {
				if _, err := w.Write(chunk); err != nil {
					return
				}
			}
		}))
		defer srv.Close()

		c, _ := infer.NewHTTPClient(infer.Options{EmbedEnabled: true, EmbedBaseURL: srv.URL, EmbedModel: "m"})
		_, err := c.Embed(context.Background(), infer.EmbedDocument, []string{"a"})
		if !errors.Is(err, infer.ErrInvalidResponse) {
			t.Fatalf("got err %v, want ErrInvalidResponse", err)
		}
	})
}

func TestErrorBodyTruncationAndStatusErrors(t *testing.T) {
	bigBody := strings.Repeat("E", 8192)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(bigBody))
	}))
	defer srv.Close()

	c, _ := infer.NewHTTPClient(infer.Options{
		EmbedEnabled:  true,
		EmbedBaseURL:  srv.URL,
		EmbedModel:    "m",
		RerankEnabled: true,
		RerankBaseURL: srv.URL,
		RerankModel:   "r",
	})

	_, err := c.Embed(context.Background(), infer.EmbedDocument, []string{"a"})
	if !errors.Is(err, infer.ErrUnavailable) {
		t.Fatalf("Embed got err %v, want ErrUnavailable", err)
	}
	if len(err.Error()) > 4096+128 {
		t.Fatalf("Embed error message not truncated: len=%d", len(err.Error()))
	}

	_, err = c.Rerank(context.Background(), "q", []string{"a"})
	if !errors.Is(err, infer.ErrUnavailable) {
		t.Fatalf("Rerank got err %v, want ErrUnavailable", err)
	}
	if len(err.Error()) > 4096+128 {
		t.Fatalf("Rerank error message not truncated: len=%d", len(err.Error()))
	}
}

func TestContextCancellationVsEndpointTimeout(t *testing.T) {
	unblock := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-unblock:
		case <-r.Context().Done():
		}
	}))
	defer func() {
		close(unblock)
		srv.Close()
	}()

	t.Run("embed caller cancel preserves context.Canceled", func(t *testing.T) {
		c, _ := infer.NewHTTPClient(infer.Options{
			EmbedEnabled: true,
			EmbedBaseURL: srv.URL,
			EmbedModel:   "m",
			EmbedTimeout: 5 * time.Second,
		})
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(30 * time.Millisecond)
			cancel()
		}()
		_, err := c.Embed(ctx, infer.EmbedDocument, []string{"a"})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("got err %v, want context.Canceled", err)
		}
		if errors.Is(err, infer.ErrUnavailable) {
			t.Fatalf("caller cancel must not wrap ErrUnavailable: %v", err)
		}
	})

	t.Run("embed caller deadline preserves context.DeadlineExceeded", func(t *testing.T) {
		c, _ := infer.NewHTTPClient(infer.Options{
			EmbedEnabled: true,
			EmbedBaseURL: srv.URL,
			EmbedModel:   "m",
			EmbedTimeout: 5 * time.Second,
		})
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()
		_, err := c.Embed(ctx, infer.EmbedDocument, []string{"a"})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("got err %v, want context.DeadlineExceeded", err)
		}
		if errors.Is(err, infer.ErrUnavailable) {
			t.Fatalf("caller deadline must not wrap ErrUnavailable: %v", err)
		}
	})

	t.Run("embed endpoint timeout returns ErrUnavailable", func(t *testing.T) {
		c, _ := infer.NewHTTPClient(infer.Options{
			EmbedEnabled: true,
			EmbedBaseURL: srv.URL,
			EmbedModel:   "m",
			EmbedTimeout: 40 * time.Millisecond,
		})
		_, err := c.Embed(context.Background(), infer.EmbedDocument, []string{"a"})
		if !errors.Is(err, infer.ErrUnavailable) {
			t.Fatalf("got err %v, want ErrUnavailable", err)
		}
	})

	t.Run("rerank caller cancel preserves context.Canceled", func(t *testing.T) {
		c, _ := infer.NewHTTPClient(infer.Options{
			RerankEnabled: true,
			RerankBaseURL: srv.URL,
			RerankModel:   "r",
			RerankTimeout: 5 * time.Second,
		})
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(30 * time.Millisecond)
			cancel()
		}()
		_, err := c.Rerank(ctx, "q", []string{"a"})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("got err %v, want context.Canceled", err)
		}
		if errors.Is(err, infer.ErrUnavailable) {
			t.Fatalf("caller cancel must not wrap ErrUnavailable: %v", err)
		}
	})

	t.Run("rerank endpoint timeout returns ErrUnavailable", func(t *testing.T) {
		c, _ := infer.NewHTTPClient(infer.Options{
			RerankEnabled: true,
			RerankBaseURL: srv.URL,
			RerankModel:   "r",
			RerankTimeout: 40 * time.Millisecond,
		})
		_, err := c.Rerank(context.Background(), "q", []string{"a"})
		if !errors.Is(err, infer.ErrUnavailable) {
			t.Fatalf("got err %v, want ErrUnavailable", err)
		}
	})
}

func TestRerankModesOrderingAndValidation(t *testing.T) {
	t.Run("disabled and empty docs", func(t *testing.T) {
		disabled, _ := infer.NewHTTPClient(infer.Options{})
		if _, err := disabled.Rerank(context.Background(), "q", []string{"d"}); !errors.Is(err, infer.ErrDisabled) {
			t.Fatalf("got err %v, want ErrDisabled", err)
		}

		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
		}))
		defer srv.Close()

		enabled, _ := infer.NewHTTPClient(infer.Options{
			RerankEnabled: true,
			RerankBaseURL: srv.URL,
			RerankModel:   "r",
		})
		scores, err := enabled.Rerank(context.Background(), "q", nil)
		if err != nil || len(scores) != 0 || calls.Load() != 0 {
			t.Fatalf("empty docs: scores=%v err=%v calls=%d", scores, err, calls.Load())
		}
	})

	t.Run("sigmoid mode handles extreme logits and restores order", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/rerank" || r.Method != http.MethodPost {
				t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			}
			if r.Header.Get("Authorization") != "Bearer rk-key" {
				t.Errorf("got auth %q", r.Header.Get("Authorization"))
			}
			_, _ = w.Write([]byte(`{"results":[
				{"index":2,"relevance_score":1000},
				{"index":0,"relevance_score":0},
				{"index":3,"relevance_score":-1000},
				{"index":1,"relevance_score":2.0}
			]}`))
		}))
		defer srv.Close()

		c, _ := infer.NewHTTPClient(infer.Options{
			RerankEnabled:   true,
			RerankBaseURL:   srv.URL,
			RerankModel:     "r",
			RerankAPIKey:    "rk-key",
			RerankScoreMode: "sigmoid",
		})
		scores, err := c.Rerank(context.Background(), "q", []string{"d0", "d1", "d2", "d3"})
		if err != nil {
			t.Fatalf("Rerank: %v", err)
		}
		want1 := 1.0 / (1.0 + math.Exp(-2.0))
		if math.Abs(scores[0]-0.5) > 1e-12 ||
			math.Abs(scores[1]-want1) > 1e-12 ||
			scores[2] != 1.0 ||
			scores[3] != 0.0 {
			t.Fatalf("unexpected sigmoid scores: %v", scores)
		}
	})

	t.Run("raw mode preserves finite scores", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"results":[{"index":1,"relevance_score":-3.5},{"index":0,"relevance_score":42.25}]}`))
		}))
		defer srv.Close()

		c, _ := infer.NewHTTPClient(infer.Options{
			RerankEnabled:   true,
			RerankBaseURL:   srv.URL,
			RerankModel:     "r",
			RerankScoreMode: "raw",
		})
		scores, err := c.Rerank(context.Background(), "q", []string{"d0", "d1"})
		if err != nil {
			t.Fatalf("Rerank raw: %v", err)
		}
		if scores[0] != 42.25 || scores[1] != -3.5 {
			t.Fatalf("unexpected raw scores: %v", scores)
		}
	})

	invalidCases := []struct {
		name string
		body string
	}{
		{name: "malformed json", body: `{bad`},
		{name: "trailing json", body: `{"results":[{"index":0,"relevance_score":1}]} extra`},
		{name: "missing results", body: `{}`},
		{name: "null results", body: `{"results":null}`},
		{name: "null item", body: `{"results":[null]}`},
		{name: "missing index", body: `{"results":[{"relevance_score":1}]}`},
		{name: "null index", body: `{"results":[{"index":null,"relevance_score":1}]}`},
		{name: "out of range index", body: `{"results":[{"index":5,"relevance_score":1}]}`},
		{name: "missing score", body: `{"results":[{"index":0}]}`},
		{name: "null score", body: `{"results":[{"index":0,"relevance_score":null}]}`},
		{name: "wrong count", body: `{"results":[]}`},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			c, _ := infer.NewHTTPClient(infer.Options{
				RerankEnabled: true,
				RerankBaseURL: srv.URL,
				RerankModel:   "r",
			})
			_, err := c.Rerank(context.Background(), "q", []string{"d0"})
			if !errors.Is(err, infer.ErrInvalidResponse) {
				t.Fatalf("got err %v, want ErrInvalidResponse", err)
			}
		})
	}

	t.Run("duplicate index", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"results":[{"index":0,"relevance_score":1},{"index":0,"relevance_score":2}]}`))
		}))
		defer srv.Close()

		c, _ := infer.NewHTTPClient(infer.Options{RerankEnabled: true, RerankBaseURL: srv.URL, RerankModel: "r"})
		_, err := c.Rerank(context.Background(), "q", []string{"d0", "d1"})
		if !errors.Is(err, infer.ErrInvalidResponse) {
			t.Fatalf("got err %v, want ErrInvalidResponse", err)
		}
	})
}

func TestHealthProbes(t *testing.T) {
	t.Run("disabled endpoints report disabled without probing", func(t *testing.T) {
		c, _ := infer.NewHTTPClient(infer.Options{})
		rep := c.Health(context.Background())
		if rep.Embedding.Enabled || rep.Embedding.Healthy || rep.Embedding.Error != "" {
			t.Fatalf("unexpected embedding health: %+v", rep.Embedding)
		}
		if rep.Rerank.Enabled || rep.Rerank.Healthy || rep.Rerank.Error != "" {
			t.Fatalf("unexpected rerank health: %+v", rep.Rerank)
		}
	})

	t.Run("health 200 and 404/405 fallback to v1/models", func(t *testing.T) {
		var embedModelsCalled atomic.Bool
		embedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/health":
				w.WriteHeader(http.StatusOK)
			case "/v1/models":
				embedModelsCalled.Store(true)
				w.WriteHeader(http.StatusOK)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer embedSrv.Close()

		var rerankModelsCalled atomic.Bool
		rerankSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/health":
				w.WriteHeader(http.StatusNotFound)
			case "/v1/models":
				rerankModelsCalled.Store(true)
				w.WriteHeader(http.StatusOK)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer rerankSrv.Close()

		c, _ := infer.NewHTTPClient(infer.Options{
			EmbedEnabled:  true,
			EmbedBaseURL:  embedSrv.URL,
			EmbedModel:    "e",
			RerankEnabled: true,
			RerankBaseURL: rerankSrv.URL,
			RerankModel:   "r",
		})
		rep := c.Health(context.Background())
		if !rep.Embedding.Enabled || !rep.Embedding.Healthy || rep.Embedding.Error != "" {
			t.Fatalf("unexpected embedding health: %+v", rep.Embedding)
		}
		if embedModelsCalled.Load() {
			t.Fatal("should not fall back to /v1/models when /health returns 200")
		}
		if !rep.Rerank.Enabled || !rep.Rerank.Healthy || rep.Rerank.Error != "" {
			t.Fatalf("unexpected rerank health: %+v", rep.Rerank)
		}
		if !rerankModelsCalled.Load() {
			t.Fatal("expected fallback to /v1/models on 404")
		}
	})

	t.Run("405 fallback and 500 no fallback", func(t *testing.T) {
		embedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/health" {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			if r.URL.Path == "/v1/models" {
				w.WriteHeader(http.StatusOK)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		defer embedSrv.Close()

		var rerankModelsCalled atomic.Bool
		rerankSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/health" {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte("boom"))
				return
			}
			if r.URL.Path == "/v1/models" {
				rerankModelsCalled.Store(true)
				w.WriteHeader(http.StatusOK)
			}
		}))
		defer rerankSrv.Close()

		c, _ := infer.NewHTTPClient(infer.Options{
			EmbedEnabled:  true,
			EmbedBaseURL:  embedSrv.URL,
			EmbedModel:    "e",
			RerankEnabled: true,
			RerankBaseURL: rerankSrv.URL,
			RerankModel:   "r",
		})
		rep := c.Health(context.Background())
		if !rep.Embedding.Healthy {
			t.Fatalf("expected 405 fallback to succeed: %+v", rep.Embedding)
		}
		if rep.Rerank.Healthy || rep.Rerank.Error == "" {
			t.Fatalf("expected 500 to fail health: %+v", rep.Rerank)
		}
		if rerankModelsCalled.Load() {
			t.Fatal("should not fall back to /v1/models on 500")
		}
	})

	t.Run("probes run in parallel and respect 500ms budget", func(t *testing.T) {
		slowOK := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(180 * time.Millisecond)
			w.WriteHeader(http.StatusOK)
		}))
		defer slowOK.Close()

		stalled := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-time.After(2 * time.Second):
			case <-r.Context().Done():
			}
		}))
		defer stalled.Close()

		// Both slowOK (~180ms each) in parallel should finish well under 350ms.
		cPar, _ := infer.NewHTTPClient(infer.Options{
			EmbedEnabled:  true,
			EmbedBaseURL:  slowOK.URL,
			EmbedModel:    "e",
			RerankEnabled: true,
			RerankBaseURL: slowOK.URL,
			RerankModel:   "r",
		})
		start := time.Now()
		repPar := cPar.Health(context.Background())
		elapsed := time.Since(start)
		if !repPar.Embedding.Healthy || !repPar.Rerank.Healthy {
			t.Fatalf("expected both healthy: %+v", repPar)
		}
		if elapsed > 340*time.Millisecond {
			t.Fatalf("probes did not appear to run in parallel: elapsed=%v", elapsed)
		}

		// Stalled endpoint must time out around 500ms budget.
		cTimeout, _ := infer.NewHTTPClient(infer.Options{
			EmbedEnabled: true,
			EmbedBaseURL: stalled.URL,
			EmbedModel:   "e",
		})
		start = time.Now()
		repTimeout := cTimeout.Health(context.Background())
		elapsed = time.Since(start)
		if repTimeout.Embedding.Healthy || repTimeout.Embedding.Error == "" {
			t.Fatalf("expected stalled endpoint to be unhealthy: %+v", repTimeout.Embedding)
		}
		if elapsed > 1200*time.Millisecond {
			t.Fatalf("health probe exceeded 500ms budget by too much: elapsed=%v", elapsed)
		}
	})
}

func TestConcurrencySafety(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/embeddings":
			_, _ = w.Write([]byte(`{"data":[{"index":0,"embedding":[3,4]}]}`))
		case "/v1/rerank":
			_, _ = w.Write([]byte(`{"results":[{"index":0,"relevance_score":1.5}]}`))
		case "/health":
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c, err := infer.NewHTTPClient(infer.Options{
		EmbedEnabled:  true,
		EmbedBaseURL:  srv.URL,
		EmbedModel:    "e",
		RerankEnabled: true,
		RerankBaseURL: srv.URL,
		RerankModel:   "r",
	})
	if err != nil {
		t.Fatalf("NewHTTPClient: %v", err)
	}

	var wg sync.WaitGroup
	errs := make(chan error, 32)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			_ = c.Capabilities()
			_ = c.VectorFingerprint()
			if _, err := c.Embed(context.Background(), infer.EmbedQuery, []string{fmt.Sprintf("q-%d", id)}); err != nil {
				errs <- err
				return
			}
			if _, err := c.Rerank(context.Background(), "q", []string{fmt.Sprintf("d-%d", id)}); err != nil {
				errs <- err
				return
			}
			rep := c.Health(context.Background())
			if !rep.Embedding.Healthy || !rep.Rerank.Healthy {
				errs <- fmt.Errorf("unhealthy report: %+v", rep)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent call failed: %v", err)
	}
}
