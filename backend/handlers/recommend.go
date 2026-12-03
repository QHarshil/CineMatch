package handlers

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"sync"

	"github.com/harshilc/cinematch-backend/db"
	"github.com/harshilc/cinematch-backend/middleware"
	"github.com/harshilc/cinematch-backend/ranker"
)

const (
	retrievalCandidateCount = 50 // Stage-1: candidates passed to the ranker
	recommendedMovieCount   = 20 // final count returned after ranking
	// rrfK is the usual reciprocal rank fusion constant, as in hybrid search.
	rrfK = 60
)

// MovieRanker re-scores Stage-1 candidates via the Python ranker service.
// Implemented by ranker.Client; stubbed in tests.
type MovieRanker interface {
	Rank(ctx context.Context, candidates []db.MovieCandidate, topN int, user ranker.UserContext) (*ranker.RankResponse, error)
}

// RecommendationStore is the data the pipeline reads. Implemented by
// db.SupabaseClient.
type RecommendationStore interface {
	MatchMoviesForUser(ctx context.Context, userID string, limit int) ([]db.MovieCandidate, error)
	ListMovies(ctx context.Context, limit, offset int) ([]db.Movie, error)
	UserInteractionStats(ctx context.Context, userID string) (db.UserStats, error)
	NearestLikedTitles(ctx context.Context, userID string, movieIDs []string) ([]db.LikedMatch, error)
}

// NeighborRetriever finds the titles whose EASE top-20 neighbours include the
// user's latest likes and watches (migration 0018). Implemented by
// db.SupabaseClient.
type NeighborRetriever interface {
	MatchMoviesByNeighbors(ctx context.Context, userID string, limit int) ([]db.NeighborCandidate, error)
}

// Recommendation is a ranked feed plus how it was produced.
type Recommendation struct {
	Movies       []db.Movie `json:"movies"`
	Source       string     `json:"source"` // "personalized" | "popular" | "similarity_fallback"
	ModelVersion string     `json:"model_version,omitempty"`
	// Retrieval names the candidate sources of a personalized feed: "knn",
	// or "knn+neighbors" when neighbour retrieval added candidates.
	Retrieval string `json:"retrieval,omitempty"`
	// Explanations are keyed by movie ID; absent for popular feeds.
	Explanations map[string]Explanation `json:"explanations,omitempty"`
}

// Explanation says why a title was recommended.
type Explanation struct {
	// Similarity is the cosine similarity between the title and the taste vector.
	Similarity float64 `json:"similarity"`
	// BecauseYouLiked is the liked title closest to this one.
	BecauseYouLiked *LikedTitle `json:"because_you_liked,omitempty"`
	// Factors are the ranker features that raised the score, largest first.
	Factors []ranker.Factor `json:"factors,omitempty"`
}

// LikedTitle is a title the user liked, with its similarity to the pick.
type LikedTitle struct {
	ID         string  `json:"id"`
	Title      string  `json:"title"`
	Similarity float64 `json:"similarity"`
}

// pipelineError carries a message that is safe to return to clients.
type pipelineError string

func (e pipelineError) Error() string { return string(e) }

// RecommendationPipeline runs the two-stage pipeline:
//
//	Stage 1: match_movies_for_user RPC -> top-50 unseen titles near the taste vector
//	Stage 2: POST candidates to Python ranker -> re-scored top-20
//
// With neighbour retrieval on, Stage 1 also reads match_movies_by_neighbors
// and fuses both lists by reciprocal rank before ranking. A failed neighbour
// read leaves the Stage 1 list as it was.
//
// Cold-start fallback: users without a taste vector receive popular movies.
// Ranker fallback: if the ranker is unreachable, candidates are returned
// in retrieval order so recommendations stay available.
// Shared by GET /recommend and the assistant's recommendations tool.
type RecommendationPipeline struct {
	store     RecommendationStore
	ranker    MovieRanker
	cache     PopularCache
	neighbors NeighborRetriever
}

// PipelineOption configures a RecommendationPipeline.
type PipelineOption func(*RecommendationPipeline)

// WithNeighborRetrieval adds neighbour retrieval to Stage 1
// (RECOMMEND_CF_SOURCE=ease).
func WithNeighborRetrieval(neighbors NeighborRetriever) PipelineOption {
	return func(p *RecommendationPipeline) { p.neighbors = neighbors }
}

// NewRecommendationPipeline wires the pipeline's dependencies.
func NewRecommendationPipeline(store RecommendationStore, movieRanker MovieRanker, cache PopularCache, opts ...PipelineOption) *RecommendationPipeline {
	p := &RecommendationPipeline{store: store, ranker: movieRanker, cache: cache}
	for _, opt := range opts {
		opt(p)
	}
	return p
}

// Recommend returns the user's ranked feed. Reads that do not depend on each
// other run concurrently: retrieval with the ranker's user features, then
// ranking with the liked-title lookup for every candidate.
func (p *RecommendationPipeline) Recommend(ctx context.Context, userID string) (Recommendation, error) {
	var wg sync.WaitGroup
	var stats db.UserStats
	var statsErr error
	var neighbors []db.NeighborCandidate
	var neighborsErr error
	wg.Go(func() { stats, statsErr = p.store.UserInteractionStats(ctx, userID) })
	if p.neighbors != nil {
		wg.Go(func() {
			neighbors, neighborsErr = p.neighbors.MatchMoviesByNeighbors(ctx, userID, retrievalCandidateCount)
		})
	}
	candidates, err := p.store.MatchMoviesForUser(ctx, userID, retrievalCandidateCount)
	wg.Wait()
	if err != nil {
		// Supabase unreachable: serve cached popular movies instead of failing.
		slog.Warn("stage-1 retrieval failed, serving cached popular", "error", err)
		if cached := p.cache.Get(); cached != nil {
			return popularMoviesResponse(cached[:min(recommendedMovieCount, len(cached))]), nil
		}
		return Recommendation{}, pipelineError("failed to retrieve candidates")
	}
	if len(candidates) == 0 {
		return p.coldStart(ctx)
	}
	retrieval := "knn"
	if neighborsErr != nil {
		slog.Warn("neighbour retrieval failed, using stage-1 candidates only", "error", neighborsErr)
	} else if len(neighbors) > 0 {
		var added int
		candidates, added = fuseCandidates(candidates, neighbors, retrievalCandidateCount)
		if added > 0 {
			retrieval = "knn+neighbors"
		}
	}
	if statsErr != nil {
		slog.Warn("failed to load user stats for ranker, using defaults", "error", statsErr)
		stats = db.UserStats{LikeRatio: 0.5}
	}

	var liked map[string]*LikedTitle
	wg.Go(func() { liked = p.nearestLiked(ctx, userID, candidates) })
	ranked, err := p.ranker.Rank(ctx, candidates, recommendedMovieCount, ranker.UserContext{
		LikeRatio:        stats.LikeRatio,
		InteractionCount: stats.Total,
	})
	wg.Wait()
	if err != nil {
		slog.Warn("ranker unavailable, falling back to similarity order", "error", err)
		feed := similarityFallback(candidates, recommendedMovieCount)
		feed.Retrieval = retrieval
		feed.Explanations = explain(candidates, feed.Movies, nil, liked)
		return feed, nil
	}
	feed := rankedResponse(candidates, ranked)
	feed.Retrieval = retrieval
	feed.Explanations = explain(candidates, feed.Movies, ranked, liked)
	return feed, nil
}

// fuseCandidates merges the taste-vector list and the neighbour list by
// reciprocal rank fusion and keeps the best n. Both lists carry the same
// cosine to the taste vector, so a title in both keeps one candidate. Ties go
// to the lower movie ID so the order is stable. added counts the kept titles
// that only the neighbour list found.
func fuseCandidates(knn []db.MovieCandidate, neighbors []db.NeighborCandidate, n int) (fusedList []db.MovieCandidate, added int) {
	type fused struct {
		candidate db.MovieCandidate
		score     float64
		fromKNN   bool
	}
	byID := make(map[string]*fused, len(knn)+len(neighbors))
	order := make([]*fused, 0, len(knn)+len(neighbors))
	add := func(c db.MovieCandidate, rank int, fromKNN bool) {
		f, ok := byID[c.ID]
		if !ok {
			f = &fused{candidate: c, fromKNN: fromKNN}
			byID[c.ID] = f
			order = append(order, f)
		}
		f.score += 1 / float64(rrfK+rank+1)
	}
	for rank, c := range knn {
		add(c, rank, true)
	}
	for rank, c := range neighbors {
		add(c.MovieCandidate, rank, false)
	}
	slices.SortStableFunc(order, func(a, b *fused) int {
		if c := cmp.Compare(b.score, a.score); c != 0 {
			return c
		}
		return cmp.Compare(a.candidate.ID, b.candidate.ID)
	})
	fusedList = make([]db.MovieCandidate, 0, min(n, len(order)))
	for _, f := range order[:min(n, len(order))] {
		fusedList = append(fusedList, f.candidate)
		if !f.fromKNN {
			added++
		}
	}
	return fusedList, added
}

// coldStart serves popular titles to a user without a taste vector. The
// cache holds the same popularity order, so the database is read only when
// the cache is empty.
func (p *RecommendationPipeline) coldStart(ctx context.Context) (Recommendation, error) {
	if cached := p.cache.Get(); cached != nil {
		return popularMoviesResponse(cached[:min(recommendedMovieCount, len(cached))]), nil
	}
	movies, err := p.store.ListMovies(ctx, recommendedMovieCount, 0)
	if err != nil {
		slog.Warn("failed to load popular titles for cold start", "error", err)
		return Recommendation{}, pipelineError("failed to load recommendations")
	}
	return popularMoviesResponse(movies), nil
}

// nearestLiked finds the liked title closest to each candidate. It runs on
// all candidates so it can overlap the ranker call. It is best effort: on
// failure the explanations still carry similarity and factors.
func (p *RecommendationPipeline) nearestLiked(ctx context.Context, userID string, candidates []db.MovieCandidate) map[string]*LikedTitle {
	ids := make([]string, len(candidates))
	for i, c := range candidates {
		ids[i] = c.ID
	}
	matches, err := p.store.NearestLikedTitles(ctx, userID, ids)
	if err != nil {
		slog.Warn("failed to find nearest liked titles", "error", err)
		return nil
	}
	liked := make(map[string]*LikedTitle, len(matches))
	for _, m := range matches {
		liked[m.MovieID] = &LikedTitle{ID: m.LikedID, Title: m.LikedTitle, Similarity: m.Similarity}
	}
	return liked
}

// explain builds per-title explanations from retrieval similarity, ranker
// factors, and the closest liked title.
func explain(candidates []db.MovieCandidate, movies []db.Movie, ranked *ranker.RankResponse, liked map[string]*LikedTitle) map[string]Explanation {
	similarity := make(map[string]float64, len(candidates))
	for _, c := range candidates {
		similarity[c.ID] = c.Similarity
	}
	factors := map[string][]ranker.Factor{}
	if ranked != nil {
		for _, r := range ranked.Ranked {
			factors[r.MovieID] = r.Factors
		}
	}
	out := make(map[string]Explanation, len(movies))
	for _, m := range movies {
		out[m.ID] = Explanation{Similarity: similarity[m.ID], BecauseYouLiked: liked[m.ID], Factors: factors[m.ID]}
	}
	return out
}

// RecommendForUser handles GET /recommend with the two-stage pipeline.
func RecommendForUser(pipeline *RecommendationPipeline) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		userID, ok := middleware.UserIDFromContext(r.Context())
		if !ok {
			writeError(w, http.StatusUnauthorized, "authentication required")
			return
		}
		feed, err := pipeline.Recommend(r.Context(), userID)
		if err != nil {
			msg := "failed to load recommendations"
			var safe pipelineError
			if errors.As(err, &safe) {
				msg = safe.Error()
			}
			writeError(w, http.StatusInternalServerError, msg)
			return
		}
		writeJSON(w, http.StatusOK, feed)
	}
}

func popularMoviesResponse(movies []db.Movie) Recommendation {
	return Recommendation{Movies: movies, Source: "popular"}
}

// similarityFallback returns candidates in retrieval order (cosine order, or
// fused order with neighbour retrieval) when the ranker service is unreachable.
func similarityFallback(candidates []db.MovieCandidate, n int) Recommendation {
	if len(candidates) > n {
		candidates = candidates[:n]
	}
	movies := make([]db.Movie, len(candidates))
	for i, c := range candidates {
		movies[i] = c.Movie
	}
	return Recommendation{Movies: movies, Source: "similarity_fallback"}
}

// rankedResponse maps the ranker's scored results back to full Movie objects
// preserving the ranker's sort order.
func rankedResponse(candidates []db.MovieCandidate, ranked *ranker.RankResponse) Recommendation {
	movieByID := make(map[string]db.Movie, len(candidates))
	for _, c := range candidates {
		movieByID[c.ID] = c.Movie
	}

	movies := make([]db.Movie, 0, len(ranked.Ranked))
	for _, r := range ranked.Ranked {
		if m, ok := movieByID[r.MovieID]; ok {
			movies = append(movies, m)
		}
	}
	return Recommendation{
		Movies:       movies,
		Source:       "personalized",
		ModelVersion: ranked.ModelVersion,
	}
}
