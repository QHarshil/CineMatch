package db

import (
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestParseVectorString(t *testing.T) {
	got, err := parseVectorString("[0.5,-0.25,1,0,0.123456]")
	if err != nil {
		t.Fatalf("parse failed: %v", err)
	}
	want := []float32{0.5, -0.25, 1.0, 0.0, 0.123456}
	if len(got) != len(want) {
		t.Fatalf("length mismatch: got %d want %d", len(got), len(want))
	}
	for i := range want {
		if math.Abs(float64(got[i]-want[i])) > 1e-6 {
			t.Errorf("element %d: got %v want %v", i, got[i], want[i])
		}
	}
}

// The taste vector is computed by refresh_user_embedding; migrations/test
// checks the SQL against a reference implementation. This test pins the call.
func TestRefreshUserEmbeddingCallsTheDatabaseFunction(t *testing.T) {
	var path string
	var body map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		_, _ = w.Write([]byte("true"))
	}))
	defer srv.Close()

	c := NewSupabaseClient(srv.URL, "service-key")
	if err := c.RefreshUserEmbedding(context.Background(), "user-1"); err != nil {
		t.Fatalf("RefreshUserEmbedding: %v", err)
	}
	if path != "/rest/v1/rpc/refresh_user_embedding" {
		t.Errorf("called %s", path)
	}
	if body["p_user_id"] != "user-1" {
		t.Errorf("payload %v", body)
	}
}

func TestRefreshUserEmbeddingReportsDatabaseErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"message":"boom"}`, http.StatusInternalServerError)
	}))
	defer srv.Close()

	if err := NewSupabaseClient(srv.URL, "service-key").RefreshUserEmbedding(context.Background(), "user-1"); err == nil {
		t.Fatal("expected an error from a failing RPC")
	}
}
