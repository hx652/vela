package infer

import (
	"context"
	"fmt"
	"math"
)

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

func (c *httpClient) Rerank(ctx context.Context, query string, docs []string) ([]float64, error) {
	if !c.rerankEnabled {
		return nil, ErrDisabled
	}
	if len(docs) == 0 {
		return []float64{}, nil
	}

	req := rerankRequest{
		Model:     c.rerankModel,
		Query:     query,
		Documents: docs,
	}
	var resp rerankResponse
	endpoint := c.rerankBaseURL + "/v1/rerank"
	if err := c.postJSON(ctx, endpoint, c.rerankAPIKey, c.rerankTimeout, req, &resp); err != nil {
		return nil, err
	}

	return decodeRerankScores(&resp, len(docs), c.rerankScoreMode)
}

func decodeRerankScores(resp *rerankResponse, docLen int, scoreMode string) ([]float64, error) {
	// Schema and numerical validation for rerank response.
	if resp.Results == nil {
		return nil, fmt.Errorf("%w: missing or null results field", ErrInvalidResponse)
	}
	items := *resp.Results
	if len(items) != docLen {
		return nil, fmt.Errorf("%w: expected %d rerank results, got %d", ErrInvalidResponse, docLen, len(items))
	}

	scores := make([]float64, docLen)
	seen := make([]bool, docLen)

	for _, item := range items {
		if item == nil {
			return nil, fmt.Errorf("%w: null item in rerank results", ErrInvalidResponse)
		}
		if item.Index == nil {
			return nil, fmt.Errorf("%w: missing or null rerank index", ErrInvalidResponse)
		}
		idx := *item.Index
		if idx < 0 || idx >= docLen {
			return nil, fmt.Errorf("%w: rerank index %d out of range [0, %d)", ErrInvalidResponse, idx, docLen)
		}
		if seen[idx] {
			return nil, fmt.Errorf("%w: duplicate rerank index %d", ErrInvalidResponse, idx)
		}
		seen[idx] = true

		if item.RelevanceScore == nil {
			return nil, fmt.Errorf("%w: missing or null relevance_score at index %d", ErrInvalidResponse, idx)
		}
		raw := *item.RelevanceScore
		if math.IsNaN(raw) || math.IsInf(raw, 0) {
			return nil, fmt.Errorf("%w: non-finite relevance_score at index %d", ErrInvalidResponse, idx)
		}

		if scoreMode == "sigmoid" {
			scores[idx] = stableSigmoid(raw)
		} else {
			scores[idx] = raw
		}
	}

	return scores, nil
}

func stableSigmoid(x float64) float64 {
	if x >= 0 {
		return 1.0 / (1.0 + math.Exp(-x))
	}
	ex := math.Exp(x)
	return ex / (1.0 + ex)
}
