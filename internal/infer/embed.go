package infer

import (
	"context"
	"fmt"
	"math"
)

type embedRequest struct {
	Model string   `json:"model"`
	Input []string `json:"input"`
}

type embedResponse struct {
	Data *[]*embedItem `json:"data"`
}

type embedItem struct {
	Index     *int        `json:"index"`
	Embedding *[]*float64 `json:"embedding"`
}

func (c *httpClient) Embed(ctx context.Context, kind EmbedKind, texts []string) ([][]float32, error) {
	if !c.embedEnabled {
		return nil, ErrDisabled
	}

	var prefix string
	switch kind {
	case EmbedDocument:
		prefix = c.embedDocPfx
	case EmbedQuery:
		prefix = c.embedQueryPfx
	default:
		return nil, fmt.Errorf("infer: invalid embed kind %d", kind)
	}

	if len(texts) == 0 {
		return [][]float32{}, nil
	}

	out := make([][]float32, 0, len(texts))
	expectedDim := -1
	endpoint := c.embedBaseURL + "/v1/embeddings"

	for start := 0; start < len(texts); start += c.embedBatchSize {
		end := start + c.embedBatchSize
		if end > len(texts) {
			end = len(texts)
		}

		batch := make([]string, end-start)
		for i, text := range texts[start:end] {
			batch[i] = prefix + text
		}

		req := embedRequest{
			Model: c.embedModel,
			Input: batch,
		}
		var resp embedResponse
		if err := c.postJSON(ctx, endpoint, c.embedAPIKey, c.embedTimeout, req, &resp); err != nil {
			return nil, err
		}

		batchVecs, dim, err := decodeAndNormalizeEmbeddings(&resp, len(batch), expectedDim)
		if err != nil {
			return nil, err
		}
		expectedDim = dim
		out = append(out, batchVecs...)
	}

	return out, nil
}

func decodeAndNormalizeEmbeddings(resp *embedResponse, batchLen int, expectedDim int) ([][]float32, int, error) {
	// Schema validation for embedding response.
	if resp.Data == nil {
		return nil, expectedDim, fmt.Errorf("%w: missing or null data field", ErrInvalidResponse)
	}
	items := *resp.Data
	if len(items) != batchLen {
		return nil, expectedDim, fmt.Errorf("%w: expected %d embeddings, got %d", ErrInvalidResponse, batchLen, len(items))
	}

	batchOut := make([][]float32, batchLen)
	seen := make([]bool, batchLen)

	for _, item := range items {
		if item == nil {
			return nil, expectedDim, fmt.Errorf("%w: null item in embedding data", ErrInvalidResponse)
		}
		if item.Index == nil {
			return nil, expectedDim, fmt.Errorf("%w: missing or null embedding index", ErrInvalidResponse)
		}
		idx := *item.Index
		if idx < 0 || idx >= batchLen {
			return nil, expectedDim, fmt.Errorf("%w: embedding index %d out of range [0, %d)", ErrInvalidResponse, idx, batchLen)
		}
		if seen[idx] {
			return nil, expectedDim, fmt.Errorf("%w: duplicate embedding index %d", ErrInvalidResponse, idx)
		}
		seen[idx] = true

		if item.Embedding == nil {
			return nil, expectedDim, fmt.Errorf("%w: missing or null embedding vector at index %d", ErrInvalidResponse, idx)
		}
		raw := *item.Embedding
		if len(raw) == 0 {
			return nil, expectedDim, fmt.Errorf("%w: empty embedding vector at index %d", ErrInvalidResponse, idx)
		}
		if expectedDim == -1 {
			expectedDim = len(raw)
		} else if len(raw) != expectedDim {
			return nil, expectedDim, fmt.Errorf("%w: embedding dimension mismatch at index %d: got %d, want %d", ErrInvalidResponse, idx, len(raw), expectedDim)
		}

		vec, err := normalizeVector(raw, idx)
		if err != nil {
			return nil, expectedDim, err
		}
		batchOut[idx] = vec
	}

	return batchOut, expectedDim, nil
}

func normalizeVector(raw []*float64, idx int) ([]float32, error) {
	// Numerical validation: reject null, NaN/Inf, float64->float32 overflow, and zero-norm vectors.
	vals := make([]float64, len(raw))
	var sumSq float64
	for i, elem := range raw {
		if elem == nil {
			return nil, fmt.Errorf("%w: null element at index %d dim %d", ErrInvalidResponse, idx, i)
		}
		v := *elem
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return nil, fmt.Errorf("%w: non-finite value at index %d dim %d", ErrInvalidResponse, idx, i)
		}
		f32 := float32(v)
		if math.IsNaN(float64(f32)) || math.IsInf(float64(f32), 0) {
			return nil, fmt.Errorf("%w: float32 overflow at index %d dim %d", ErrInvalidResponse, idx, i)
		}
		vals[i] = v
		sumSq += v * v
	}

	norm := math.Sqrt(sumSq)
	if norm == 0 || math.IsNaN(norm) || math.IsInf(norm, 0) {
		return nil, fmt.Errorf("%w: zero-norm embedding vector at index %d", ErrInvalidResponse, idx)
	}

	out := make([]float32, len(vals))
	for i, v := range vals {
		nv := float32(v / norm)
		if math.IsNaN(float64(nv)) || math.IsInf(float64(nv), 0) {
			return nil, fmt.Errorf("%w: non-finite normalized value at index %d dim %d", ErrInvalidResponse, idx, i)
		}
		out[i] = nv
	}
	return out, nil
}
