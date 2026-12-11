// Package search runs natural-language retrieval over the catalog. It embeds
// the query when an embedder is available and degrades to keyword and title
// matching when it is not, so search keeps working without an embedding key,
// after the daily embedding budget is spent, or when Gemini answers 429.
package search

import (
	"context"
	"errors"
	"log/slog"

	"github.com/harshilc/cinematch-backend/db"
	"github.com/harshilc/cinematch-backend/embed"
)

// Retrieval modes reported to clients so the UI can say how results matched.
const (
	RetrievalHybrid  = "hybrid"  // semantic + keyword + title
	RetrievalKeyword = "keyword" // no query vector available
)

// Store runs the hybrid retrieval query. Implemented by db.SupabaseClient.
type Store interface {
	HybridSearch(ctx context.Context, query string, embedding []float32, limit int, f db.SearchFilters) ([]db.SearchHit, error)
}

// Result holds ranked hits and the retrieval mode that produced them.
type Result struct {
	Hits      []db.SearchHit
	Retrieval string
	// Degraded reports that the query vector was unavailable although an
	// embedder is configured, so the hits are worse than usual and should not
	// be cached.
	Degraded bool
}

// Service combines query embedding with hybrid retrieval.
type Service struct {
	store    Store
	embedder embed.Embedder
}

type keywordOnlyKey struct{}

// WithoutQueryEmbedding marks a search to run keyword-only even when an
// embedder is configured, so the query never reaches Gemini.
func WithoutQueryEmbedding(ctx context.Context) context.Context {
	return context.WithValue(ctx, keywordOnlyKey{}, true)
}

func queryEmbeddingAllowed(ctx context.Context) bool {
	keywordOnly, _ := ctx.Value(keywordOnlyKey{}).(bool)
	return !keywordOnly
}

// NewService returns a search service. A nil embedder runs keyword-only.
func NewService(store Store, embedder embed.Embedder) *Service {
	return &Service{store: store, embedder: embedder}
}

// Search embeds q and runs hybrid retrieval. Embedding failures are logged
// and the search continues keyword-only; database failures are returned.
func (s *Service) Search(ctx context.Context, q string, limit int, f db.SearchFilters) (Result, error) {
	var vec []float32
	retrieval, degraded := RetrievalKeyword, false
	if s.embedder != nil && queryEmbeddingAllowed(ctx) {
		v, err := s.embedder.Embed(ctx, q)
		switch {
		case err == nil:
			vec, retrieval = v, RetrievalHybrid
		case errors.Is(err, context.Canceled):
			return Result{}, err
		default:
			degraded = true
			slog.Warn("query embedding unavailable, using keyword search", "error", err)
		}
	}
	hits, err := s.store.HybridSearch(ctx, q, vec, limit, f)
	if err != nil {
		return Result{}, err
	}
	if hits == nil {
		hits = []db.SearchHit{}
	}
	return Result{Hits: hits, Retrieval: retrieval, Degraded: degraded}, nil
}
