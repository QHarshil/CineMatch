// Package embed turns search text into vectors in the catalog's embedding
// space. Query vectors must come from the model that embedded the catalog for
// cosine similarity to mean anything, so the backend and the seeder read the
// same EMBED_MODEL setting.
package embed

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	// DefaultModel is the model the catalog was embedded with.
	DefaultModel = "gemini-embedding-001"
	// Dimensions is the vector size stored in movies.embedding.
	Dimensions = 1536

	defaultBaseURL = "https://generativelanguage.googleapis.com/v1beta"
	// The catalog is embedded as RETRIEVAL_DOCUMENT; queries use the matching
	// query task so both sides land in the same retrieval space.
	queryTaskType   = "RETRIEVAL_QUERY"
	maxInputRunes   = 1000
	maxErrorMessage = 300
)

// Embedder returns the embedding for a piece of text.
type Embedder interface {
	Embed(ctx context.Context, text string) ([]float32, error)
}

// Client calls the Gemini API embedContent endpoint.
type Client struct {
	apiKey     string
	model      string
	baseURL    string
	httpClient *http.Client
}

// NewClient returns a client for model with a 5-second timeout and no
// retries, so a slow or rate-limited upstream degrades search to keyword
// matching instead of stalling the request. The key comes from a Google Cloud
// project without billing, where calls past the free quota get 429 instead of
// a bill.
func NewClient(apiKey, model string) *Client {
	return &Client{
		apiKey:     apiKey,
		model:      strings.TrimPrefix(model, "models/"),
		baseURL:    defaultBaseURL,
		httpClient: &http.Client{Timeout: 5 * time.Second},
	}
}

type embedContentRequest struct {
	Content              requestContent `json:"content"`
	TaskType             string         `json:"taskType"`
	OutputDimensionality int            `json:"outputDimensionality"`
}

type requestContent struct {
	Parts []requestPart `json:"parts"`
}

type requestPart struct {
	Text string `json:"text"`
}

type embedContentResponse struct {
	Embedding struct {
		Values []float32 `json:"values"`
	} `json:"embedding"`
}

type apiErrorBody struct {
	Error struct {
		Message string `json:"message"`
		Status  string `json:"status"`
	} `json:"error"`
}

// Embed returns the L2-normalized query vector for text. Input is truncated to
// keep a single request small; search queries are far shorter than the limit.
func (c *Client) Embed(ctx context.Context, text string) ([]float32, error) {
	if c.apiKey == "" {
		return nil, errors.New("embed: api key not configured")
	}
	if runes := []rune(text); len(runes) > maxInputRunes {
		text = string(runes[:maxInputRunes])
	}

	body, err := json.Marshal(embedContentRequest{
		Content:              requestContent{Parts: []requestPart{{Text: text}}},
		TaskType:             queryTaskType,
		OutputDimensionality: Dimensions,
	})
	if err != nil {
		return nil, fmt.Errorf("embed: encoding request: %w", err)
	}
	endpoint := c.baseURL + "/models/" + url.PathEscape(c.model) + ":embedContent"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("embed: building request: %w", err)
	}
	// A header keeps the key out of URLs, which net/http copies into errors
	// and proxies write to access logs.
	req.Header.Set("x-goog-api-key", c.apiKey)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("embed: request failed: %w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("embed: reading response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("embed: HTTP %d: %s", resp.StatusCode, c.upstreamMessage(raw, resp.StatusCode))
	}
	var parsed embedContentResponse
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("embed: decoding response: %w", err)
	}
	if got := len(parsed.Embedding.Values); got != Dimensions {
		return nil, fmt.Errorf("embed: expected a %d-dim vector, got %d", Dimensions, got)
	}
	return normalize(parsed.Embedding.Values)
}

// upstreamMessage extracts Google's error text for logs, truncated and with
// the key removed in case a proxy or a future API version echoes it.
func (c *Client) upstreamMessage(raw []byte, status int) string {
	var parsed apiErrorBody
	msg := http.StatusText(status)
	if json.Unmarshal(raw, &parsed) == nil && parsed.Error.Message != "" {
		msg = parsed.Error.Status + ": " + parsed.Error.Message
	}
	msg = strings.ReplaceAll(msg, c.apiKey, "[redacted]")
	if runes := []rune(msg); len(runes) > maxErrorMessage {
		msg = string(runes[:maxErrorMessage]) + "..."
	}
	return msg
}

// normalize scales v to unit length. gemini-embedding-001 normalizes only its
// full 3072-dim output, so a truncated vector must be normalized by the
// caller. The seeder normalizes catalog vectors the same way.
func normalize(v []float32) ([]float32, error) {
	var sum float64
	for _, x := range v {
		sum += float64(x) * float64(x)
	}
	norm := math.Sqrt(sum)
	if norm == 0 || math.IsNaN(norm) || math.IsInf(norm, 0) {
		return nil, fmt.Errorf("embed: vector norm is %v", norm)
	}
	out := make([]float32, len(v))
	for i, x := range v {
		out[i] = float32(float64(x) / norm)
	}
	return out, nil
}
