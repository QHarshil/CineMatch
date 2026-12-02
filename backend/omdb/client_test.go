package omdb

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// newTestClient points an OMDb client at a stub server returning canned JSON.
func newTestClient(t *testing.T, body string) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	c := NewClient("testkey")
	c.baseURL = srv.URL + "/"
	return c
}

func TestFetch(t *testing.T) {
	tests := []struct {
		name     string
		body     string
		wantIMDb *float64
		wantRT   *int
	}{
		{
			name:     "imdb and rotten tomatoes present",
			body:     `{"Response":"True","imdbRating":"8.8","Ratings":[{"Source":"Internet Movie Database","Value":"8.8/10"},{"Source":"Rotten Tomatoes","Value":"87%"}]}`,
			wantIMDb: ptrFloat(8.8),
			wantRT:   ptrInt(87),
		},
		{
			name:     "imdb present, no rotten tomatoes",
			body:     `{"Response":"True","imdbRating":"7.0","Ratings":[{"Source":"Internet Movie Database","Value":"7.0/10"}]}`,
			wantIMDb: ptrFloat(7.0),
			wantRT:   nil,
		},
		{
			name:     "imdb N/A is omitted",
			body:     `{"Response":"True","imdbRating":"N/A","Ratings":[]}`,
			wantIMDb: nil,
			wantRT:   nil,
		},
		{
			name:     "no match returns nil ratings",
			body:     `{"Response":"False","Error":"Movie not found!"}`,
			wantIMDb: nil,
			wantRT:   nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestClient(t, tc.body)
			got, err := c.Fetch(context.Background(), "Some Title", 2010, "movie")
			if err != nil {
				t.Fatalf("Fetch returned error: %v", err)
			}

			if tc.wantIMDb == nil && tc.wantRT == nil {
				// A "no match" body yields a nil Ratings; a matched body with no
				// usable scores yields a non-nil Ratings with nil fields. Either
				// way both scores must be absent.
				if got != nil && (got.IMDb != nil || got.RT != nil) {
					t.Fatalf("expected no scores, got %+v", got)
				}
				return
			}

			if got == nil {
				t.Fatal("expected ratings, got nil")
			}
			assertFloatPtr(t, "IMDb", got.IMDb, tc.wantIMDb)
			assertIntPtr(t, "RT", got.RT, tc.wantRT)
		})
	}
}

func TestFetchRequiresAPIKey(t *testing.T) {
	c := NewClient("")
	if _, err := c.Fetch(context.Background(), "Title", 2000, "movie"); err == nil {
		t.Fatal("expected error when api key is empty")
	}
}

func TestDefaultBaseURLUsesHTTPS(t *testing.T) {
	if !strings.HasPrefix(NewClient("k").baseURL, "https://") {
		t.Fatalf("base URL %q sends the key in clear text", NewClient("k").baseURL)
	}
}

func TestFetchErrorOmitsTheKey(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close() // every request now fails to connect
	c := NewClient("secret-omdb-key")
	c.baseURL = srv.URL + "/"

	_, err := c.Fetch(context.Background(), "Heat", 1995, "movie")
	if err == nil {
		t.Fatal("expected a connection error")
	}
	if strings.Contains(err.Error(), "secret-omdb-key") {
		t.Fatalf("error leaks the key: %v", err)
	}
}

func TestFetchPausesAfterTheKeyIsRejected(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"Response":"False","Error":"Request limit reached!"}`))
	}))
	t.Cleanup(srv.Close)
	now := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	c := NewClient("testkey")
	c.baseURL = srv.URL + "/"
	c.now = func() time.Time { return now }

	if _, err := c.Fetch(context.Background(), "Heat", 1995, "movie"); err == nil || errors.Is(err, ErrPaused) {
		t.Fatalf("first rejection: err = %v", err)
	}
	if _, err := c.Fetch(context.Background(), "Ronin", 1998, "movie"); !errors.Is(err, ErrPaused) {
		t.Fatalf("during the pause: err = %v, want ErrPaused", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("OMDb called %d times, want 1 while paused", hits.Load())
	}

	now = now.Add(rejectedPause + time.Second)
	_, _ = c.Fetch(context.Background(), "Ronin", 1998, "movie")
	if hits.Load() != 2 {
		t.Fatalf("OMDb called %d times, want a retry after the pause", hits.Load())
	}
}

func TestCache(t *testing.T) {
	now := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	c := NewCache(time.Hour, time.Minute)
	c.now = func() time.Time { return now }
	ratings := &Ratings{IMDb: ptrFloat(9.0)}

	if _, _, ok := c.Get("missing"); ok {
		t.Fatal("unknown id should be a miss")
	}

	c.Set("movie-1", ratings)
	c.SetFailure("movie-2")
	c.Set("movie-3", nil)
	if got, failed, ok := c.Get("movie-1"); !ok || failed || got != ratings {
		t.Fatalf("expected cache hit, got ok=%v failed=%v value=%+v", ok, failed, got)
	}
	if got, failed, ok := c.Get("movie-2"); !ok || !failed || got != nil {
		t.Fatalf("failed lookup: ok=%v failed=%v value=%+v, want a nil failed hit", ok, failed, got)
	}
	if got, failed, ok := c.Get("movie-3"); !ok || failed || got != nil {
		t.Fatalf("OMDb miss: ok=%v failed=%v value=%+v, want a nil hit that is not a failure", ok, failed, got)
	}

	now = now.Add(2 * time.Minute)
	if _, _, ok := c.Get("movie-2"); ok {
		t.Fatal("a failed lookup should expire after the failure TTL")
	}
	if _, _, ok := c.Get("movie-1"); !ok {
		t.Fatal("a lookup should outlive the failure TTL")
	}

	now = now.Add(time.Hour)
	if _, _, ok := c.Get("movie-1"); ok {
		t.Fatal("entry should expire after the TTL")
	}
}

func ptrFloat(f float64) *float64 { return &f }
func ptrInt(n int) *int           { return &n }

func assertFloatPtr(t *testing.T, label string, got, want *float64) {
	t.Helper()
	if (got == nil) != (want == nil) {
		t.Fatalf("%s presence mismatch: got %v want %v", label, got, want)
	}
	if got != nil && *got != *want {
		t.Errorf("%s = %v, want %v", label, *got, *want)
	}
}

func assertIntPtr(t *testing.T, label string, got, want *int) {
	t.Helper()
	if (got == nil) != (want == nil) {
		t.Fatalf("%s presence mismatch: got %v want %v", label, got, want)
	}
	if got != nil && *got != *want {
		t.Errorf("%s = %v, want %v", label, *got, *want)
	}
}
