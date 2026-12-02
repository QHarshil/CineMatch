package db

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// The seen-title filter and the count clamp live in match_movies_for_user and
// are checked in migrations/test. This test pins the call and the decoding.
func TestMatchMoviesForUserCallsTheDatabaseFunction(t *testing.T) {
	var path string
	var payload map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &payload)
		_, _ = w.Write([]byte(`[{"id":"m1","title":"Heat","similarity":0.81}]`))
	}))
	defer srv.Close()

	candidates, err := NewSupabaseClient(srv.URL, "service-key").MatchMoviesForUser(context.Background(), "user-1", 50)
	if err != nil {
		t.Fatalf("MatchMoviesForUser: %v", err)
	}
	if path != "/rest/v1/rpc/match_movies_for_user" {
		t.Errorf("called %s", path)
	}
	if payload["p_user_id"] != "user-1" || payload["match_count"] != float64(50) {
		t.Errorf("payload %v", payload)
	}
	if len(candidates) != 1 || candidates[0].ID != "m1" || candidates[0].Title != "Heat" || candidates[0].Similarity != 0.81 {
		t.Errorf("candidates = %+v", candidates)
	}
}

func TestMatchMoviesForUserReportsDatabaseErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"message":"boom"}`, http.StatusInternalServerError)
	}))
	defer srv.Close()

	if _, err := NewSupabaseClient(srv.URL, "service-key").MatchMoviesForUser(context.Background(), "user-1", 50); err == nil {
		t.Fatal("expected an error from a failing RPC")
	}
}
