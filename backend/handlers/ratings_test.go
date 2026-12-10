package handlers_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/harshilc/cinematch-backend/db"
	"github.com/harshilc/cinematch-backend/handlers"
	"github.com/harshilc/cinematch-backend/middleware"
	"github.com/harshilc/cinematch-backend/omdb"
)

type stubFetcher struct {
	ratings *omdb.Ratings
	err     error
	called  bool
}

func (s *stubFetcher) Fetch(_ context.Context, _ string, _ int, _ string) (*omdb.Ratings, error) {
	s.called = true
	return s.ratings, s.err
}

func TestGetMovieRatings(t *testing.T) {
	validID := "11111111-1111-1111-1111-111111111111"
	imdb := 8.5
	rt := 91

	tests := []struct {
		name       string
		id         string
		movie      *db.Movie
		movieErr   error
		ratings    *omdb.Ratings
		fetchErr   error
		nilFetcher bool
		wantStatus int
		wantIMDb   *float64
		wantRT     *int
	}{
		{
			name:       "returns omdb ratings",
			id:         validID,
			movie:      &db.Movie{ID: validID, Title: "Inception", ReleaseYear: 2010},
			ratings:    &omdb.Ratings{IMDb: &imdb, RT: &rt},
			wantStatus: http.StatusOK,
			wantIMDb:   &imdb,
			wantRT:     &rt,
		},
		{
			name:       "invalid uuid is rejected",
			id:         "not-a-uuid",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "missing movie is 404",
			id:         validID,
			movie:      nil,
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "omdb error degrades to empty body",
			id:         validID,
			movie:      &db.Movie{ID: validID, Title: "Obscure", ReleaseYear: 1999},
			fetchErr:   errors.New("omdb down"),
			wantStatus: http.StatusOK,
		},
		{
			name:       "no key configured returns empty body",
			id:         validID,
			nilFetcher: true,
			wantStatus: http.StatusOK,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			q := &stubQuerier{
				getMovieByIDFunc: func(_ context.Context, _ string) (*db.Movie, error) {
					return tc.movie, tc.movieErr
				},
			}
			var fetcher handlers.RatingsFetcher
			if !tc.nilFetcher {
				fetcher = &stubFetcher{ratings: tc.ratings, err: tc.fetchErr}
			}

			r := chi.NewRouter()
			r.Get("/movies/{id}/ratings", handlers.GetMovieRatings(q, fetcher, omdb.NewCache(time.Minute, time.Minute)))

			req := httptest.NewRequest(http.MethodGet, "/movies/"+tc.id+"/ratings", nil)
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d", rec.Code, tc.wantStatus)
			}
			if tc.wantStatus != http.StatusOK {
				return
			}

			var got omdb.Ratings
			if err := json.NewDecoder(rec.Body).Decode(&got); err != nil {
				t.Fatalf("decoding response: %v", err)
			}
			if (got.IMDb == nil) != (tc.wantIMDb == nil) {
				t.Fatalf("imdb_rating presence mismatch: got %v want %v", got.IMDb, tc.wantIMDb)
			}
			if got.IMDb != nil && *got.IMDb != *tc.wantIMDb {
				t.Errorf("imdb_rating = %v, want %v", *got.IMDb, *tc.wantIMDb)
			}
			if (got.RT == nil) != (tc.wantRT == nil) {
				t.Fatalf("rt_rating presence mismatch: got %v want %v", got.RT, tc.wantRT)
			}
			if got.RT != nil && *got.RT != *tc.wantRT {
				t.Errorf("rt_rating = %v, want %v", *got.RT, *tc.wantRT)
			}
		})
	}
}

func TestGetMovieRatingsServesCache(t *testing.T) {
	cachedID := "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	// Upper- and mixed-case forms of the cached ID must hit the same entry.
	for _, requestID := range []string{cachedID, "AAAAAAAA-BBBB-4CCC-8DDD-EEEEEEEEEEEE", "aAaAaAaA-bBbB-4cCc-8dDd-eEeEeEeEeEeE"} {
		t.Run(requestID, func(t *testing.T) {
			imdb := 7.7
			cache := omdb.NewCache(time.Minute, time.Minute)
			cache.Set(cachedID, &omdb.Ratings{IMDb: &imdb})

			// A fetcher that would error, plus a querier that fails the test if called,
			// proves the cache short-circuits before any OMDb lookup.
			fetcher := &stubFetcher{err: errors.New("should not be called")}
			q := &stubQuerier{
				getMovieByIDFunc: func(_ context.Context, _ string) (*db.Movie, error) {
					t.Fatal("GetMovieByID should not run on a cache hit")
					return nil, nil
				},
			}

			r := chi.NewRouter()
			r.Get("/movies/{id}/ratings", handlers.GetMovieRatings(q, fetcher, cache))
			req := httptest.NewRequest(http.MethodGet, "/movies/"+requestID+"/ratings", nil)
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", rec.Code)
			}
			if fetcher.called {
				t.Error("fetcher was called despite a cache hit")
			}
		})
	}
}

func TestGetMovieRatingsCachesLookups(t *testing.T) {
	validID := "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	imdb := 8.3
	tests := []struct {
		name       string
		ratings    *omdb.Ratings
		fetchErr   error
		wantCached bool
	}{
		{name: "omdb answer is cached", ratings: &omdb.Ratings{IMDb: &imdb}, wantCached: true},
		{name: "omdb error is cached", fetchErr: errors.New("omdb down"), wantCached: true},
		{name: "omdb pause is cached", fetchErr: omdb.ErrPaused, wantCached: true},
		{name: "client disconnect is not cached", fetchErr: context.Canceled, wantCached: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			q := &stubQuerier{
				getMovieByIDFunc: func(_ context.Context, _ string) (*db.Movie, error) {
					return &db.Movie{ID: validID, Title: "Heat", ReleaseYear: 1995}, nil
				},
			}
			cache := omdb.NewCache(time.Hour, time.Minute)
			r := chi.NewRouter()
			r.Get("/movies/{id}/ratings", handlers.GetMovieRatings(q, &stubFetcher{ratings: tc.ratings, err: tc.fetchErr}, cache))
			// An upper-case request must store under the lower-case ID that
			// every later spelling of it reads.
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/movies/"+strings.ToUpper(validID)+"/ratings", nil))

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", rec.Code)
			}
			if _, _, cached := cache.Get(validID); cached != tc.wantCached {
				t.Errorf("cached = %v, want %v", cached, tc.wantCached)
			}
		})
	}
}

// A degraded answer must not be cached for a day at the edge, whether it comes
// from OMDb or from the in-memory record of a failed lookup.
func TestGetMovieRatingsCachesOnlyRealAnswers(t *testing.T) {
	validID := "11111111-1111-1111-1111-111111111111"
	imdb := 8.1
	tests := []struct {
		name    string
		fetcher handlers.RatingsFetcher
		want    string
	}{
		{name: "omdb answer is public", fetcher: &stubFetcher{ratings: &omdb.Ratings{IMDb: &imdb}}, want: "public, max-age=3600, s-maxage=86400"},
		{name: "omdb failure is not cached", fetcher: &stubFetcher{err: errors.New("omdb down")}, want: "no-store"},
		{name: "missing key is not cached", fetcher: nil, want: "no-store"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			q := &stubQuerier{
				getMovieByIDFunc: func(_ context.Context, _ string) (*db.Movie, error) {
					return &db.Movie{ID: validID, Title: "Heat", ReleaseYear: 1995}, nil
				},
			}
			r := chi.NewRouter()
			r.Use(middleware.SecurityHeaders())
			r.With(middleware.PublicCache(time.Hour, 24*time.Hour)).
				Get("/movies/{id}/ratings", handlers.GetMovieRatings(q, tc.fetcher, omdb.NewCache(time.Hour, time.Minute)))
			for _, attempt := range []string{"first view", "repeat view"} {
				rec := httptest.NewRecorder()
				r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/movies/"+validID+"/ratings", nil))
				if got := rec.Header().Get("Cache-Control"); got != tc.want {
					t.Errorf("%s: Cache-Control = %q, want %q", attempt, got, tc.want)
				}
			}
		})
	}
}
