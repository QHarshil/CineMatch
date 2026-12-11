package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

func TestRefreshSimilarTitlesPagesThroughTheCatalog(t *testing.T) {
	db := newFakePostgREST(t, 25)
	if err := refreshSimilarTitles(context.Background(), testCatalog(t, db)); err != nil {
		t.Fatal(err)
	}
	// Two full batches, one of 5, then the call that finds nothing left.
	if db.similarCalls != 4 {
		t.Errorf("calls = %d, want 4", db.similarCalls)
	}
	if !slices.Equal(db.similar, db.sortedIDs()) {
		t.Errorf("refreshed %v, want every title once in id order", db.similar)
	}
}

func TestRefreshSimilarTitlesStopsAtAFailedBatch(t *testing.T) {
	db := newFakePostgREST(t, 25)
	db.failSimilarCall = 2
	err := refreshSimilarTitles(context.Background(), testCatalog(t, db))
	if err == nil || !strings.Contains(err.Error(), "batch 2 of similar titles") || !strings.Contains(err.Error(), "statement timeout") {
		t.Fatalf("err = %v, want batch 2's timeout", err)
	}
	if db.similarCalls != 2 {
		t.Errorf("calls = %d, want none after the failure", db.similarCalls)
	}
}

func TestRefreshSimilarBatchRejectsAnIDThatDoesNotAdvance(t *testing.T) {
	cases := map[string]struct {
		after, reply string
	}{
		"same id":    {after: "5a000000-0000-0000-0000-000000000000", reply: `"5a000000-0000-0000-0000-000000000000"`},
		"earlier id": {after: "5a000000-0000-0000-0000-000000000000", reply: `"0f000000-0000-0000-0000-000000000000"`},
		"empty id":   {after: "", reply: `""`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(tc.reply))
			}))
			t.Cleanup(srv.Close)
			catalog := &catalogClient{client: srv.Client(), baseURL: srv.URL, key: testServiceKey}
			if _, err := catalog.refreshSimilarBatch(context.Background(), tc.after, similarTitlesBatch); err == nil {
				t.Errorf("reply %s after %q was accepted", tc.reply, tc.after)
			}
		})
	}
}
