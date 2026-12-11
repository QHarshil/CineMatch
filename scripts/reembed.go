package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// catalogClient reads and updates catalog rows through PostgREST with the
// service key.
type catalogClient struct {
	client  *http.Client
	baseURL string
	key     string
}

// pendingMovie is a catalog row whose embedding is not from the current model.
type pendingMovie struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	Overview string `json:"overview"`
}

const tasteVectorPageSize = 1000

// reembedCatalog re-embeds, in place, every movies row whose embedding_model
// is not model, a batch at a time. Each row is saved with its model as soon as
// its batch returns, so a stopped run restarts with the rows it had not
// reached. Once no row is left it rebuilds every stored taste vector, which
// averages catalog vectors and would otherwise stay in the old space until the
// user's next like, and then the stored similar titles. dryRun counts the
// work and embeds nothing.
func reembedCatalog(ctx context.Context, catalog *catalogClient, embedder *documentEmbedder, model string, dryRun bool) error {
	pending, err := catalog.countPendingMovies(ctx, model)
	if err != nil {
		return err
	}
	batches := (pending + maxBatchTexts - 1) / maxBatchTexts
	slog.Info("re-embed plan", "model", model, "pending_rows", pending, "batches", batches,
		"minimum_minutes", (time.Duration(batches) * batchInterval).Round(time.Minute).Minutes(),
		"free_tier_days", (pending+freeTierRequestsPerDay-1)/freeTierRequestsPerDay)
	if dryRun {
		users, err := catalog.tasteVectorUsers(ctx)
		if err != nil {
			return err
		}
		slog.Info("dry-run mode: nothing embedded or written", "taste_vectors_to_rebuild", len(users))
		return nil
	}

	done := 0
	saved := make(map[string]bool, pending)
	for {
		rows, err := catalog.fetchPendingMovies(ctx, model, maxBatchTexts)
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			break
		}
		texts := make([]string, len(rows))
		for i, row := range rows {
			// A saved row that is still selected would be embedded forever.
			if saved[row.ID] {
				return fmt.Errorf("movie %s is still selected after its embedding was saved; stopping instead of embedding it again", row.ID)
			}
			texts[i] = buildEmbeddingText(row.Title, row.Overview)
		}
		vectors, embedErr := embedder.embedDocuments(ctx, texts)
		for i, vec := range vectors {
			if err := catalog.saveEmbedding(ctx, rows[i].ID, vec, model); err != nil {
				return err
			}
			saved[rows[i].ID] = true
			done++
		}
		slog.Info("re-embed progress", "done", done, "remaining", max(pending-done, 0), "total", pending)
		if embedErr != nil {
			return fmt.Errorf("after %d rows: %w", done, embedErr)
		}
	}
	slog.Info("catalog re-embedded", "rows", done, "model", model)
	if err := refreshTasteVectors(ctx, catalog); err != nil {
		return err
	}
	return refreshSimilarTitles(ctx, catalog)
}

// refreshTasteVectors rebuilds every stored taste vector from the current
// catalog vectors with the same SQL the backend calls after each like.
func refreshTasteVectors(ctx context.Context, catalog *catalogClient) error {
	users, err := catalog.tasteVectorUsers(ctx)
	if err != nil {
		return err
	}
	for i, userID := range users {
		if err := catalog.refreshTasteVector(ctx, userID); err != nil {
			return fmt.Errorf("after %d of %d taste vectors: %w", i, len(users), err)
		}
		if (i+1)%100 == 0 {
			slog.Info("taste vector progress", "done", i+1, "total", len(users))
		}
	}
	slog.Info("taste vectors rebuilt", "users", len(users))
	return nil
}

// pendingFilter selects rows not on model. A plain neq would skip rows from
// before migration 0016, whose embedding_model is null.
func pendingFilter(model string) string {
	return `(embedding_model.is.null,embedding_model.neq."` + model + `")`
}

func (c *catalogClient) countPendingMovies(ctx context.Context, model string) (int, error) {
	q := url.Values{"select": {"id"}, "or": {pendingFilter(model)}, "limit": {"1"}}
	resp, _, err := c.send(ctx, http.MethodGet, "/rest/v1/movies", q, nil, "count=exact")
	if err != nil {
		return 0, fmt.Errorf("counting rows to re-embed: %w", err)
	}
	// Content-Range is "0-0/1234", or "*/0" when nothing matches.
	contentRange := resp.Header.Get("Content-Range")
	total, err := strconv.Atoi(contentRange[strings.LastIndex(contentRange, "/")+1:])
	if err != nil {
		return 0, fmt.Errorf("counting rows to re-embed: Content-Range %q: %w", contentRange, err)
	}
	return total, nil
}

func (c *catalogClient) fetchPendingMovies(ctx context.Context, model string, limit int) ([]pendingMovie, error) {
	q := url.Values{
		"select": {"id,title,overview"},
		"or":     {pendingFilter(model)},
		"order":  {"id"},
		"limit":  {strconv.Itoa(limit)},
	}
	_, body, err := c.send(ctx, http.MethodGet, "/rest/v1/movies", q, nil, "")
	if err != nil {
		return nil, fmt.Errorf("reading rows to re-embed: %w", err)
	}
	var rows []pendingMovie
	if err := json.Unmarshal(body, &rows); err != nil {
		return nil, fmt.Errorf("decoding rows to re-embed: %w", err)
	}
	return rows, nil
}

func (c *catalogClient) saveEmbedding(ctx context.Context, id string, vector []float64, model string) error {
	q := url.Values{"id": {"eq." + id}}
	payload := map[string]any{"embedding": vector, "embedding_model": model}
	if _, _, err := c.send(ctx, http.MethodPatch, "/rest/v1/movies", q, payload, "return=minimal"); err != nil {
		return fmt.Errorf("saving embedding for movie %s: %w", id, err)
	}
	return nil
}

func (c *catalogClient) tasteVectorUsers(ctx context.Context) ([]string, error) {
	var users []string
	for offset := 0; ; offset += tasteVectorPageSize {
		q := url.Values{
			"select": {"user_id"},
			"order":  {"user_id"},
			"limit":  {strconv.Itoa(tasteVectorPageSize)},
			"offset": {strconv.Itoa(offset)},
		}
		_, body, err := c.send(ctx, http.MethodGet, "/rest/v1/user_embeddings", q, nil, "")
		if err != nil {
			return nil, fmt.Errorf("listing taste vectors: %w", err)
		}
		var page []struct {
			UserID string `json:"user_id"`
		}
		if err := json.Unmarshal(body, &page); err != nil {
			return nil, fmt.Errorf("decoding taste vectors: %w", err)
		}
		for _, row := range page {
			users = append(users, row.UserID)
		}
		if len(page) < tasteVectorPageSize {
			return users, nil
		}
	}
}

func (c *catalogClient) refreshTasteVector(ctx context.Context, userID string) error {
	payload := map[string]string{"p_user_id": userID}
	if _, _, err := c.send(ctx, http.MethodPost, "/rest/v1/rpc/refresh_user_embedding", nil, payload, ""); err != nil {
		return fmt.Errorf("rebuilding taste vector for %s: %w", userID, err)
	}
	return nil
}

// send makes one PostgREST call and returns the response with its body read.
func (c *catalogClient) send(ctx context.Context, method, path string, query url.Values, payload any, prefer string) (*http.Response, []byte, error) {
	var reqBody io.Reader
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			return nil, nil, fmt.Errorf("encoding request: %w", err)
		}
		reqBody = bytes.NewReader(encoded)
	}
	endpoint := c.baseURL + path
	if len(query) > 0 {
		endpoint += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, reqBody)
	if err != nil {
		return nil, nil, fmt.Errorf("building request: %w", err)
	}
	req.Header.Set("apikey", c.key)
	req.Header.Set("Authorization", "Bearer "+c.key)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if prefer != "" {
		req.Header.Set("Prefer", prefer)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, nil, fmt.Errorf("reading %s %s: %w", method, path, err)
	}
	if resp.StatusCode >= 300 {
		return nil, nil, fmt.Errorf("%s %s returned %d: %s", method, path, resp.StatusCode, string(body))
	}
	return resp, body, nil
}
