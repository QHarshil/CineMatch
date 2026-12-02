package handlers_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/harshilc/cinematch-backend/handlers"
)

func TestHealthReportsLivenessOnly(t *testing.T) {
	rec := httptest.NewRecorder()
	handlers.Health(time.Now().Add(-30*time.Second))(rec, httptest.NewRequest(http.MethodGet, "/health", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	var body map[string]any
	if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
		t.Fatalf("decoding response body: %v", err)
	}
	if body["status"] != "ok" || body["version"] == "" {
		t.Errorf("body = %v", body)
	}
	if uptime, _ := body["uptime_seconds"].(float64); uptime < 25 {
		t.Errorf("uptime_seconds = %v, want at least 25 (boot was 30s ago)", body["uptime_seconds"])
	}
	// Row counts and database state are not public.
	for _, field := range []string{"stats", "database"} {
		if _, ok := body[field]; ok {
			t.Errorf("health exposes %q", field)
		}
	}
}
