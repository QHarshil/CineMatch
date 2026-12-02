package ranker

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/harshilc/cinematch-backend/db"
)

func fakeIDToken(exp time.Time) string {
	claims := base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(`{"aud":"https://ranker.example","exp":%d}`, exp.Unix())))
	return "eyJhbGciOiJSUzI1NiJ9." + claims + ".c2ln"
}

// metadataStub serves tokens the way the Cloud Run metadata server does and
// counts the fetches.
func metadataStub(t *testing.T, exp time.Time) (*MetadataIDTokens, *atomic.Int32) {
	t.Helper()
	var fetches atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Metadata-Flavor") != "Google" {
			http.Error(w, "missing Metadata-Flavor", http.StatusForbidden)
			return
		}
		if got := r.URL.Query().Get("audience"); got != "https://ranker.example" {
			http.Error(w, "audience "+got, http.StatusBadRequest)
			return
		}
		fetches.Add(1)
		_, _ = w.Write([]byte(fakeIDToken(exp) + "\n"))
	}))
	t.Cleanup(srv.Close)
	src := NewMetadataIDTokens("https://ranker.example")
	src.endpoint = srv.URL
	return src, &fetches
}

func TestMetadataIDTokensReusesATokenUntilNearExpiry(t *testing.T) {
	now := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	src, fetches := metadataStub(t, now.Add(time.Hour))
	src.now = func() time.Time { return now }

	first, err := src.Token(context.Background())
	if err != nil {
		t.Fatalf("Token: %v", err)
	}
	if first != fakeIDToken(now.Add(time.Hour)) {
		t.Errorf("token %q was not trimmed", first)
	}
	now = now.Add(50 * time.Minute)
	if _, err := src.Token(context.Background()); err != nil || fetches.Load() != 1 {
		t.Fatalf("at 50 min: err %v, %d fetches, want the cached token", err, fetches.Load())
	}
	now = now.Add(6 * time.Minute) // 4 minutes before expiry
	if _, err := src.Token(context.Background()); err != nil || fetches.Load() != 2 {
		t.Fatalf("near expiry: err %v, %d fetches, want a refresh", err, fetches.Load())
	}
}

func TestMetadataIDTokensRejectsMalformedTokens(t *testing.T) {
	for name, body := range map[string]string{
		"not a JWT":     "opaque-token",
		"bad claims":    "a.!!!.c",
		"no exp claim":  "a." + base64.RawURLEncoding.EncodeToString([]byte(`{"aud":"x"}`)) + ".c",
		"claims not ok": "a." + base64.RawURLEncoding.EncodeToString([]byte(`not json`)) + ".c",
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(body))
			}))
			defer srv.Close()
			src := NewMetadataIDTokens("https://ranker.example")
			src.endpoint = srv.URL
			if _, err := src.Token(context.Background()); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestRankSendsTheIDToken(t *testing.T) {
	exp := time.Now().Add(time.Hour)
	src, _ := metadataStub(t, exp)
	var gotAuth string
	rankerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"ranked":[],"model_version":"test"}`))
	}))
	defer rankerSrv.Close()

	c := NewClient(rankerSrv.URL, DefaultModel, WithIDTokens(src))
	if _, err := c.Rank(context.Background(), []db.MovieCandidate{{Movie: db.Movie{ID: "m1"}}}, 1, UserContext{}); err != nil {
		t.Fatalf("Rank: %v", err)
	}
	if want := "Bearer " + fakeIDToken(exp); gotAuth != want {
		t.Errorf("Authorization = %q, want %q", gotAuth, want)
	}
}

func TestRankFailsWithoutCallingTheRankerWhenNoTokenIsAvailable(t *testing.T) {
	var called bool
	rankerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called = true
	}))
	defer rankerSrv.Close()
	src := NewMetadataIDTokens("https://ranker.example")
	src.endpoint = "http://127.0.0.1:1" // nothing listens here

	c := NewClient(rankerSrv.URL, DefaultModel, WithIDTokens(src))
	if _, err := c.Rank(context.Background(), nil, 1, UserContext{}); err == nil {
		t.Fatal("expected an error")
	}
	if called {
		t.Error("ranker was called without a token")
	}
}

func TestRankSendsNoAuthorizationByDefault(t *testing.T) {
	var gotAuth string
	rankerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"ranked":[],"model_version":"test"}`))
	}))
	defer rankerSrv.Close()
	if _, err := NewClient(rankerSrv.URL, DefaultModel).Rank(context.Background(), nil, 1, UserContext{}); err != nil {
		t.Fatalf("Rank: %v", err)
	}
	if gotAuth != "" {
		t.Errorf("Authorization = %q, want none", gotAuth)
	}
}
