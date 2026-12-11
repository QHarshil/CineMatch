package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
)

const testServiceKey = "service-key"

type fakeMovie struct {
	id, title, overview, model string
	embedding                  []float64
}

// fakePostgREST serves the PostgREST calls the re-embed makes, over an
// in-memory movies and user_embeddings table.
type fakePostgREST struct {
	t           *testing.T
	mu          sync.Mutex
	movies      map[string]*fakeMovie
	users       []string
	refreshed   []string
	saves       int
	ignoreSaves bool
	// similar lists, in order, the titles refresh_title_similarities covered;
	// similarCalls counts its calls, and failSimilarCall fails that call.
	similar         []string
	similarCalls    int
	failSimilarCall int
}

func (f *fakePostgREST) sortedIDs() []string {
	ids := make([]string, 0, len(f.movies))
	for id := range f.movies {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func newFakePostgREST(t *testing.T, movieCount int, users ...string) *fakePostgREST {
	f := &fakePostgREST{t: t, movies: map[string]*fakeMovie{}, users: users}
	for i := range movieCount {
		id := fmt.Sprintf("m%03d", i)
		f.movies[id] = &fakeMovie{id: id, title: fmt.Sprintf("Title %d", i), overview: "An overview."}
	}
	return f
}

func (f *fakePostgREST) pending(model string) []*fakeMovie {
	var out []*fakeMovie
	for _, m := range f.movies {
		if m.model != model {
			out = append(out, m)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].id < out[j].id })
	return out
}

func (f *fakePostgREST) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Header.Get("apikey") != testServiceKey || r.Header.Get("Authorization") != "Bearer "+testServiceKey {
		f.t.Errorf("%s %s without the service key", r.Method, r.URL.Path)
	}
	q := r.URL.Query()
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/rest/v1/movies":
		if got := q.Get("or"); got != `(embedding_model.is.null,embedding_model.neq."gemini-embedding-001")` {
			f.t.Errorf("or filter = %q", got)
		}
		rows := f.pending("gemini-embedding-001")
		if r.Header.Get("Prefer") == "count=exact" {
			if len(rows) == 0 {
				w.Header().Set("Content-Range", "*/0")
			} else {
				w.Header().Set("Content-Range", "0-0/"+strconv.Itoa(len(rows)))
			}
		} else if q.Get("select") != "id,title,overview" || q.Get("order") != "id" {
			f.t.Errorf("select = %q, order = %q", q.Get("select"), q.Get("order"))
		}
		limit, _ := strconv.Atoi(q.Get("limit"))
		rows = rows[:min(limit, len(rows))]
		out := make([]map[string]string, len(rows))
		for i, m := range rows {
			out[i] = map[string]string{"id": m.id, "title": m.title, "overview": m.overview}
		}
		_ = json.NewEncoder(w).Encode(out)
	case r.Method == http.MethodPatch && r.URL.Path == "/rest/v1/movies":
		var body struct {
			Embedding      []float64 `json:"embedding"`
			EmbeddingModel string    `json:"embedding_model"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			f.t.Errorf("decoding PATCH: %v", err)
		}
		m := f.movies[strings.TrimPrefix(q.Get("id"), "eq.")]
		if m == nil || len(body.Embedding) != embeddingDimensions {
			f.t.Errorf("PATCH id=%q with %d dims", q.Get("id"), len(body.Embedding))
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f.saves++
		if !f.ignoreSaves {
			m.embedding, m.model = body.Embedding, body.EmbeddingModel
		}
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodGet && r.URL.Path == "/rest/v1/user_embeddings":
		offset, _ := strconv.Atoi(q.Get("offset"))
		limit, _ := strconv.Atoi(q.Get("limit"))
		page := []map[string]string{}
		for _, id := range f.users[min(offset, len(f.users)):min(offset+limit, len(f.users))] {
			page = append(page, map[string]string{"user_id": id})
		}
		_ = json.NewEncoder(w).Encode(page)
	case r.Method == http.MethodPost && r.URL.Path == "/rest/v1/rpc/refresh_user_embedding":
		var body struct {
			UserID string `json:"p_user_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.refreshed = append(f.refreshed, body.UserID)
		_, _ = w.Write([]byte("true"))
	case r.Method == http.MethodPost && r.URL.Path == "/rest/v1/rpc/refresh_title_similarities":
		var body struct {
			After *string `json:"p_after"`
			Limit int     `json:"p_limit"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			f.t.Errorf("decoding refresh_title_similarities: %v", err)
		}
		f.similarCalls++
		if f.similarCalls == f.failSimilarCall {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"code":"57014","message":"canceling statement due to statement timeout"}`))
			return
		}
		if body.Limit != similarTitlesBatch {
			f.t.Errorf("p_limit = %d, want %d", body.Limit, similarTitlesBatch)
		}
		var batch []string
		for _, id := range f.sortedIDs() {
			if (body.After == nil || id > *body.After) && len(batch) < body.Limit {
				batch = append(batch, id)
			}
		}
		if len(batch) == 0 {
			_, _ = w.Write([]byte("null"))
			return
		}
		f.similar = append(f.similar, batch...)
		_ = json.NewEncoder(w).Encode(batch[len(batch)-1])
	default:
		f.t.Errorf("unexpected %s %s", r.Method, r.URL)
		w.WriteHeader(http.StatusNotFound)
	}
}

func testCatalog(t *testing.T, db *fakePostgREST) *catalogClient {
	t.Helper()
	srv := httptest.NewServer(db)
	t.Cleanup(srv.Close)
	return &catalogClient{client: srv.Client(), baseURL: srv.URL, key: testServiceKey}
}

func TestReembedResumesAfterQuotaAndRebuildsTasteVectors(t *testing.T) {
	db := newFakePostgREST(t, 250, "u1", "u2", "u3")
	// Rows already on the new model are never sent to Gemini.
	for i := range 10 {
		db.movies[fmt.Sprintf("m%03d", 240+i)].model = defaultEmbeddingModel
	}
	db.movies["m000"].model = "text-embedding-3-small"
	catalog := testCatalog(t, db)

	quota := &fakeGemini{t: t, failAfter: 1, failStatus: http.StatusTooManyRequests,
		failBody: `{"error":{"status":"RESOURCE_EXHAUSTED","message":"quota"}}`}
	err := reembedCatalog(context.Background(), catalog, testEmbedder(t, quota), defaultEmbeddingModel, false)
	if !errors.Is(err, errRateLimited) {
		t.Fatalf("first run err = %v, want errRateLimited", err)
	}
	if got := len(db.pending(defaultEmbeddingModel)); got != 140 {
		t.Errorf("pending after the first run = %d, want 140", got)
	}
	if len(db.refreshed) != 0 || db.similarCalls != 0 {
		t.Errorf("rebuilt %d taste vectors and made %d similar-title calls before the catalog finished",
			len(db.refreshed), db.similarCalls)
	}

	healthy := &fakeGemini{t: t}
	if err := reembedCatalog(context.Background(), catalog, testEmbedder(t, healthy), defaultEmbeddingModel, false); err != nil {
		t.Fatalf("second run: %v", err)
	}
	sent := healthy.texts()
	if len(sent) != 140 || sent[0] != "Title 100. An overview." || slices.Contains(sent, "Title 245. An overview.") {
		t.Errorf("second run embedded %d texts starting %q", len(sent), sent[0])
	}
	if got := len(db.pending(defaultEmbeddingModel)); got != 0 {
		t.Errorf("pending after the second run = %d", got)
	}
	if v := db.movies["m000"].embedding; len(v) != embeddingDimensions {
		t.Errorf("m000 embedding has %d dims", len(v))
	}
	if strings.Join(db.refreshed, ",") != "u1,u2,u3" {
		t.Errorf("refreshed = %v, want every stored taste vector", db.refreshed)
	}
	if !slices.Equal(db.similar, db.sortedIDs()) {
		t.Errorf("similar titles refreshed for %d of 250 titles", len(db.similar))
	}

	// Nothing left: a third run embeds nothing and still rebuilds the vectors.
	idle := &fakeGemini{t: t}
	if err := reembedCatalog(context.Background(), catalog, testEmbedder(t, idle), defaultEmbeddingModel, false); err != nil {
		t.Fatal(err)
	}
	if len(idle.batches) != 0 {
		t.Errorf("third run made %d Gemini calls", len(idle.batches))
	}
}

// A page of long overviews splits into several Gemini calls. Rows from the
// calls before a failure are saved, so the rerun does not pay for them again.
func TestReembedSavesRowsEmbeddedBeforeAFailure(t *testing.T) {
	db := newFakePostgREST(t, 50)
	for _, m := range db.movies {
		m.overview = strings.Repeat("a", maxEmbedRunes)
	}
	gemini := &fakeGemini{t: t, failAfter: 1, failStatus: http.StatusTooManyRequests, failBody: `{"error":{"status":"RESOURCE_EXHAUSTED","message":"quota"}}`}
	err := reembedCatalog(context.Background(), testCatalog(t, db), testEmbedder(t, gemini), defaultEmbeddingModel, false)
	if !errors.Is(err, errRateLimited) {
		t.Fatalf("err = %v, want errRateLimited", err)
	}
	firstCall := len(gemini.batches[0])
	if firstCall == 0 || firstCall >= 50 || db.saves != firstCall {
		t.Errorf("saved %d rows, want the %d from the first call", db.saves, firstCall)
	}
	if got := len(db.pending(defaultEmbeddingModel)); got != 50-firstCall {
		t.Errorf("pending = %d, want %d", got, 50-firstCall)
	}
}

func TestReembedDryRunWritesNothing(t *testing.T) {
	db := newFakePostgREST(t, 30, "u1")
	gemini := &fakeGemini{t: t}
	if err := reembedCatalog(context.Background(), testCatalog(t, db), testEmbedder(t, gemini), defaultEmbeddingModel, true); err != nil {
		t.Fatal(err)
	}
	if len(gemini.batches) != 0 || db.saves != 0 || len(db.refreshed) != 0 || db.similarCalls != 0 {
		t.Errorf("dry run made %d Gemini calls, %d saves, %d taste-vector and %d similar-title refreshes",
			len(gemini.batches), db.saves, len(db.refreshed), db.similarCalls)
	}
}

func TestReembedStopsWhenASaveDoesNotStick(t *testing.T) {
	db := newFakePostgREST(t, 5)
	db.ignoreSaves = true
	gemini := &fakeGemini{t: t}
	err := reembedCatalog(context.Background(), testCatalog(t, db), testEmbedder(t, gemini), defaultEmbeddingModel, false)
	if err == nil || !strings.Contains(err.Error(), "still selected") {
		t.Fatalf("err = %v, want a stop instead of a loop", err)
	}
	if len(gemini.batches) != 1 {
		t.Errorf("Gemini calls = %d, want 1", len(gemini.batches))
	}
}

func TestTasteVectorUsersPagesPastTheRowCap(t *testing.T) {
	users := make([]string, tasteVectorPageSize+5)
	for i := range users {
		users[i] = fmt.Sprintf("u%04d", i)
	}
	got, err := testCatalog(t, newFakePostgREST(t, 0, users...)).tasteVectorUsers(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(users) {
		t.Errorf("got %d users, want %d", len(got), len(users))
	}
}
