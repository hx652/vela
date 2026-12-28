package infer

import (
	"context"
	"fmt"
	"math"
)

type httpReranker struct {
	enabled     bool
	http        httpClient
	endpointURL string
}

type rerankRequest struct {
	Model     string   `json:"model"`
	Query     string   `json:"query"`
	Documents []string `json:"documents"`
}

type rerankResponse struct {
	Results *[]*rerankItem `json:"results"`
}

type rerankItem struct {
	Index          *int     `json:"index"`
	RelevanceScore *float64 `json:"relevance_score"`
}

func newHTTPReranker(opts RerankerOptions) (Reranker, error) {
	if !opts.Enabled {
		return &httpReranker{enabled: false}, nil
	}

	hc, err := newHTTPClient(opts.BaseURL, opts.Model, opts.APIKey, opts.Timeout)
	if err != nil {
		return nil, err
	}
	return &httpReranker{
		enabled:     true,
		http:        hc,
		endpointURL: hc.v1Endpoint("/rerank"),
	}, nil
}

func (r *httpReranker) Enabled() bool {
	return r.enabled
}

func (r *httpReranker) Rerank(ctx context.Context, query string, documents []string) ([]RerankScore, error) {
	if !r.enabled {
		return nil, ErrDisabled
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(documents) == 0 {
		return nil, nil
	}

	body, err := r.http.postJSON(ctx, r.endpointURL, rerankRequest{
		Model:     r.http.model,
		Query:     query,
		Documents: documents,
	})
	if err != nil {
		return nil, err
	}
	return decodeRerankResponse(body, len(documents))
}

func (r *httpReranker) Health(ctx context.Context) HealthStatus {
	if !r.enabled {
		return HealthStatus{Enabled: false, Healthy: false}
	}
	return r.http.health(ctx)
}

func decodeRerankResponse(body []byte, expectedCount int) ([]RerankScore, error) {
	var resp rerankResponse
	if err := decodeStrictJSON(body, &resp); err != nil {
		return nil, err
	}

	// Validate response structure, full index coverage, and finite scores.
	if resp.Results == nil {
		return nil, fmt.Errorf("%w: missing or null results field", ErrInvalidResponse)
	}
	items := *resp.Results
	if len(items) != expectedCount {
		return nil, fmt.Errorf("%w: expected %d rerank results, got %d", ErrInvalidResponse, expectedCount, len(items))
	}

	out := make([]RerankScore, expectedCount)
	seen := make([]bool, expectedCount)
	for i, item := range items {
		if item == nil {
			return nil, fmt.Errorf("%w: null rerank item at position %d", ErrInvalidResponse, i)
		}
		if item.Index == nil {
			return nil, fmt.Errorf("%w: missing or null index at position %d", ErrInvalidResponse, i)
		}
		if item.RelevanceScore == nil {
			return nil, fmt.Errorf("%w: missing or null relevance_score at position %d", ErrInvalidResponse, i)
		}
		idx := *item.Index
		if idx < 0 || idx >= expectedCount {
			return nil, fmt.Errorf("%w: rerank index %d out of range [0, %d)", ErrInvalidResponse, idx, expectedCount)
		}
		if seen[idx] {
			return nil, fmt.Errorf("%w: duplicate rerank index %d", ErrInvalidResponse, idx)
		}
		score := *item.RelevanceScore
		if math.IsNaN(score) || math.IsInf(score, 0) {
			return nil, fmt.Errorf("%w: non-finite relevance_score at index %d", ErrInvalidResponse, idx)
		}
		seen[idx] = true
		out[i] = RerankScore{
			Index:    idx,
			RawScore: score,
		}
	}
	return out, nil
}
