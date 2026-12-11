package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
)

// similarTitlesBatch is how many titles one refresh_title_similarities call
// recomputes. Each title is one HNSW scan: about 80 ms on the free-tier
// database with part of the index in swap, and up to about 600 ms with all of
// it there. PostgREST stops a statement at 8 s.
const similarTitlesBatch = 10

// refreshSimilarTitles recomputes the stored nearest neighbours of every
// title in id order, similarTitlesBatch titles per call. Title pages read
// these rows through similar_titles, so a run that writes embeddings ends
// with this, and a failed refresh can be rerun alone with --refresh-similar.
func refreshSimilarTitles(ctx context.Context, catalog *catalogClient) error {
	after := ""
	batches := 0
	for {
		last, err := catalog.refreshSimilarBatch(ctx, after, similarTitlesBatch)
		if err != nil {
			return fmt.Errorf("batch %d of similar titles: %w", batches+1, err)
		}
		if last == "" {
			break
		}
		after = last
		batches++
		if batches%50 == 0 {
			slog.Info("similar-title progress", "batches", batches)
		}
	}
	slog.Info("similar titles refreshed", "batches", batches)
	return nil
}

// refreshSimilarBatch recomputes up to limit titles after the id after, or
// from the first title when after is empty, and returns the last id covered,
// or "" once no title is left.
func (c *catalogClient) refreshSimilarBatch(ctx context.Context, after string, limit int) (string, error) {
	payload := map[string]any{"p_after": nil, "p_limit": limit}
	if after != "" {
		payload["p_after"] = after
	}
	_, body, err := c.send(ctx, http.MethodPost, "/rest/v1/rpc/refresh_title_similarities", nil, payload, "")
	if err != nil {
		return "", fmt.Errorf("refreshing similar titles: %w", err)
	}
	var last *string
	if err := json.Unmarshal(body, &last); err != nil {
		return "", fmt.Errorf("decoding the last refreshed title: %w", err)
	}
	if last == nil {
		return "", nil
	}
	// Postgres orders uuids by their bytes, the same order as their lowercase
	// text, so each batch must end past the last.
	if *last == "" || (after != "" && *last <= after) {
		return "", fmt.Errorf("refresh_title_similarities returned %q after %q; stopping instead of looping", *last, after)
	}
	return *last, nil
}
