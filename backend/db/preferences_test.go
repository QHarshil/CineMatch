package db

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// Empty strings go to the database functions as null, which their checks
// require: a title facet has no value, and a saved facet no conversation.
func TestUpsertPreferenceSendsNullsForEmptyFields(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/rest/v1/rpc/upsert_preference_facet" {
			t.Errorf("called %s", r.URL.Path)
		}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		_, _ = w.Write([]byte(`[{"facet_id":"f-1","status":"created"}]`))
	}))
	defer srv.Close()

	got, err := NewSupabaseClient(srv.URL, "service-key").UpsertPreference(context.Background(), PreferenceWrite{
		UserID: "user-1", Scope: ScopeSaved, Facet: FacetTitle, MovieID: "movie-1",
		Polarity: "avoid", Strength: "strong", Confidence: 1, Source: SourceStated, TurnIndex: 3,
	})
	if err != nil || got.ID != "f-1" || got.Status != PreferenceCreated {
		t.Fatalf("result %+v, err %v", got, err)
	}
	for _, key := range []string{"p_value", "p_conversation_id", "p_run_id"} {
		if v, present := body[key]; !present || v != nil {
			t.Errorf("%s = %v (present %v), want null", key, v, present)
		}
	}
	if body["p_movie_id"] != "movie-1" || body["p_turn_index"] != float64(3) {
		t.Errorf("payload %v", body)
	}
}

func TestActivePreferencesReadsNullColumns(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[{"id":"f-1","scope":"persistent","facet":"title","value":null,"movie_id":"m-1","title":"Oldboy",
			"polarity":"avoid","strength":"strong","confidence":1,"source":"stated","created_at":"2026-12-02T10:00:00Z","expires_at":null}]`))
	}))
	defer srv.Close()

	facets, err := NewSupabaseClient(srv.URL, "service-key").ActivePreferences(context.Background(), "user-1", "")
	if err != nil || len(facets) != 1 {
		t.Fatalf("facets %+v, err %v", facets, err)
	}
	if f := facets[0]; f.Value != "" || f.MovieID != "m-1" || f.ExpiresAt != nil || f.CreatedAt.IsZero() {
		t.Fatalf("facet %+v", f)
	}
}
