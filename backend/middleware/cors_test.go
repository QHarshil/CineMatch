package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestParseOrigins_TrimsTrailingSlash(t *testing.T) {
	origins := ParseOrigins("https://cinematch.harshilc.com/ , http://localhost:3000/")
	want := []string{"https://cinematch.harshilc.com", "http://localhost:3000"}

	if len(origins) != len(want) {
		t.Fatalf("got %d origins, want %d: %v", len(origins), len(want), origins)
	}
	for i, got := range origins {
		if got != want[i] {
			t.Errorf("origins[%d] = %q, want %q", i, got, want[i])
		}
	}
}

func TestParseOrigins_DefaultsToLocalhost(t *testing.T) {
	origins := ParseOrigins("")
	if len(origins) != 1 || origins[0] != "http://localhost:3000" {
		t.Errorf("got %v, want [http://localhost:3000]", origins)
	}
}

func TestParseOrigins_HandlesWhitespace(t *testing.T) {
	origins := ParseOrigins("  https://example.com  ,  https://other.com  ")
	want := []string{"https://example.com", "https://other.com"}

	if len(origins) != len(want) {
		t.Fatalf("got %d origins, want %d: %v", len(origins), len(want), origins)
	}
	for i, got := range origins {
		if got != want[i] {
			t.Errorf("origins[%d] = %q, want %q", i, got, want[i])
		}
	}
}

func TestCORSHandler_AllowsWriteHeaders(t *testing.T) {
	handler := CORSHandler([]string{"http://localhost:3000"})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	req := httptest.NewRequest(http.MethodOptions, "/interactions", nil)
	req.Header.Set("Origin", "http://localhost:3000")
	req.Header.Set("Access-Control-Request-Method", http.MethodPost)
	req.Header.Set("Access-Control-Request-Headers", "authorization, x-authorization, content-type, x-no-count")
	rec := httptest.NewRecorder()

	handler.ServeHTTP(rec, req)

	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "http://localhost:3000" {
		t.Fatalf("Access-Control-Allow-Origin = %q, want the origin", got)
	}
	if got := rec.Header().Get("Access-Control-Allow-Headers"); got != "Authorization, X-Authorization, Content-Type, X-No-Count" {
		t.Errorf("Access-Control-Allow-Headers = %q", got)
	}
}
