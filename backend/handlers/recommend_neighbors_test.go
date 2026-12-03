package handlers_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/harshilc/cinematch-backend/db"
	"github.com/harshilc/cinematch-backend/handlers"
	"github.com/harshilc/cinematch-backend/ranker"
)

type stubNeighbors struct {
	match func(ctx context.Context, userID string, limit int) ([]db.NeighborCandidate, error)
}

func (s *stubNeighbors) MatchMoviesByNeighbors(ctx context.Context, userID string, limit int) ([]db.NeighborCandidate, error) {
	return s.match(ctx, userID, limit)
}

func knnCandidate(id string, similarity float64) db.MovieCandidate {
	return db.MovieCandidate{Movie: db.Movie{ID: id, Title: "Title " + id}, Similarity: similarity}
}

func neighborCandidate(id string, similarity, score float64) db.NeighborCandidate {
	return db.NeighborCandidate{MovieCandidate: knnCandidate(id, similarity), NeighborScore: score}
}

func knnStore(candidates ...db.MovieCandidate) *stubQuerier {
	return &stubQuerier{
		matchMoviesForUser: func(context.Context, string, int) ([]db.MovieCandidate, error) {
			return candidates, nil
		},
	}
}

func neighborsReturning(rows []db.NeighborCandidate, err error) *stubNeighbors {
	return &stubNeighbors{match: func(context.Context, string, int) ([]db.NeighborCandidate, error) {
		return rows, err
	}}
}

// recordingRanker passes candidates through in order and records them.
func recordingRanker(got *[]string) *stubRanker {
	return &stubRanker{rankFunc: func(ctx context.Context, candidates []db.MovieCandidate, topN int, user ranker.UserContext) (*ranker.RankResponse, error) {
		for _, c := range candidates {
			*got = append(*got, c.ID)
		}
		return successRanker().rankFunc(ctx, candidates, topN, user)
	}}
}

func ids(movies []db.Movie) []string {
	out := make([]string, len(movies))
	for i, m := range movies {
		out[i] = m.ID
	}
	return out
}

// Ranks are 0-based, so the first title in a list scores 1/61. c is third by
// the taste vector and first by neighbours, so it sums both; b and d tie at
// 1/62 and go in ID order.
func TestRecommendFusesNeighbourCandidatesByReciprocalRank(t *testing.T) {
	q := knnStore(knnCandidate("a", 0.9), knnCandidate("b", 0.8), knnCandidate("c", 0.7))
	var askedUser string
	var askedLimit int
	neighbors := &stubNeighbors{match: func(_ context.Context, userID string, limit int) ([]db.NeighborCandidate, error) {
		askedUser, askedLimit = userID, limit
		return []db.NeighborCandidate{neighborCandidate("c", 0.7, 2.0), neighborCandidate("d", 0.4, 1.5)}, nil
	}}
	var ranked []string
	feed, err := handlers.NewRecommendationPipeline(q, recordingRanker(&ranked), &stubCache{},
		handlers.WithNeighborRetrieval(neighbors)).Recommend(context.Background(), "user-1")
	if err != nil {
		t.Fatal(err)
	}
	if askedUser != "user-1" || askedLimit != 50 {
		t.Errorf("neighbour retrieval asked for %q with limit %d", askedUser, askedLimit)
	}
	if want := []string{"c", "a", "b", "d"}; !slices.Equal(ranked, want) {
		t.Errorf("ranker got %v, want %v", ranked, want)
	}
	if feed.Source != "personalized" || feed.Retrieval != "knn+neighbors" {
		t.Errorf("source %q, retrieval %q", feed.Source, feed.Retrieval)
	}
	if feed.Explanations["d"].Similarity != 0.4 || feed.Explanations["c"].Similarity != 0.7 {
		t.Errorf("explanations = %+v", feed.Explanations)
	}
}

func TestRecommendFusionKeepsTheBestFifty(t *testing.T) {
	var knn []db.MovieCandidate
	var neighbors []db.NeighborCandidate
	for i := range 50 {
		knn = append(knn, knnCandidate(fmt.Sprintf("k%02d", i), 0.5))
		neighbors = append(neighbors, neighborCandidate(fmt.Sprintf("n%02d", i), 0.3, 1))
	}
	var ranked []string
	_, err := handlers.NewRecommendationPipeline(knnStore(knn...), recordingRanker(&ranked), &stubCache{},
		handlers.WithNeighborRetrieval(neighborsReturning(neighbors, nil))).Recommend(context.Background(), "user-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(ranked) != 50 {
		t.Fatalf("ranker got %d candidates, want 50", len(ranked))
	}
	// Equal ranks tie, and k sorts before n, so the lists interleave.
	if want := []string{"k00", "n00", "k01", "n01"}; !slices.Equal(ranked[:4], want) {
		t.Errorf("first four %v, want %v", ranked[:4], want)
	}
	if ranked[49] != "n24" {
		t.Errorf("last kept %q, want n24", ranked[49])
	}
}

func TestRecommendKeepsStageOneWhenNeighboursAddNothing(t *testing.T) {
	for name, neighbors := range map[string]*stubNeighbors{
		"error":   neighborsReturning(nil, errors.New("rpc failed")),
		"no rows": neighborsReturning(nil, nil),
	} {
		t.Run(name, func(t *testing.T) {
			var ranked []string
			feed, err := handlers.NewRecommendationPipeline(knnStore(knnCandidate("b", 0.8), knnCandidate("a", 0.9)),
				recordingRanker(&ranked), &stubCache{}, handlers.WithNeighborRetrieval(neighbors)).Recommend(context.Background(), "user-1")
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(ranked, []string{"b", "a"}) || feed.Retrieval != "knn" || feed.Source != "personalized" {
				t.Errorf("ranker got %v, retrieval %q, source %q", ranked, feed.Retrieval, feed.Source)
			}
		})
	}
}

// Neighbours that only confirm Stage 1 titles reorder them but add none, so
// the feed still says knn.
func TestRecommendNeighboursThatAddNoTitleKeepTheKnnLabel(t *testing.T) {
	var ranked []string
	feed, err := handlers.NewRecommendationPipeline(knnStore(knnCandidate("b", 0.8), knnCandidate("a", 0.9)),
		recordingRanker(&ranked), &stubCache{},
		handlers.WithNeighborRetrieval(neighborsReturning([]db.NeighborCandidate{neighborCandidate("a", 0.9, 1)}, nil))).
		Recommend(context.Background(), "user-1")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ranked, []string{"a", "b"}) || feed.Retrieval != "knn" {
		t.Errorf("ranker got %v, retrieval %q", ranked, feed.Retrieval)
	}
}

func TestRecommendWithoutNeighbourRetrievalSaysKnn(t *testing.T) {
	feed, err := handlers.NewRecommendationPipeline(knnStore(knnCandidate("a", 0.9)), successRanker(), &stubCache{}).
		Recommend(context.Background(), "user-1")
	if err != nil {
		t.Fatal(err)
	}
	if feed.Retrieval != "knn" {
		t.Errorf("retrieval %q, want knn", feed.Retrieval)
	}
}

// A user with no taste vector stays on the popular feed: the neighbour list
// alone has no similarity feature for the ranker to read.
func TestRecommendNeighboursDoNotReplaceColdStart(t *testing.T) {
	feed, err := handlers.NewRecommendationPipeline(knnStore(), successRanker(), &stubCache{movies: sampleMovies},
		handlers.WithNeighborRetrieval(neighborsReturning([]db.NeighborCandidate{neighborCandidate("d", 0, 1)}, nil))).
		Recommend(context.Background(), "user-1")
	if err != nil {
		t.Fatal(err)
	}
	if feed.Source != "popular" || feed.Retrieval != "" {
		t.Errorf("source %q, retrieval %q", feed.Source, feed.Retrieval)
	}
}

func TestRecommendRankerFallbackKeepsTheFusedOrder(t *testing.T) {
	q := knnStore(knnCandidate("a", 0.9), knnCandidate("b", 0.8), knnCandidate("c", 0.7))
	neighbors := neighborsReturning([]db.NeighborCandidate{neighborCandidate("c", 0.7, 2.0), neighborCandidate("d", 0.4, 1.5)}, nil)
	feed, err := handlers.NewRecommendationPipeline(q, failingRanker(), &stubCache{},
		handlers.WithNeighborRetrieval(neighbors)).Recommend(context.Background(), "user-1")
	if err != nil {
		t.Fatal(err)
	}
	if got := ids(feed.Movies); !slices.Equal(got, []string{"c", "a", "b", "d"}) {
		t.Errorf("fallback order %v", got)
	}
	if feed.Source != "similarity_fallback" || feed.Retrieval != "knn+neighbors" {
		t.Errorf("source %q, retrieval %q", feed.Source, feed.Retrieval)
	}
}

// Each read waits for the other to start, so running them one after the
// other times out.
func TestRecommendReadsNeighboursAlongsideStageOne(t *testing.T) {
	knnStarted, neighborsStarted := make(chan struct{}), make(chan struct{})
	waitFor := func(started <-chan struct{}, what string) {
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Errorf("%s did not start while the other read was in flight", what)
		}
	}
	q := &stubQuerier{matchMoviesForUser: func(context.Context, string, int) ([]db.MovieCandidate, error) {
		close(knnStarted)
		waitFor(neighborsStarted, "neighbour retrieval")
		return []db.MovieCandidate{knnCandidate("a", 0.9)}, nil
	}}
	neighbors := &stubNeighbors{match: func(context.Context, string, int) ([]db.NeighborCandidate, error) {
		close(neighborsStarted)
		waitFor(knnStarted, "stage-1 retrieval")
		return nil, nil
	}}
	if _, err := handlers.NewRecommendationPipeline(q, successRanker(), &stubCache{},
		handlers.WithNeighborRetrieval(neighbors)).Recommend(context.Background(), "user-1"); err != nil {
		t.Fatal(err)
	}
}
