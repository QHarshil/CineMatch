package db

import (
	"context"
	"fmt"
)

// ItemNeighbor is one EASE top-20 weight: how much liking MovieID adds to
// NeighborID. The research export writes these and replace_item_neighbors
// stores them (migration 0018).
type ItemNeighbor struct {
	MovieID    string  `json:"movie_id"`
	NeighborID string  `json:"neighbor_id"`
	Weight     float64 `json:"weight"`
}

// NeighborCandidate is a match_movies_by_neighbors row: the Stage 1 columns,
// with Similarity as the cosine to the user's taste vector, plus the summed
// neighbour weight that ordered it.
type NeighborCandidate struct {
	MovieCandidate
	NeighborScore float64 `json:"neighbor_score"`
}

// ReplaceItemNeighbors swaps every stored neighbour row for rows in one
// transaction and returns how many it stored. A rejected load leaves the
// previous rows in place.
func (c *SupabaseClient) ReplaceItemNeighbors(ctx context.Context, modelVersion string, rows []ItemNeighbor) (int, error) {
	payload := map[string]any{"p_model_version": modelVersion, "p_neighbors": rows}
	var loaded int
	if err := c.CallRPC(ctx, "replace_item_neighbors", payload, &loaded); err != nil {
		return 0, fmt.Errorf("replace_item_neighbors rpc: %w", err)
	}
	return loaded, nil
}

// MatchMoviesByNeighbors returns the unseen titles with the highest summed
// neighbour weight from the user's latest likes and watches, best first. A
// user with no history, or none that has neighbours, gets no rows.
func (c *SupabaseClient) MatchMoviesByNeighbors(ctx context.Context, userID string, limit int) ([]NeighborCandidate, error) {
	payload := map[string]any{"p_user_id": userID, "match_count": limit}
	var candidates []NeighborCandidate
	if err := c.CallRPC(ctx, "match_movies_by_neighbors", payload, &candidates); err != nil {
		return nil, fmt.Errorf("match_movies_by_neighbors rpc: %w", err)
	}
	return candidates, nil
}
