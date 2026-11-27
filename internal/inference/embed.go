package inference

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/hx652/vela/internal/model"
)

const defaultEmbedBatchSize = 32

// EmbedConfig configures an external /v1/embeddings HTTP client.
type EmbedConfig struct {
	BaseURL     string
	Model       string
	APIKey      string
	QueryPrefix string
	DocPrefix   string
	BatchSize   int
	Timeout     time.Duration
	Fingerprint string
}

// EmbedClient calls an OpenAI-compatible /v1/embeddings endpoint, returning
// L2-normalized vectors so dot products equal cosine similarity.
type EmbedClient struct {
	baseURL     string
	model       string
	apiKey      string
	queryPrefix string
	docPrefix   string
	batchSize   int
	timeout     time.Duration
	fingerprint string
	httpClient  *http.Client
}

type embedRequest struct {
	Model string   `json:"model"`
	Input []string `json:"input"`
}

type embedResponse struct {
	Data []embedItem `json:"data"`
}

type embedItem struct {
	Index     *int       `json:"index"`
	Embedding []*float64 `json:"embedding"`
}

// NewEmbedClient validates cfg strictly and constructs an EmbedClient.
// It fails fast if BaseURL or Model is missing/invalid, or if BatchSize or Timeout is negative.
// Default BatchSize is 32 and default Timeout is 30s. When Fingerprint is empty, a
// deterministic SHA-256 fingerprint is derived from BaseURL, Model, QueryPrefix, and DocPrefix
// using length-prefixed encoding.
func NewEmbedClient(cfg EmbedConfig) (*EmbedClient, error) {
	// Input validation.
	baseURL, err := validateBaseURL(cfg.BaseURL)
	if err != nil {
		return nil, fmt.Errorf("embed config: %w", err)
	}
	modelName := strings.TrimSpace(cfg.Model)
	if modelName == "" {
		return nil, fmt.Errorf("embed config: model must not be empty")
	}
	if cfg.BatchSize < 0 {
		return nil, fmt.Errorf("embed config: batch size must not be negative (got %d)", cfg.BatchSize)
	}
	batchSize := cfg.BatchSize
	if batchSize == 0 {
		batchSize = defaultEmbedBatchSize
	}
	if cfg.Timeout < 0 {
		return nil, fmt.Errorf("embed config: timeout must not be negative (got %v)", cfg.Timeout)
	}
	timeout := cfg.Timeout
	if timeout == 0 {
		timeout = defaultTimeout
	}

	fingerprint := strings.TrimSpace(cfg.Fingerprint)
	if fingerprint == "" {
		raw := fmt.Sprintf("%d:%s|%d:%s|%d:%s|%d:%s",
			len(baseURL), baseURL,
			len(modelName), modelName,
			len(cfg.QueryPrefix), cfg.QueryPrefix,
			len(cfg.DocPrefix), cfg.DocPrefix,
		)
		fingerprint = model.SHA256Hex([]byte(raw))
	}

	return &EmbedClient{
		baseURL:     baseURL,
		model:       modelName,
		apiKey:      cfg.APIKey,
		queryPrefix: cfg.QueryPrefix,
		docPrefix:   cfg.DocPrefix,
		batchSize:   batchSize,
		timeout:     timeout,
		fingerprint: fingerprint,
		httpClient:  &http.Client{Timeout: timeout},
	}, nil
}

// Fingerprint returns the deterministic coordinate-system fingerprint for vector caching.
func (c *EmbedClient) Fingerprint() string {
	return c.fingerprint
}

// ModelName returns the configured embedding model identifier.
func (c *EmbedClient) ModelName() string {
	return c.model
}

// EmbedQuery embeds a single query string, applying QueryPrefix if configured,
// and returns an L2-normalized vector. Fails fast on any transport, HTTP, or payload error.
func (c *EmbedClient) EmbedQuery(ctx context.Context, query string) ([]float32, error) {
	input := query
	if c.queryPrefix != "" {
		input = c.queryPrefix + query
	}
	vecs, err := c.embedBatch(ctx, []string{input})
	if err != nil {
		return nil, err
	}
	return vecs[0], nil
}

// EmbedDocuments embeds texts sequentially in batches of BatchSize, applying DocPrefix
// if configured, and returns L2-normalized vectors aligned with texts.
// Returns nil, nil when texts is empty. Fails fast on the first batch or validation error.
func (c *EmbedClient) EmbedDocuments(ctx context.Context, texts []string) ([][]float32, error) {
	if len(texts) == 0 {
		return nil, nil
	}

	result := make([][]float32, 0, len(texts))
	expectedDim := 0

	for start := 0; start < len(texts); start += c.batchSize {
		end := start + c.batchSize
		if end > len(texts) {
			end = len(texts)
		}

		batch := make([]string, end-start)
		for i, text := range texts[start:end] {
			if c.docPrefix != "" {
				batch[i] = c.docPrefix + text
			} else {
				batch[i] = text
			}
		}

		vecs, err := c.embedBatch(ctx, batch)
		if err != nil {
			return nil, fmt.Errorf("embed batch [%d:%d]: %w", start, end, err)
		}
		for i, vec := range vecs {
			if expectedDim == 0 {
				expectedDim = len(vec)
			} else if len(vec) != expectedDim {
				return nil, fmt.Errorf("embed batch [%d:%d]: item %d dimension mismatch: got %d, want %d", start, end, i, len(vec), expectedDim)
			}
		}
		result = append(result, vecs...)
	}

	return result, nil
}

// HealthCheck probes {BaseURL}/health (falling back to /v1/models on 404/405)
// with a short timeout and reports live reachability.
func (c *EmbedClient) HealthCheck(ctx context.Context) model.HealthState {
	return checkHealth(ctx, c.httpClient, c.baseURL, c.apiKey, c.timeout)
}

func (c *EmbedClient) embedBatch(ctx context.Context, batch []string) ([][]float32, error) {
	reqBody := embedRequest{
		Model: c.model,
		Input: batch,
	}
	var resp embedResponse
	if err := postJSON(ctx, c.httpClient, c.baseURL+"/v1/embeddings", c.apiKey, reqBody, &resp); err != nil {
		return nil, err
	}

	if len(resp.Data) != len(batch) {
		return nil, fmt.Errorf("embedding response count mismatch: got %d, want %d", len(resp.Data), len(batch))
	}

	ordered := make([][]float32, len(batch))
	seen := make([]bool, len(batch))
	expectedDim := 0

	for i, item := range resp.Data {
		if item.Index == nil {
			return nil, fmt.Errorf("embedding response missing index at position %d", i)
		}
		idx := *item.Index
		if idx < 0 || idx >= len(batch) {
			return nil, fmt.Errorf("embedding response index out of range: %d (batch size %d)", idx, len(batch))
		}
		if seen[idx] {
			return nil, fmt.Errorf("embedding response duplicate index: %d", idx)
		}
		seen[idx] = true

		vec, err := normalizeVector(item.Embedding)
		if err != nil {
			return nil, fmt.Errorf("embedding item %d: %w", idx, err)
		}
		if expectedDim == 0 {
			expectedDim = len(vec)
		} else if len(vec) != expectedDim {
			return nil, fmt.Errorf("embedding item %d dimension mismatch: got %d, want %d", idx, len(vec), expectedDim)
		}
		ordered[idx] = vec
	}

	return ordered, nil
}

func normalizeVector(raw []*float64) ([]float32, error) {
	if len(raw) == 0 {
		return nil, fmt.Errorf("empty embedding vector")
	}

	var sumSq float64
	for i, ptr := range raw {
		if ptr == nil {
			return nil, fmt.Errorf("null value at dim %d", i)
		}
		v := *ptr
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return nil, fmt.Errorf("non-finite value at dim %d", i)
		}
		f32 := float32(v)
		if math.IsNaN(float64(f32)) || math.IsInf(float64(f32), 0) {
			return nil, fmt.Errorf("float32 overflow at dim %d", i)
		}
		sumSq += v * v
	}

	norm := math.Sqrt(sumSq)
	if norm == 0 || math.IsNaN(norm) || math.IsInf(norm, 0) {
		return nil, fmt.Errorf("invalid vector norm: %v", norm)
	}

	out := make([]float32, len(raw))
	for i, ptr := range raw {
		normalized := float32(*ptr / norm)
		if math.IsNaN(float64(normalized)) || math.IsInf(float64(normalized), 0) {
			return nil, fmt.Errorf("non-finite normalized value at dim %d", i)
		}
		out[i] = normalized
	}
	return out, nil
}
