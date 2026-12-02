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
