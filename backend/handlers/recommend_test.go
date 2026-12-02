package handlers_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/harshilc/cinematch-backend/db"
	"github.com/harshilc/cinematch-backend/handlers"
	"github.com/harshilc/cinematch-backend/middleware"
	"github.com/harshilc/cinematch-backend/ranker"
)

// stubRanker implements handlers.MovieRanker for tests.
type stubRanker struct {
	rankFunc func(ctx context.Context, candidates []db.MovieCandidate, topN int, user ranker.UserContext) (*ranker.RankResponse, error)
}

func (s *stubRanker) Rank(ctx context.Context, candidates []db.MovieCandidate, topN int, user ranker.UserContext) (*ranker.RankResponse, error) {
	return s.rankFunc(ctx, candidates, topN, user)
}

// successRanker returns the first topN candidates in order with dummy scores.
func successRanker() *stubRanker {
	return &stubRanker{
		rankFunc: func(_ context.Context, candidates []db.MovieCandidate, topN int, _ ranker.UserContext) (*ranker.RankResponse, error) {
			n := topN
			if len(candidates) < n {
				n = len(candidates)
			}
			ranked := make([]ranker.RankedMovie, n)
			for i, c := range candidates[:n] {
				ranked[i] = ranker.RankedMovie{MovieID: c.ID, Score: 0.9 - float64(i)*0.01, Rank: i + 1}
			}
			return &ranker.RankResponse{Ranked: ranked, ModelVersion: "test-v1"}, nil
		},
	}
}

func failingRanker() *stubRanker {
	return &stubRanker{
		rankFunc: func(_ context.Context, _ []db.MovieCandidate, _ int, _ ranker.UserContext) (*ranker.RankResponse, error) {
			return nil, errors.New("ranker connection refused")
		},
	}
}

func TestRecommendForUser(t *testing.T) {
	validUserID := "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"

	tests := []struct {
		name          string
		authenticated bool
		candidates    []db.MovieCandidate
		candidatesErr error
		emptyCache    bool
		popularMovies []db.Movie
		popularErr    error
		ranker        *stubRanker
		wantStatus    int
		wantSource    string
		wantVersion   string
		wantCount     int
	}{
		{
			name:          "returns personalized results via ranker",
			authenticated: true,
			candidates:    []db.MovieCandidate{{Movie: sampleMovies[0], Similarity: 0.95}},
			ranker:        successRanker(),
			wantStatus:    http.StatusOK,
			wantSource:    "personalized",
			wantVersion:   "test-v1",
			wantCount:     1,
		},
		{
			name:          "falls back to similarity order when ranker fails",
			authenticated: true,
			candidates:    []db.MovieCandidate{{Movie: sampleMovies[0], Similarity: 0.95}},
			ranker:        failingRanker(),
			wantStatus:    http.StatusOK,
			wantSource:    "similarity_fallback",
			wantCount:     1,
		},
		{
			name:          "serves cached popular titles to a cold-start user without a database read",
			authenticated: true,
			ranker:        successRanker(),
			wantStatus:    http.StatusOK,
			wantSource:    "popular",
			wantCount:     len(sampleMovies),
		},
		{
			name:          "lists popular titles for a cold-start user when the cache is empty",
			authenticated: true,
			emptyCache:    true,
			popularMovies: sampleMovies[:1],
			ranker:        successRanker(),
			wantStatus:    http.StatusOK,
			wantSource:    "popular",
			wantCount:     1,
		},
		{
			name:          "returns 500 for a cold-start user when cache and database both fail",
			authenticated: true,
			emptyCache:    true,
			popularErr:    errors.New("db error"),
			ranker:        successRanker(),
			wantStatus:    http.StatusInternalServerError,
		},
		{
			name:          "returns 401 when not authenticated",
			authenticated: false,
			ranker:        successRanker(),
			wantStatus:    http.StatusUnauthorized,
		},
		{
			name:          "serves cached popular titles when retrieval fails",
			authenticated: true,
			candidatesErr: errors.New("rpc error"),
			ranker:        successRanker(),
			wantStatus:    http.StatusOK,
			wantSource:    "popular",
			wantCount:     len(sampleMovies),
		},
		{
			name:          "returns 500 when retrieval fails and the cache is empty",
			authenticated: true,
			candidatesErr: errors.New("rpc error"),
			emptyCache:    true,
			ranker:        successRanker(),
			wantStatus:    http.StatusInternalServerError,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			q := &stubQuerier{
				matchMoviesForUser: func(_ context.Context, _ string, _ int) ([]db.MovieCandidate, error) {
					return tc.candidates, tc.candidatesErr
				},
			}
			// Left nil when the cache is warm, so a database read panics.
			if tc.emptyCache {
				q.listMoviesFunc = func(_ context.Context, _, _ int) ([]db.Movie, error) {
					return tc.popularMovies, tc.popularErr
				}
			}
			cache := &stubCache{movies: sampleMovies}
			if tc.emptyCache {
				cache = &stubCache{}
			}

			req := httptest.NewRequest(http.MethodGet, "/recommend", nil)
			if tc.authenticated {
				req = req.WithContext(middleware.WithUserID(req.Context(), validUserID))
			}
			rec := httptest.NewRecorder()
			handlers.RecommendForUser(handlers.NewRecommendationPipeline(q, tc.ranker, cache)).ServeHTTP(rec, req)

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d", rec.Code, tc.wantStatus)
			}
			if tc.wantSource == "" {
				return
			}
			var body struct {
				Movies       []db.Movie `json:"movies"`
				Source       string     `json:"source"`
				ModelVersion string     `json:"model_version"`
			}
			if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
				t.Fatalf("decoding response: %v", err)
			}
			if body.Source != tc.wantSource {
				t.Errorf("source = %q, want %q", body.Source, tc.wantSource)
			}
			if tc.wantVersion != "" && body.ModelVersion != tc.wantVersion {
				t.Errorf("model_version = %q, want %q", body.ModelVersion, tc.wantVersion)
			}
			if len(body.Movies) != tc.wantCount {
				t.Errorf("returned %d movies, want %d", len(body.Movies), tc.wantCount)
			}
		})
	}
}

func TestRecommendRetrievesFiftyCandidatesAndExplainsPicks(t *testing.T) {
	firstID := "aaaaaaaa-0000-0000-0000-000000000001"
	secondID := "aaaaaaaa-0000-0000-0000-000000000002"
	likedID := "aaaaaaaa-0000-0000-0000-000000000009"
	var requestedCount int
	var explainedIDs []string
	q := &stubQuerier{
		matchMoviesForUser: func(_ context.Context, userID string, limit int) ([]db.MovieCandidate, error) {
			if userID != "user-1" {
				t.Errorf("retrieval for user %q", userID)
			}
			requestedCount = limit
			return []db.MovieCandidate{
				{Movie: db.Movie{ID: firstID, Title: "Near Pick"}, Similarity: 0.82},
				{Movie: db.Movie{ID: secondID, Title: "Far Pick"}, Similarity: 0.71},
			}, nil
		},
		nearestLikedTitles: func(_ context.Context, _ string, ids []string) ([]db.LikedMatch, error) {
			explainedIDs = ids
			return []db.LikedMatch{{MovieID: secondID, LikedID: likedID, LikedTitle: "Liked Title", Similarity: 0.83}}, nil
		},
	}
	// The ranker reverses retrieval order and returns only the top pick.
	topOnlyRanker := &stubRanker{rankFunc: func(_ context.Context, candidates []db.MovieCandidate, _ int, _ ranker.UserContext) (*ranker.RankResponse, error) {
		last := candidates[len(candidates)-1]
		return &ranker.RankResponse{
			Ranked:       []ranker.RankedMovie{{MovieID: last.ID, Rank: 1, Factors: []ranker.Factor{{Feature: "similarity", Contribution: 0.21}}}},
			ModelVersion: "lambdamart-v1",
		}, nil
	}}

	feed, err := handlers.NewRecommendationPipeline(q, topOnlyRanker, &stubCache{}).Recommend(context.Background(), "user-1")
	if err != nil {
		t.Fatal(err)
	}
	if requestedCount != 50 {
		t.Errorf("requested %d candidates, want 50", requestedCount)
	}
	if len(explainedIDs) != 2 {
		t.Errorf("liked-title lookup covered %v, want every candidate", explainedIDs)
	}
	if len(feed.Movies) != 1 || feed.Movies[0].ID != secondID {
		t.Fatalf("movies = %+v", feed.Movies)
	}
	if len(feed.Explanations) != 1 {
		t.Errorf("explanations for %d titles, want only the returned one", len(feed.Explanations))
	}
	exp, ok := feed.Explanations[secondID]
	if !ok || exp.Similarity != 0.71 || exp.BecauseYouLiked == nil || exp.BecauseYouLiked.ID != likedID {
		t.Fatalf("explanation = %+v", exp)
	}
	if len(exp.Factors) != 1 || exp.Factors[0].Feature != "similarity" {
		t.Errorf("factors = %+v", exp.Factors)
	}
}

// Each read in a pair waits for the other to start, so in either sequential
// order the first read times out and the test fails.
func TestRecommendOverlapsIndependentReads(t *testing.T) {
	matchStarted, statsStarted := make(chan struct{}), make(chan struct{})
	rankStarted, likedStarted := make(chan struct{}), make(chan struct{})
	waitFor := func(started <-chan struct{}, what string) {
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Errorf("%s did not start while the other read was in flight", what)
		}
	}
	q := &stubQuerier{
		matchMoviesForUser: func(context.Context, string, int) ([]db.MovieCandidate, error) {
			close(matchStarted)
			waitFor(statsStarted, "user stats")
			return []db.MovieCandidate{{Movie: db.Movie{ID: "m1"}, Similarity: 0.6}}, nil
		},
		userInteractionStats: func(context.Context, string) (db.UserStats, error) {
			close(statsStarted)
			waitFor(matchStarted, "retrieval")
			return db.UserStats{Total: 4, LikeRatio: 0.75}, nil
		},
		nearestLikedTitles: func(context.Context, string, []string) ([]db.LikedMatch, error) {
			close(likedStarted)
			waitFor(rankStarted, "ranking")
			return nil, nil
		},
	}
	var gotUser ranker.UserContext
	overlappingRanker := &stubRanker{rankFunc: func(ctx context.Context, candidates []db.MovieCandidate, topN int, user ranker.UserContext) (*ranker.RankResponse, error) {
		close(rankStarted)
		waitFor(likedStarted, "liked-title lookup")
		gotUser = user
		return successRanker().rankFunc(ctx, candidates, topN, user)
	}}

	feed, err := handlers.NewRecommendationPipeline(q, overlappingRanker, &stubCache{}).Recommend(context.Background(), "user-1")
	if err != nil {
		t.Fatal(err)
	}
	if feed.Source != "personalized" || gotUser.InteractionCount != 4 || gotUser.LikeRatio != 0.75 {
		t.Errorf("source %q, ranker user context %+v", feed.Source, gotUser)
	}
}

func TestRecommendExplanationsSurviveALikedTitleLookupFailure(t *testing.T) {
	q := &stubQuerier{
		matchMoviesForUser: func(context.Context, string, int) ([]db.MovieCandidate, error) {
			return []db.MovieCandidate{{Movie: db.Movie{ID: "m1"}, Similarity: 0.6}}, nil
		},
		nearestLikedTitles: func(context.Context, string, []string) ([]db.LikedMatch, error) {
			return nil, errors.New("rpc failed")
		},
	}
	feed, err := handlers.NewRecommendationPipeline(q, failingRanker(), &stubCache{}).Recommend(context.Background(), "user-1")
	if err != nil {
		t.Fatal(err)
	}
	if feed.Source != "similarity_fallback" || feed.Explanations["m1"].Similarity != 0.6 || feed.Explanations["m1"].BecauseYouLiked != nil {
		t.Errorf("feed = %+v", feed)
	}
}

func TestRecommendUsesNeutralUserFeaturesWhenStatsFail(t *testing.T) {
	q := &stubQuerier{
		matchMoviesForUser: func(context.Context, string, int) ([]db.MovieCandidate, error) {
			return []db.MovieCandidate{{Movie: db.Movie{ID: "m1"}, Similarity: 0.6}}, nil
		},
		userInteractionStats: func(context.Context, string) (db.UserStats, error) {
			return db.UserStats{}, errors.New("db error")
		},
	}
	var gotUser ranker.UserContext
	recordingRanker := &stubRanker{rankFunc: func(ctx context.Context, candidates []db.MovieCandidate, topN int, user ranker.UserContext) (*ranker.RankResponse, error) {
		gotUser = user
		return successRanker().rankFunc(ctx, candidates, topN, user)
	}}
	if _, err := handlers.NewRecommendationPipeline(q, recordingRanker, &stubCache{}).Recommend(context.Background(), "user-1"); err != nil {
		t.Fatal(err)
	}
	if gotUser.LikeRatio != 0.5 || gotUser.InteractionCount != 0 {
		t.Errorf("ranker user context = %+v, want the neutral default", gotUser)
	}
}
