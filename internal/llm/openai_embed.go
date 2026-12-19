package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"
)

// embedRequestTimeout bounds one embeddings/rerank request. It is NOT a
// latency target — a local model may legitimately spend minutes on a large
// batch, so it stays generous.
//
// It exists because not every caller supplies a deadline: the code-index
// filesystem watch embeds changed files under WithCancel(Background) while
// holding the index lock, so an endpoint that accepts the connection and never
// answers froze the index (searches, rebuilds, search_meaning) for the rest of
// the session. A caller with its own context still cancels sooner.
const embedRequestTimeout = 10 * time.Minute

// embedHTTP is the client for embeddings and rerank requests.
var embedHTTP = &http.Client{Timeout: embedRequestTimeout}

type embeddingResponse struct {
	Data []struct {
		Index     int       `json:"index"`
		Embedding []float64 `json:"embedding"`
	} `json:"data"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// postJSON sends payload as a JSON POST to {baseURL}/{path} through the
// shared embeddings client and returns the raw response body. label names the
// operation in validation errors ("embedding model is empty"); the status
// error names the endpoint path instead ("embeddings endpoint returned …").
// An empty apiKey sends no Authorization header.
func postJSON(ctx context.Context, baseURL, apiKey, model, path, label string, payload any) ([]byte, error) {
	if strings.TrimSpace(model) == "" {
		return nil, fmt.Errorf("%s model is empty", label)
	}
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		return nil, fmt.Errorf("%s endpoint is empty", label)
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/"+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if strings.TrimSpace(apiKey) != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := embedHTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("%s endpoint returned %s", path, resp.Status)
	}
	return raw, nil
}

// PostEmbeddings calls POST {baseURL}/embeddings. An empty key sends no
// Authorization header. The returned vectors follow the input order.
func PostEmbeddings(ctx context.Context, baseURL, apiKey, model string, texts []string) ([][]float32, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	raw, err := postJSON(ctx, baseURL, apiKey, model, "embeddings", "embedding", map[string]any{"model": model, "input": texts})
	if err != nil {
		return nil, err
	}
	var parsed embeddingResponse
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("embeddings response: %w", err)
	}
	if parsed.Error != nil && parsed.Error.Message != "" {
		return nil, fmt.Errorf("embeddings endpoint: %s", parsed.Error.Message)
	}
	if len(parsed.Data) != len(texts) {
		return nil, fmt.Errorf("embeddings response length mismatch")
	}
	sort.SliceStable(parsed.Data, func(i, j int) bool {
		return parsed.Data[i].Index < parsed.Data[j].Index
	})
	out := make([][]float32, len(parsed.Data))
	for i, row := range parsed.Data {
		if row.Index != i {
			return nil, fmt.Errorf("embeddings response indexes do not match the input")
		}
		vec := make([]float32, len(row.Embedding))
		for j, v := range row.Embedding {
			vec[j] = float32(v)
		}
		out[i] = vec
	}
	return out, nil
}

type rerankResponse struct {
	Results []struct {
		Index          int     `json:"index"`
		RelevanceScore float64 `json:"relevance_score"`
	} `json:"results"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// RerankResult is one document from a rerank response, in the order the
// endpoint returned. Index refers to the documents that were sent.
type RerankResult struct {
	Index int
	Score float64
}

// PostRerank calls POST {baseURL}/rerank with the query, the model, and the
// documents. An empty key sends no Authorization header.
func PostRerank(ctx context.Context, baseURL, apiKey, model, query string, documents []string) ([]RerankResult, error) {
	if len(documents) == 0 {
		return nil, nil
	}
	raw, err := postJSON(ctx, baseURL, apiKey, model, "rerank", "rerank", map[string]any{
		"model":     model,
		"query":     query,
		"documents": documents,
	})
	if err != nil {
		return nil, err
	}
	var parsed rerankResponse
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("rerank response: %w", err)
	}
	if parsed.Error != nil && parsed.Error.Message != "" {
		return nil, fmt.Errorf("rerank endpoint: %s", parsed.Error.Message)
	}
	if len(parsed.Results) == 0 {
		return nil, fmt.Errorf("rerank response could not be read")
	}
	out := make([]RerankResult, len(parsed.Results))
	for i, row := range parsed.Results {
		out[i] = RerankResult{Index: row.Index, Score: row.RelevanceScore}
	}
	return out, nil
}
