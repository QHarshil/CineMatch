package db

import (
	"context"
	"fmt"
	"net/url"
	"strings"
)

// movieEmbeddings fetches the stored embedding for each given movie ID.
func (c *SupabaseClient) movieEmbeddings(ctx context.Context, movieIDs []string) (map[string][]float32, error) {
	if len(movieIDs) == 0 {
		return map[string][]float32{}, nil
	}

	params := url.Values{}
	params.Set("select", "id,embedding")
	params.Set("id", "in.("+strings.Join(movieIDs, ",")+")")

	var rows []struct {
		ID        string `json:"id"`
		Embedding string `json:"embedding"`
	}
	if err := c.doGet(ctx, "movies", params, &rows); err != nil {
		return nil, fmt.Errorf("fetching movie embeddings: %w", err)
	}

	out := make(map[string][]float32, len(rows))
	for _, row := range rows {
		if row.Embedding == "" {
			continue
		}
		vec, err := parseVectorString(row.Embedding)
		if err != nil {
			return nil, fmt.Errorf("parsing embedding for movie %s: %w", row.ID, err)
		}
		out[row.ID] = vec
	}
	return out, nil
}

// RefreshUserEmbedding rebuilds a user's taste vector in the database from the
// titles they liked or watched, recent ones weighted more, and removes it when
// none are left so /recommend falls back to popular titles. The rule lives in
// refresh_user_embedding (migrations/0014) so no embedding leaves Supabase.
func (c *SupabaseClient) RefreshUserEmbedding(ctx context.Context, userID string) error {
	var stored bool
	if err := c.CallRPC(ctx, "refresh_user_embedding", map[string]string{"p_user_id": userID}, &stored); err != nil {
		return fmt.Errorf("refreshing taste vector for user %s: %w", userID, err)
	}
	return nil
}
