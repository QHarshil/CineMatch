package embed

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const testKey = "AIzaTestKey-not-a-real-key"

func vectorJSON(dims int, value string) string {
	vals := make([]string, dims)
	for i := range vals {
		vals[i] = value
	}
	return `{"embedding":{"values":[` + strings.Join(vals, ",") + `]}}`
}

func TestClientEmbed(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		body    string
		wantErr []string
	}{
		{name: "returns a normalized vector", status: http.StatusOK, body: vectorJSON(Dimensions, "0.5")},
		{name: "rejects a full-size vector", status: http.StatusOK, body: vectorJSON(3072, "0.5"), wantErr: []string{"1536-dim", "got 3072"}},
		{name: "rejects a short vector", status: http.StatusOK, body: vectorJSON(8, "0.5"), wantErr: []string{"1536-dim"}},
		{name: "rejects a zero vector", status: http.StatusOK, body: vectorJSON(Dimensions, "0"), wantErr: []string{"norm"}},
		{
			name:    "reports a free-tier 429",
			status:  http.StatusTooManyRequests,
			body:    `{"error":{"code":429,"message":"You exceeded your current quota.","status":"RESOURCE_EXHAUSTED"}}`,
			wantErr: []string{"HTTP 429", "RESOURCE_EXHAUSTED", "exceeded your current quota"},
		},
		{name: "reports a 5xx with a JSON body", status: http.StatusInternalServerError, body: `{"error":{"code":500,"message":"Internal error encountered.","status":"INTERNAL"}}`, wantErr: []string{"HTTP 500", "INTERNAL"}},
		{name: "reports a 5xx with an HTML body", status: http.StatusBadGateway, body: "<html>bad gateway</html>", wantErr: []string{"HTTP 502", "Bad Gateway"}},
		{
			name:    "redacts a key echoed in an error body",
			status:  http.StatusBadRequest,
			body:    `{"error":{"code":400,"message":"API key not valid: ` + testKey + `","status":"INVALID_ARGUMENT"}}`,
			wantErr: []string{"HTTP 400", "[redacted]"},
		},
		{name: "rejects an undecodable success body", status: http.StatusOK, body: "not json", wantErr: []string{"decoding"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			var gotReq embedContentRequest
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.Method != http.MethodPost || r.URL.Path != "/models/gemini-embedding-001:embedContent" {
					t.Errorf("request = %s %s", r.Method, r.URL.Path)
				}
				if got := r.Header.Get("x-goog-api-key"); got != testKey {
					t.Errorf("x-goog-api-key = %q", got)
				}
				if strings.Contains(r.URL.RawQuery, testKey) || r.Header.Get("Authorization") != "" {
					t.Errorf("key sent outside x-goog-api-key: query %q", r.URL.RawQuery)
				}
				if err := json.NewDecoder(r.Body).Decode(&gotReq); err != nil {
					t.Errorf("decoding request: %v", err)
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			c := NewClient(testKey, DefaultModel)
			c.baseURL = srv.URL
			vec, err := c.Embed(context.Background(), "slow-burn sci-fi")

			if calls.Load() != 1 {
				t.Errorf("upstream calls = %d, want 1 (no retries)", calls.Load())
			}
			if gotReq.TaskType != "RETRIEVAL_QUERY" || gotReq.OutputDimensionality != Dimensions ||
				len(gotReq.Content.Parts) != 1 || gotReq.Content.Parts[0].Text != "slow-burn sci-fi" {
				t.Errorf("request body = %+v", gotReq)
			}
			if tc.wantErr != nil {
				if err == nil {
					t.Fatal("expected an error")
				}
				for _, want := range tc.wantErr {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("error %q does not contain %q", err, want)
					}
				}
				if strings.Contains(err.Error(), testKey) {
					t.Errorf("error leaks the key: %q", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(vec) != Dimensions {
				t.Fatalf("len = %d, want %d", len(vec), Dimensions)
			}
			var sum float64
			for _, x := range vec {
				sum += float64(x) * float64(x)
			}
			if math.Abs(sum-1) > 1e-5 {
				t.Errorf("squared norm = %v, want 1", sum)
			}
			if want := float32(1 / math.Sqrt(Dimensions)); math.Abs(float64(vec[0]-want)) > 1e-6 {
				t.Errorf("vec[0] = %v, want %v", vec[0], want)
			}
		})
	}
}

func TestClientEmbedTimesOut(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	defer srv.Close()
	defer close(release)

	c := NewClient(testKey, DefaultModel)
	if c.httpClient.Timeout != 5*time.Second {
		t.Errorf("timeout = %v, want 5s", c.httpClient.Timeout)
	}
	c.baseURL = srv.URL
	c.httpClient.Timeout = 50 * time.Millisecond

	start := time.Now()
	_, err := c.Embed(context.Background(), "anything")
	if err == nil {
		t.Fatal("expected a timeout error")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("took %v, want the client timeout", elapsed)
	}
	if strings.Contains(err.Error(), testKey) {
		t.Errorf("error leaks the key: %q", err)
	}
}

func TestClientEmbedKeepsCancellation(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	defer srv.Close()
	defer close(release)

	c := NewClient(testKey, DefaultModel)
	c.baseURL = srv.URL
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(20*time.Millisecond, cancel)
	// search.Service returns a cancelled request instead of falling back.
	if _, err := c.Embed(ctx, "anything"); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestNewClientAcceptsModelResourceName(t *testing.T) {
	if got := NewClient(testKey, "models/gemini-embedding-001").model; got != DefaultModel {
		t.Errorf("model = %q, want %q", got, DefaultModel)
	}
}

func TestClientEmbedRequiresKey(t *testing.T) {
	if _, err := NewClient("", DefaultModel).Embed(context.Background(), "x"); err == nil {
		t.Fatal("expected an error without an API key")
	}
}

type countingEmbedder struct {
	calls int
	err   error
}

func (c *countingEmbedder) Embed(_ context.Context, text string) ([]float32, error) {
	c.calls++
	if c.err != nil {
		return nil, c.err
	}
	return []float32{float32(len(text))}, nil
}

func TestBudgetedCachesNormalizedQueries(t *testing.T) {
	upstream := &countingEmbedder{}
	b := NewBudgeted(upstream, 10, 10)

	for _, q := range []string{"Slow Burn  Sci-Fi", "slow burn sci-fi", "  SLOW burn sci-fi "} {
		if _, err := b.Embed(context.Background(), q); err != nil {
			t.Fatal(err)
		}
	}
	if upstream.calls != 1 {
		t.Errorf("upstream calls = %d, want 1", upstream.calls)
	}
	if used, _ := b.Usage(); used != 1 {
		t.Errorf("used = %d, want 1", used)
	}
}

func TestBudgetedStopsAtDailyLimitAndResets(t *testing.T) {
	upstream := &countingEmbedder{}
	b := NewBudgeted(upstream, 2, 10)
	day := time.Date(2026, 9, 28, 23, 0, 0, 0, time.UTC)
	b.now = func() time.Time { return day }

	for _, q := range []string{"a", "b"} {
		if _, err := b.Embed(context.Background(), q); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := b.Embed(context.Background(), "c"); !errors.Is(err, ErrBudgetExhausted) {
		t.Fatalf("err = %v, want ErrBudgetExhausted", err)
	}
	if _, err := b.Embed(context.Background(), "a"); err != nil {
		t.Errorf("cached query should still work after the cap: %v", err)
	}

	day = day.Add(2 * time.Hour)
	if _, err := b.Embed(context.Background(), "c"); err != nil {
		t.Errorf("budget should reset at UTC midnight: %v", err)
	}
}

func TestBudgetedEvictsLeastRecentlyUsed(t *testing.T) {
	upstream := &countingEmbedder{}
	b := NewBudgeted(upstream, 100, 2)
	ctx := context.Background()

	for _, q := range []string{"a", "b", "a", "c"} { // "b" is least recent when "c" arrives
		if _, err := b.Embed(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	calls := upstream.calls
	if _, err := b.Embed(ctx, "a"); err != nil || upstream.calls != calls {
		t.Errorf("a should still be cached")
	}
	if _, err := b.Embed(ctx, "b"); err != nil || upstream.calls != calls+1 {
		t.Errorf("b should have been evicted")
	}
}

func TestBudgetedDoesNotCacheFailures(t *testing.T) {
	upstream := &countingEmbedder{err: errors.New("upstream down")}
	b := NewBudgeted(upstream, 10, 10)
	if _, err := b.Embed(context.Background(), "a"); err == nil {
		t.Fatal("expected upstream error")
	}
	upstream.err = nil
	if _, err := b.Embed(context.Background(), "a"); err != nil {
		t.Fatalf("retry after failure: %v", err)
	}
	if upstream.calls != 2 {
		t.Errorf("calls = %d, want 2", upstream.calls)
	}
}
