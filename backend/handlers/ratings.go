package handlers

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/harshilc/cinematch-backend/middleware"
	"github.com/harshilc/cinematch-backend/omdb"
)

// RatingsFetcher fetches aggregate IMDb/Rotten Tomatoes ratings for a title.
// *omdb.Client satisfies it; tests supply a stub.
type RatingsFetcher interface {
	Fetch(ctx context.Context, title string, year int, mediaType string) (*omdb.Ratings, error)
}

// RatingsCache caches ratings by movie ID. *omdb.Cache satisfies it.
type RatingsCache interface {
	Get(id string) (ratings *omdb.Ratings, failed, ok bool)
	Set(id string, ratings *omdb.Ratings)
	SetFailure(id string)
}

// GetMovieRatings handles GET /movies/{id}/ratings.
//
// It returns a title's IMDb and Rotten Tomatoes scores from OMDb, served from
// an in-memory cache after the first lookup. When OMDb is unconfigured or
// unreachable it returns null ratings, and the detail page hides them.
func GetMovieRatings(querier DBQuerier, fetcher RatingsFetcher, cache RatingsCache) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := chi.URLParam(r, "id")
		if !isValidUUID(id) {
			writeError(w, http.StatusBadRequest, "id must be a valid UUID")
			return
		}
		// The cache is keyed by ID, so case variants of one UUID must share an
		// entry or each costs an OMDb call.
		id = strings.ToLower(id)

		if cached, failed, ok := cache.Get(id); ok {
			// A remembered failure stands in for OMDb's answer, so it stays out
			// of shared caches like the failed response it replays.
			if failed {
				middleware.SkipPublicCache(w)
			}
			writeJSON(w, http.StatusOK, ratingsOrEmpty(cached))
			return
		}

		// No OMDb key configured.
		if fetcher == nil {
			middleware.SkipPublicCache(w)
			writeJSON(w, http.StatusOK, omdb.Ratings{})
			return
		}

		movie, err := querier.GetMovieByID(r.Context(), id)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to fetch movie")
			return
		}
		if movie == nil {
			writeError(w, http.StatusNotFound, "movie not found")
			return
		}

		ratings, err := fetcher.Fetch(r.Context(), movie.Title, movie.ReleaseYear, movie.MediaType)
		if err != nil {
			// A client that hung up says nothing about OMDb, so it is not cached.
			if !errors.Is(err, context.Canceled) {
				cache.SetFailure(id)
			}
			if !errors.Is(err, omdb.ErrPaused) {
				slog.Warn("omdb fetch failed", "movie_id", id, "error", err)
			}
			middleware.SkipPublicCache(w)
			writeJSON(w, http.StatusOK, omdb.Ratings{})
			return
		}

		// Cache successes and misses alike so a title is queried at most once per TTL.
		cache.Set(id, ratings)
		writeJSON(w, http.StatusOK, ratingsOrEmpty(ratings))
	}
}

// ratingsOrEmpty unwraps a possibly-nil Ratings, so the response is always a
// JSON object such as {"imdb_rating":null,"rt_rating":null}.
func ratingsOrEmpty(r *omdb.Ratings) omdb.Ratings {
	if r == nil {
		return omdb.Ratings{}
	}
	return *r
}
