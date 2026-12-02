package handlers_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/harshilc/cinematch-backend/db"
	"github.com/harshilc/cinematch-backend/handlers"
	"github.com/harshilc/cinematch-backend/middleware"
	"github.com/harshilc/cinematch-backend/search"
)

// Fallbacks served from the popular cache during a database outage must not
// be cached by the edge Worker, or the degraded answer outlives the outage.
func TestCatalogFallbacksAreNotPubliclyCached(t *testing.T) {
	down := errors.New("supabase unreachable")
	q := &stubQuerier{
		listMoviesFunc: func(context.Context, int, int) ([]db.Movie, error) { return nil, down },
		searchFunc:     func(context.Context, string, int) ([]db.Movie, error) { return nil, down },
	}
	titles := &stubTitleSearch{err: down}
	cache := &stubCache{movies: sampleMovies}

	r := chi.NewRouter()
	r.Use(middleware.SecurityHeaders())
	public := middleware.PublicCache(time.Minute, 5*time.Minute)
	r.With(public).Get("/movies", handlers.ListMovies(q, cache))
	r.With(public).Get("/search", handlers.SearchMovies(q, cache))
	r.With(public).Get("/discover", handlers.DiscoverTitles(titles, cache))

	for _, path := range []string{"/movies", "/search?q=incep", "/discover?q=incep"} {
		t.Run(path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want the 200 fallback", rec.Code)
			}
			if got := rec.Header().Get("Cache-Control"); got != "no-store" {
				t.Errorf("Cache-Control = %q, want no-store", got)
			}
		})
	}
}

// A keyword-only result served while the embedder is failing must not be
// cached by the edge, while a normal result is.
func TestDiscoverCachesOnlyFullResults(t *testing.T) {
	tests := []struct {
		name   string
		result search.Result
		want   string
	}{
		{name: "hybrid result is public", result: search.Result{Retrieval: search.RetrievalHybrid}, want: "public, max-age=60, s-maxage=300"},
		{name: "keyword-only by configuration is public", result: search.Result{Retrieval: search.RetrievalKeyword}, want: "public, max-age=60, s-maxage=300"},
		{name: "degraded result is not cached", result: search.Result{Retrieval: search.RetrievalKeyword, Degraded: true}, want: "no-store"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := chi.NewRouter()
			r.Use(middleware.SecurityHeaders())
			r.With(middleware.PublicCache(time.Minute, 5*time.Minute)).
				Get("/discover", handlers.DiscoverTitles(&stubTitleSearch{result: tc.result}, &stubCache{}))
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/discover?q=slow+burn", nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", rec.Code)
			}
			if got := rec.Header().Get("Cache-Control"); got != tc.want {
				t.Errorf("Cache-Control = %q, want %q", got, tc.want)
			}
		})
	}
}
