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

const (
	// ScoreModeSigmoid maps raw reranker logits through 1 / (1 + exp(-x)) into (0, 1).
	ScoreModeSigmoid = "sigmoid"
	// ScoreModeRaw passes through reranker scores without transformation.
	ScoreModeRaw = "raw"
)

// RerankConfig configures an external /v1/rerank HTTP client.
type RerankConfig struct {
	BaseURL   string
	Model     string
	APIKey    string
	ScoreMode string
	Timeout   time.Duration
}

// RerankClient calls an external /v1/rerank endpoint and returns relevance scores
// aligned with the input document slice.
type RerankClient struct {
	baseURL    string
	model      string
	apiKey     string
	scoreMode  string
	timeout    time.Duration
	httpClient *http.Client
}

type rerankRequest struct {
	Model     string   `json:"model"`
	Query     string   `json:"query"`
	Documents []string `json:"documents"`
}

type rerankResponse struct {
	Results []rerankItem `json:"results"`
}

type rerankItem struct {
	Index          *int     `json:"index"`
	RelevanceScore *float64 `json:"relevance_score"`
}

// NewRerankClient validates cfg strictly and constructs a RerankClient.
// It fails fast if BaseURL or Model is missing/invalid, ScoreMode is unsupported,
// or Timeout is negative. Default ScoreMode is "sigmoid" and default Timeout is 30s.
func NewRerankClient(cfg RerankConfig) (*RerankClient, error) {
	// Input validation.
	baseURL, err := validateBaseURL(cfg.BaseURL)
	if err != nil {
		return nil, fmt.Errorf("rerank config: %w", err)
	}
	modelName := strings.TrimSpace(cfg.Model)
	if modelName == "" {
		return nil, fmt.Errorf("rerank config: model must not be empty")
	}
	scoreMode := strings.TrimSpace(cfg.ScoreMode)
	if scoreMode == "" {
		scoreMode = ScoreModeSigmoid
	}
	if scoreMode != ScoreModeSigmoid && scoreMode != ScoreModeRaw {
		return nil, fmt.Errorf("rerank config: unsupported score mode %q (want %q or %q)", cfg.ScoreMode, ScoreModeSigmoid, ScoreModeRaw)
	}
	if cfg.Timeout < 0 {
		return nil, fmt.Errorf("rerank config: timeout must not be negative (got %v)", cfg.Timeout)
	}
	timeout := cfg.Timeout
	if timeout == 0 {
		timeout = defaultTimeout
	}

	return &RerankClient{
		baseURL:    baseURL,
		model:      modelName,
		apiKey:     cfg.APIKey,
		scoreMode:  scoreMode,
		timeout:    timeout,
		httpClient: &http.Client{Timeout: timeout},
	}, nil
}

// ModelName returns the configured reranker model identifier.
func (c *RerankClient) ModelName() string {
	return c.model
}

// Rerank scores documents against query via POST {BaseURL}/v1/rerank and returns scores
// in the original documents slice order. Applies sigmoid when ScoreMode is "sigmoid".
// Returns nil, nil when documents is empty. Fails fast on any transport, HTTP, or payload error.
func (c *RerankClient) Rerank(ctx context.Context, query string, documents []string) ([]float64, error) {
	if len(documents) == 0 {
		return nil, nil
	}

	reqBody := rerankRequest{
		Model:     c.model,
		Query:     query,
		Documents: documents,
	}
	var resp rerankResponse
	if err := postJSON(ctx, c.httpClient, c.baseURL+"/v1/rerank", c.apiKey, reqBody, &resp); err != nil {
		return nil, err
	}

	if len(resp.Results) != len(documents) {
		return nil, fmt.Errorf("rerank response count mismatch: got %d, want %d", len(resp.Results), len(documents))
	}

	scores := make([]float64, len(documents))
	seen := make([]bool, len(documents))

	for i, item := range resp.Results {
		if item.Index == nil {
			return nil, fmt.Errorf("rerank response missing index at position %d", i)
		}
		idx := *item.Index
		if idx < 0 || idx >= len(documents) {
			return nil, fmt.Errorf("rerank response index out of range: %d (document count %d)", idx, len(documents))
		}
		if seen[idx] {
			return nil, fmt.Errorf("rerank response duplicate index: %d", idx)
		}
		if item.RelevanceScore == nil {
			return nil, fmt.Errorf("rerank response missing relevance_score at index %d", idx)
		}
		score := *item.RelevanceScore
		if math.IsNaN(score) || math.IsInf(score, 0) {
			return nil, fmt.Errorf("rerank response non-finite score at index %d", idx)
		}
		seen[idx] = true

		if c.scoreMode == ScoreModeSigmoid {
			score = sigmoid(score)
		}
		scores[idx] = score
	}

	return scores, nil
}

// HealthCheck probes {BaseURL}/health (falling back to /v1/models on 404/405)
// with a short timeout and reports live reachability.
func (c *RerankClient) HealthCheck(ctx context.Context) model.HealthState {
	return checkHealth(ctx, c.httpClient, c.baseURL, c.apiKey, c.timeout)
}

func sigmoid(x float64) float64 {
	if x >= 0 {
		return 1.0 / (1.0 + math.Exp(-x))
	}
	e := math.Exp(x)
	return e / (1.0 + e)
}
