package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/time/rate"
)

const testOMDbKey = "omdb-secret-key"

var ratingsNow = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

func checkedAgo(age time.Duration) *struct {
	CheckedAt time.Time `json:"checked_at"`
} {
	return &struct {
		CheckedAt time.Time `json:"checked_at"`
	}{CheckedAt: ratingsNow.Add(-age)}
}

func checked(daysAgo int) *struct {
	CheckedAt time.Time `json:"checked_at"`
} {
	return checkedAgo(time.Duration(daysAgo) * 24 * time.Hour)
}

func TestTitlesDueForRatings(t *testing.T) {
	titles := []ratedTitle{
		{ID: "fresh", Popularity: 90, Ratings: checked(3)},
		{ID: "stale-recent", Popularity: 80, Ratings: checked(26)},
		{ID: "new-quiet", Popularity: 5},
		{ID: "stale-old", Popularity: 1, Ratings: checked(90)},
		{ID: "new-popular", Popularity: 70},
		{ID: "at-max-age", Popularity: 60, Ratings: checked(25)},
		// Checked by the run on the 1st of February, a few minutes later in
		// the day than the run on the 1st of March starts.
		{ID: "last-february-run", Popularity: 50, Ratings: checkedAgo(28*24*time.Hour - 5*time.Minute)},
	}
	var got []string
	for _, title := range titlesDueForRatings(titles, ratingsNow) {
		got = append(got, title.ID)
	}
	want := []string{"new-popular", "new-quiet", "stale-old", "last-february-run", "stale-recent"}
	if !slices.Equal(got, want) {
		t.Fatalf("due order = %v, want %v", got, want)
	}
}

func TestOMDbAnswerScores(t *testing.T) {
	imdb := func(v float64) *float64 { return &v }
	rt := func(v int) *int { return &v }
	tests := []struct {
		name     string
		answer   string
		wantIMDb *float64
		wantRT   *int
	}{
		{"both scores", `{"imdbRating":"8.8","Ratings":[{"Source":"Internet Movie Database","Value":"8.8/10"},{"Source":"Rotten Tomatoes","Value":"87%"}]}`, imdb(8.8), rt(87)},
		{"no rotten tomatoes", `{"imdbRating":"7.1","Ratings":[]}`, imdb(7.1), nil},
		{"imdb n/a", `{"imdbRating":"N/A","Ratings":[{"Source":"Rotten Tomatoes","Value":"40%"}]}`, nil, rt(40)},
		{"out of range dropped", `{"imdbRating":"11","Ratings":[{"Source":"Rotten Tomatoes","Value":"140%"}]}`, nil, nil},
		{"zero kept", `{"imdbRating":"0","Ratings":[{"Source":"Rotten Tomatoes","Value":"0%"}]}`, imdb(0), rt(0)},
		{"top scores kept", `{"imdbRating":"10.0","Ratings":[{"Source":"Rotten Tomatoes","Value":"100%"}]}`, imdb(10), rt(100)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var answer omdbAnswer
			if err := json.Unmarshal([]byte(tc.answer), &answer); err != nil {
				t.Fatal(err)
			}
			got := answer.scores()
			if fmt.Sprint(deref(got.IMDb)) != fmt.Sprint(deref(tc.wantIMDb)) || fmt.Sprint(deref(got.RT)) != fmt.Sprint(deref(tc.wantRT)) {
				t.Fatalf("scores = (%v, %v), want (%v, %v)", deref(got.IMDb), deref(got.RT), deref(tc.wantIMDb), deref(tc.wantRT))
			}
		})
	}
}

func deref[T any](p *T) any {
	if p == nil {
		return nil
	}
	return *p
}

// omdbReply is the status and body OMDb answers a lookup with.
type omdbReply struct {
	status int
	body   string
}

// fakeRatingsBackend serves the PostgREST reads and writes of a ratings run
// and OMDb, with OMDb answers chosen per title.
type fakeRatingsBackend struct {
	t      *testing.T
	mu     sync.Mutex
	titles []ratedTitle
	// omdb maps a title to its OMDb status and body. A title not listed is
	// "no match".
	omdb    map[string]omdbReply
	lookups []string
	queries []string
	saved   map[string]map[string]any
	// failSaves answers every movie_ratings write with a 500.
	failSaves bool
}

// postgrestRows writes titles the way PostgREST returns them: null for a
// missing year or popularity, the embedded row as an object or null, and
// timestamptz with microseconds and an offset.
func postgrestRows(titles []ratedTitle) []map[string]any {
	rows := make([]map[string]any, len(titles))
	for i, t := range titles {
		row := map[string]any{"id": t.ID, "title": t.Title, "media_type": t.MediaType, "release_year": nil, "popularity": nil, "movie_ratings": nil}
		if t.ReleaseYear > 0 {
			row["release_year"] = t.ReleaseYear
		}
		if t.Popularity > 0 {
			row["popularity"] = t.Popularity
		}
		if t.Ratings != nil {
			row["movie_ratings"] = map[string]string{"checked_at": t.Ratings.CheckedAt.Format("2006-01-02T15:04:05.000000-07:00")}
		}
		rows[i] = row
	}
	return rows
}

func (f *fakeRatingsBackend) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.URL.Path == "/omdb":
		q := r.URL.Query()
		if q.Get("apikey") != testOMDbKey {
			f.t.Errorf("omdb apikey = %q", q.Get("apikey"))
		}
		title := q.Get("t")
		f.lookups = append(f.lookups, title)
		f.queries = append(f.queries, r.URL.RawQuery)
		answer, ok := f.omdb[title]
		if !ok {
			answer = omdbReply{http.StatusOK, `{"Response":"False","Error":"Movie not found!"}`}
		}
		w.WriteHeader(answer.status)
		fmt.Fprint(w, answer.body)
	case r.Method == http.MethodGet && r.URL.Path == "/rest/v1/movies":
		if got := r.URL.Query().Get("select"); got != "id,title,release_year,media_type,popularity,movie_ratings(checked_at)" {
			f.t.Errorf("select = %q", got)
		}
		if got := r.URL.Query().Get("order"); got != "id" {
			f.t.Errorf("order = %q; offset paging needs a stable order", got)
		}
		offset := 0
		fmt.Sscan(r.URL.Query().Get("offset"), &offset)
		page := f.titles[min(offset, len(f.titles)):min(offset+ratingsPageSize, len(f.titles))]
		json.NewEncoder(w).Encode(postgrestRows(page))
	case r.Method == http.MethodPost && r.URL.Path == "/rest/v1/movie_ratings":
		if f.failSaves {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+testServiceKey {
			f.t.Errorf("save Authorization = %q", r.Header.Get("Authorization"))
		}
		if got := r.Header.Get("Prefer"); got != "resolution=merge-duplicates,return=minimal" {
			f.t.Errorf("save Prefer = %q", got)
		}
		if got := r.URL.Query().Get("on_conflict"); got != "movie_id" {
			f.t.Errorf("save on_conflict = %q", got)
		}
		var row map[string]any
		if err := json.NewDecoder(r.Body).Decode(&row); err != nil {
			f.t.Errorf("decoding save: %v", err)
		}
		f.saved[row["movie_id"].(string)] = row
		w.WriteHeader(http.StatusCreated)
	default:
		f.t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}
}

func newRatingsRun(t *testing.T, titles []ratedTitle) (*fakeRatingsBackend, *catalogClient, *omdbClient) {
	t.Helper()
	fake := &fakeRatingsBackend{t: t, titles: titles, omdb: map[string]omdbReply{}, saved: map[string]map[string]any{}}
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	catalog := &catalogClient{client: server.Client(), baseURL: server.URL, key: testServiceKey}
	omdb := &omdbClient{client: server.Client(), baseURL: server.URL + "/omdb", key: testOMDbKey, limiter: rate.NewLimiter(rate.Inf, 1)}
	return fake, catalog, omdb
}

func unratedTitles(n int) []ratedTitle {
	titles := make([]ratedTitle, n)
	for i := range titles {
		titles[i] = ratedTitle{ID: fmt.Sprintf("m%04d", i), Title: fmt.Sprintf("Title %d", i), ReleaseYear: 2000 + i%20, MediaType: "movie", Popularity: float64(n - i)}
	}
	return titles
}

func TestRefreshRatingsSavesScoresAndMisses(t *testing.T) {
	titles := []ratedTitle{
		{ID: "a", Title: "Inception", ReleaseYear: 2010, MediaType: "movie", Popularity: 3},
		{ID: "b", Title: "Breaking Bad", ReleaseYear: 2008, MediaType: "tv", Popularity: 2},
		{ID: "c", Title: "Unknown Indie", MediaType: "movie", Popularity: 1},
		{ID: "d", Title: "Fresh", MediaType: "movie", Ratings: checked(1)},
	}
	fake, catalog, omdb := newRatingsRun(t, titles)
	fake.omdb["Inception"] = omdbReply{http.StatusOK, `{"Response":"True","imdbRating":"8.8","Ratings":[{"Source":"Rotten Tomatoes","Value":"87%"}]}`}
	fake.omdb["Breaking Bad"] = omdbReply{http.StatusOK, `{"Response":"True","imdbRating":"9.5","Ratings":[]}`}

	if err := refreshRatings(context.Background(), catalog, omdb, ratingsNow); err != nil {
		t.Fatal(err)
	}

	if !slices.Equal(fake.lookups, []string{"Inception", "Breaking Bad", "Unknown Indie"}) {
		t.Fatalf("lookups = %v", fake.lookups)
	}
	wantQueries := []struct{ kind, year string }{{"movie", "2010"}, {"series", "2008"}, {"movie", ""}}
	for i, want := range wantQueries {
		q, err := url.ParseQuery(fake.queries[i])
		if err != nil {
			t.Fatal(err)
		}
		if q.Get("type") != want.kind || q.Get("y") != want.year || q.Has("y") != (want.year != "") {
			t.Errorf("query %d = %q, want type=%s y=%q", i, fake.queries[i], want.kind, want.year)
		}
	}
	wantSaved := map[string][2]any{"a": {8.8, 87.0}, "b": {9.5, nil}, "c": {nil, nil}}
	if len(fake.saved) != len(wantSaved) {
		t.Fatalf("saved %d rows, want %d: %v", len(fake.saved), len(wantSaved), fake.saved)
	}
	for id, want := range wantSaved {
		row := fake.saved[id]
		if row["imdb_rating"] != want[0] || row["rt_rating"] != want[1] {
			t.Errorf("row %s = (%v, %v), want (%v, %v)", id, row["imdb_rating"], row["rt_rating"], want[0], want[1])
		}
		if row["checked_at"] != "2026-12-10T12:00:00Z" {
			t.Errorf("row %s checked_at = %v", id, row["checked_at"])
		}
	}
}

func TestRefreshRatingsCapsLookupsPerRun(t *testing.T) {
	fake, catalog, omdb := newRatingsRun(t, unratedTitles(omdbLookupsPerRun+150))
	if err := refreshRatings(context.Background(), catalog, omdb, ratingsNow); err != nil {
		t.Fatal(err)
	}
	if len(fake.lookups) != omdbLookupsPerRun {
		t.Fatalf("lookups = %d, want %d", len(fake.lookups), omdbLookupsPerRun)
	}
	if _, ok := fake.saved[fmt.Sprintf("m%04d", omdbLookupsPerRun)]; ok {
		t.Fatal("saved a title past the per-run cap")
	}
}

func TestRefreshRatingsReadsEveryPage(t *testing.T) {
	// Only titles past the first page are due, so a run that stops after one
	// page looks up nothing.
	titles := unratedTitles(ratingsPageSize + 50)
	for i := range ratingsPageSize {
		titles[i].Ratings = checked(1)
	}
	fake, catalog, omdb := newRatingsRun(t, titles)
	if err := refreshRatings(context.Background(), catalog, omdb, ratingsNow); err != nil {
		t.Fatal(err)
	}
	if len(fake.lookups) != 50 || fake.lookups[0] != fmt.Sprintf("Title %d", ratingsPageSize) {
		t.Fatalf("looked up %d titles starting at %v, want the 50 past the first page", len(fake.lookups), fake.lookups[:min(1, len(fake.lookups))])
	}
}

func TestRefreshRatingsFailsWhenSavesFail(t *testing.T) {
	fake, catalog, omdb := newRatingsRun(t, unratedTitles(3))
	fake.failSaves = true
	if err := refreshRatings(context.Background(), catalog, omdb, ratingsNow); err == nil {
		t.Fatal("err = nil, want an error when movie_ratings refuses the write")
	}
	if len(fake.lookups) != 1 {
		t.Fatalf("lookups = %d, want the run to stop after the first failed save", len(fake.lookups))
	}
}

func TestRefreshRatingsStopsOnOMDbRefusal(t *testing.T) {
	tests := []struct {
		name      string
		body      string
		wantErr   error
		wantSaved int
	}{
		{"daily limit ends the run cleanly", `{"Response":"False","Error":"Request limit reached!"}`, nil, 2},
		{"rejected key fails the run", `{"Response":"False","Error":"Invalid API key!"}`, errOMDbKey, 2},
	}
	t.Run("daily limit before any save fails the run", func(t *testing.T) {
		fake, catalog, omdb := newRatingsRun(t, unratedTitles(3))
		fake.omdb["Title 0"] = omdbReply{http.StatusUnauthorized, `{"Response":"False","Error":"Request limit reached!"}`}
		if err := refreshRatings(context.Background(), catalog, omdb, ratingsNow); !errors.Is(err, errOMDbLimit) {
			t.Fatalf("err = %v, want %v", err, errOMDbLimit)
		}
		if len(fake.lookups) != 1 || len(fake.saved) != 0 {
			t.Fatalf("saved %d after %d lookups, want 0 after 1", len(fake.saved), len(fake.lookups))
		}
	})
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fake, catalog, omdb := newRatingsRun(t, unratedTitles(5))
			fake.omdb["Title 2"] = omdbReply{http.StatusUnauthorized, tc.body}

			err := refreshRatings(context.Background(), catalog, omdb, ratingsNow)
			if tc.wantErr == nil && err != nil {
				t.Fatalf("err = %v, want nil", err)
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if err != nil && strings.Contains(err.Error(), testOMDbKey) {
				t.Fatalf("error leaks the key: %v", err)
			}
			if len(fake.saved) != tc.wantSaved || len(fake.lookups) != 3 {
				t.Fatalf("saved %d after %d lookups, want %d after 3", len(fake.saved), len(fake.lookups), tc.wantSaved)
			}
		})
	}
}

func TestRefreshRatingsSkipsFailedLookups(t *testing.T) {
	t.Run("one failure is skipped", func(t *testing.T) {
		fake, catalog, omdb := newRatingsRun(t, unratedTitles(3))
		fake.omdb["Title 1"] = omdbReply{http.StatusBadGateway, "upstream down"}
		if err := refreshRatings(context.Background(), catalog, omdb, ratingsNow); err != nil {
			t.Fatal(err)
		}
		if _, ok := fake.saved["m0001"]; ok || len(fake.saved) != 2 {
			t.Fatalf("saved = %v, want m0000 and m0002 only", fake.saved)
		}
	})
	t.Run("an omdb error answer is skipped, not saved as a miss", func(t *testing.T) {
		fake, catalog, omdb := newRatingsRun(t, unratedTitles(3))
		fake.omdb["Title 1"] = omdbReply{http.StatusOK, `{"Response":"False","Error":"Error getting data."}`}
		fake.omdb["Title 2"] = omdbReply{http.StatusOK, `{"Response":"False","Error":"Series not found!"}`}
		if err := refreshRatings(context.Background(), catalog, omdb, ratingsNow); err != nil {
			t.Fatal(err)
		}
		if _, ok := fake.saved["m0001"]; ok {
			t.Fatal("saved an empty row for an OMDb error answer")
		}
		if row, ok := fake.saved["m0002"]; !ok || row["imdb_rating"] != nil || row["rt_rating"] != nil {
			t.Fatalf("not-found row = %v, want saved with both scores null", row)
		}
	})
	t.Run("five failures in a row stop the run", func(t *testing.T) {
		fake, catalog, omdb := newRatingsRun(t, unratedTitles(8))
		for i := 1; i <= maxConsecutiveOMDbFailures; i++ {
			fake.omdb[fmt.Sprintf("Title %d", i)] = omdbReply{http.StatusBadGateway, ""}
		}
		if err := refreshRatings(context.Background(), catalog, omdb, ratingsNow); err == nil {
			t.Fatal("err = nil, want an error after five failures in a row")
		}
		if len(fake.lookups) != 1+maxConsecutiveOMDbFailures {
			t.Fatalf("lookups = %d, want the run to stop at the fifth failure in a row", len(fake.lookups))
		}
	})
	t.Run("a success resets the failure count", func(t *testing.T) {
		fake, catalog, omdb := newRatingsRun(t, unratedTitles(10))
		for _, i := range []int{0, 1, 2, 3, 5, 6, 7, 8} {
			fake.omdb[fmt.Sprintf("Title %d", i)] = omdbReply{http.StatusBadGateway, ""}
		}
		if err := refreshRatings(context.Background(), catalog, omdb, ratingsNow); err != nil {
			t.Fatal(err)
		}
		if len(fake.lookups) != 10 || len(fake.saved) != 2 {
			t.Fatalf("saved %d after %d lookups, want 2 after 10", len(fake.saved), len(fake.lookups))
		}
	})
	t.Run("every lookup failing fails the run", func(t *testing.T) {
		fake, catalog, omdb := newRatingsRun(t, unratedTitles(2))
		for _, title := range []string{"Title 0", "Title 1"} {
			fake.omdb[title] = omdbReply{http.StatusInternalServerError, ""}
		}
		if err := refreshRatings(context.Background(), catalog, omdb, ratingsNow); err == nil {
			t.Fatal("err = nil, want an error when no lookup succeeds")
		}
	})
}

func TestOMDbLookupKeepsKeyOutOfTransportErrors(t *testing.T) {
	omdb := &omdbClient{client: &http.Client{}, baseURL: "http://127.0.0.1:1/", key: testOMDbKey, limiter: rate.NewLimiter(rate.Inf, 1)}
	_, err := omdb.lookup(context.Background(), "Inception", 2010, "movie")
	if err == nil {
		t.Fatal("err = nil, want a connection error")
	}
	if strings.Contains(err.Error(), testOMDbKey) {
		t.Fatalf("error leaks the key: %v", err)
	}
}
