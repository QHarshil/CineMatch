package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/time/rate"
)

const (
	geminiBaseURL = "https://generativelanguage.googleapis.com/v1beta"
	// defaultEmbeddingModel must match the backend's embed.DefaultModel. Both
	// read EMBED_MODEL, so catalog and query vectors come from one model.
	defaultEmbeddingModel = "gemini-embedding-001"
	// embeddingDimensions matches vector(1536) in movies.embedding.
	embeddingDimensions = 1536
	// The backend embeds search queries as RETRIEVAL_QUERY, the counterpart of
	// this task type.
	documentTaskType = "RETRIEVAL_DOCUMENT"

	// Free tier for gemini-embedding-001 on a project without billing, as AI
	// Studio shows it: 100 requests a minute, 30,000 tokens a minute, 1,000
	// requests a day, the daily count resetting at midnight Pacific. Each text
	// in a batch is assumed to count as one request.
	freeTierRequestsPerMinute = 100
	freeTierTokensPerMinute   = 30_000
	freeTierRequestsPerDay    = 1_000

	// The Gemini API documents no cap on batchEmbedContents. 100 is the cap
	// its older batch endpoint documented, and the free tier's per-minute limit.
	maxBatchTexts = 100
	// Two-thirds of the per-minute token limit, so one batch never trips it.
	maxBatchTokens = freeTierTokensPerMinute * 2 / 3
	// gemini-embedding-001 reads at most 2,048 tokens; 2,000 characters stay
	// under that even for Korean, which runs close to a token a character.
	maxEmbedRunes = 2_000
	// One full batch per interval keeps any 60-second window to one call, so
	// at most maxBatchTexts texts and maxBatchTokens tokens. The extra 5 s
	// absorbs clock skew between this machine and Google's quota windows.
	batchInterval = time.Minute*maxBatchTexts/freeTierRequestsPerMinute + 5*time.Second

	maxGeminiErrorMessage = 300
)

// errRateLimited marks a 429 from Gemini. On the free tier that means a quota
// is spent and the run should stop; rerunning later picks up where it ended.
var errRateLimited = errors.New("gemini rate limit reached")

// documentEmbedder embeds catalog text through batchEmbedContents, paced to
// the free tier.
type documentEmbedder struct {
	apiKey  string
	model   string
	baseURL string
	client  *http.Client
	limiter *rate.Limiter
}

func newDocumentEmbedder(client *http.Client, apiKey, model string) *documentEmbedder {
	return &documentEmbedder{
		apiKey:  apiKey,
		model:   strings.TrimPrefix(model, "models/"),
		baseURL: geminiBaseURL,
		client:  client,
		limiter: rate.NewLimiter(rate.Every(batchInterval), 1),
	}
}

type geminiContent struct {
	Parts []geminiPart `json:"parts"`
}

type geminiPart struct {
	Text string `json:"text"`
}

type documentEmbedRequest struct {
	Model                string        `json:"model"`
	Content              geminiContent `json:"content"`
	TaskType             string        `json:"taskType"`
	OutputDimensionality int           `json:"outputDimensionality"`
}

type batchEmbedRequest struct {
	Requests []documentEmbedRequest `json:"requests"`
}

type batchEmbedResponse struct {
	Embeddings []struct {
		Values []float64 `json:"values"`
	} `json:"embeddings"`
}

type geminiErrorBody struct {
	Error struct {
		Message string `json:"message"`
		Status  string `json:"status"`
	} `json:"error"`
}

// embedDocuments embeds texts in order, one batch per limiter tick. It stops
// at the first failed batch and returns the vectors embedded before it, so the
// caller can save that much and leave the rest for a rerun.
func (e *documentEmbedder) embedDocuments(ctx context.Context, texts []string) ([][]float64, error) {
	vectors := make([][]float64, 0, len(texts))
	for _, batch := range splitBatches(texts) {
		if err := e.limiter.Wait(ctx); err != nil {
			return vectors, fmt.Errorf("waiting for the embedding rate limiter: %w", err)
		}
		embedded, err := e.embedBatch(ctx, batch)
		if err != nil {
			return vectors, err
		}
		vectors = append(vectors, embedded...)
		slog.Info("embedding batch done", "texts", len(batch), "done", len(vectors), "total", len(texts))
	}
	return vectors, nil
}

// embedBatch sends one batchEmbedContents call and returns a normalized
// vector per text.
func (e *documentEmbedder) embedBatch(ctx context.Context, texts []string) ([][]float64, error) {
	requests := make([]documentEmbedRequest, len(texts))
	for i, text := range texts {
		if runes := []rune(text); len(runes) > maxEmbedRunes {
			text = string(runes[:maxEmbedRunes])
		}
		requests[i] = documentEmbedRequest{
			Model:                "models/" + e.model,
			Content:              geminiContent{Parts: []geminiPart{{Text: text}}},
			TaskType:             documentTaskType,
			OutputDimensionality: embeddingDimensions,
		}
	}
	body, err := json.Marshal(batchEmbedRequest{Requests: requests})
	if err != nil {
		return nil, fmt.Errorf("encoding embedding batch: %w", err)
	}
	endpoint := e.baseURL + "/models/" + url.PathEscape(e.model) + ":batchEmbedContents"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("building embedding request: %w", err)
	}
	// In a header the key stays out of URLs, which net/http copies into errors.
	req.Header.Set("x-goog-api-key", e.apiKey)
	req.Header.Set("Content-Type", "application/json")

	resp, err := e.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("gemini request: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, fmt.Errorf("reading gemini response: %w", err)
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return nil, fmt.Errorf("%w: HTTP 429: %s", errRateLimited, e.upstreamMessage(raw, resp.StatusCode))
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gemini returned HTTP %d: %s", resp.StatusCode, e.upstreamMessage(raw, resp.StatusCode))
	}

	var parsed batchEmbedResponse
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("decoding gemini response: %w", err)
	}
	if len(parsed.Embeddings) != len(texts) {
		return nil, fmt.Errorf("gemini returned %d embeddings for %d texts", len(parsed.Embeddings), len(texts))
	}
	vectors := make([][]float64, len(texts))
	for i, emb := range parsed.Embeddings {
		if len(emb.Values) != embeddingDimensions {
			return nil, fmt.Errorf("embedding %d has %d dimensions, want %d", i, len(emb.Values), embeddingDimensions)
		}
		if vectors[i], err = normalizeVector(emb.Values); err != nil {
			return nil, fmt.Errorf("embedding %d: %w", i, err)
		}
	}
	return vectors, nil
}

// upstreamMessage extracts Google's error text for logs, truncated and with
// the key removed in case a proxy or a future API version echoes it.
func (e *documentEmbedder) upstreamMessage(raw []byte, status int) string {
	var parsed geminiErrorBody
	msg := http.StatusText(status)
	if json.Unmarshal(raw, &parsed) == nil && parsed.Error.Message != "" {
		msg = parsed.Error.Status + ": " + parsed.Error.Message
	}
	msg = strings.ReplaceAll(msg, e.apiKey, "[redacted]")
	if runes := []rune(msg); len(runes) > maxGeminiErrorMessage {
		msg = string(runes[:maxGeminiErrorMessage]) + "..."
	}
	return msg
}

// normalizeVector scales v to unit length. gemini-embedding-001 normalizes
// only its full 3072-dim output, and the backend normalizes query vectors the
// same way. The taste vector averages stored vectors, so unequal norms would
// weight titles unevenly.
func normalizeVector(v []float64) ([]float64, error) {
	var sum float64
	for _, x := range v {
		sum += x * x
	}
	norm := math.Sqrt(sum)
	if norm == 0 || math.IsNaN(norm) || math.IsInf(norm, 0) {
		return nil, fmt.Errorf("vector norm is %v", norm)
	}
	out := make([]float64, len(v))
	for i, x := range v {
		out[i] = x / norm
	}
	return out, nil
}

// splitBatches groups consecutive texts into batches of at most maxBatchTexts
// texts and maxBatchTokens estimated tokens.
func splitBatches(texts []string) [][]string {
	var batches [][]string
	start, tokens := 0, 0
	for i, text := range texts {
		cost := estimateTokens(text)
		if i > start && (i-start == maxBatchTexts || tokens+cost > maxBatchTokens) {
			batches = append(batches, texts[start:i])
			start, tokens = i, 0
		}
		tokens += cost
	}
	if start < len(texts) {
		batches = append(batches, texts[start:])
	}
	return batches
}

// estimateTokens overestimates on purpose: English averages about 4 bytes a
// token and Korean 3 bytes a character, so a third of the UTF-8 length is at
// or above the real count. Text past maxEmbedRunes is not sent.
func estimateTokens(text string) int {
	if runes := []rune(text); len(runes) > maxEmbedRunes {
		text = string(runes[:maxEmbedRunes])
	}
	return (len(text) + 2) / 3
}
