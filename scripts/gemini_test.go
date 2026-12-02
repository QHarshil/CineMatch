package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/time/rate"
)

const testGeminiKey = "AIzaTestKey-not-a-real-key"

// fakeGemini serves batchEmbedContents. Each text gets a vector of
// 1536 copies of its batch position plus one, so normalization and order are
// both visible. Batches after failAfter get failStatus.
type fakeGemini struct {
	t          *testing.T
	mu         sync.Mutex
	batches    [][]string
	failAfter  int
	failStatus int
	failBody   string
	dims       int
}

func (f *fakeGemini) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Method != http.MethodPost || r.URL.Path != "/models/gemini-embedding-001:batchEmbedContents" {
		f.t.Errorf("request = %s %s", r.Method, r.URL.Path)
	}
	if got := r.Header.Get("x-goog-api-key"); got != testGeminiKey {
		f.t.Errorf("x-goog-api-key = %q", got)
	}
	if strings.Contains(r.URL.RawQuery, testGeminiKey) || r.Header.Get("Authorization") != "" {
		f.t.Errorf("key sent outside x-goog-api-key: query %q", r.URL.RawQuery)
	}
	var req batchEmbedRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		f.t.Errorf("decoding request: %v", err)
	}
	texts := make([]string, len(req.Requests))
	for i, sub := range req.Requests {
		if sub.Model != "models/gemini-embedding-001" || sub.TaskType != "RETRIEVAL_DOCUMENT" ||
			sub.OutputDimensionality != embeddingDimensions || len(sub.Content.Parts) != 1 {
			f.t.Errorf("request %d = %+v", i, sub)
		}
		if len(sub.Content.Parts) > 0 {
			texts[i] = sub.Content.Parts[0].Text
		}
	}
	f.batches = append(f.batches, texts)
	if f.failStatus != 0 && len(f.batches) > f.failAfter {
		w.WriteHeader(f.failStatus)
		_, _ = w.Write([]byte(f.failBody))
		return
	}
	dims := f.dims
	if dims == 0 {
		dims = embeddingDimensions
	}
	var b strings.Builder
	b.WriteString(`{"embeddings":[`)
	for i := range texts {
		if i > 0 {
			b.WriteByte(',')
		}
		vals := make([]string, dims)
		for j := range vals {
			vals[j] = fmt.Sprint(i + 1)
		}
		b.WriteString(`{"values":[` + strings.Join(vals, ",") + `]}`)
	}
	b.WriteString(`]}`)
	_, _ = w.Write([]byte(b.String()))
}

func (f *fakeGemini) texts() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var all []string
	for _, b := range f.batches {
		all = append(all, b...)
	}
	return all
}

func testEmbedder(t *testing.T, gemini http.Handler) *documentEmbedder {
	t.Helper()
	srv := httptest.NewServer(gemini)
	t.Cleanup(srv.Close)
	e := newDocumentEmbedder(srv.Client(), testGeminiKey, defaultEmbeddingModel)
	e.baseURL = srv.URL
	e.limiter = rate.NewLimiter(rate.Inf, 1)
	return e
}

func numberedTexts(n int) []string {
	texts := make([]string, n)
	for i := range texts {
		texts[i] = fmt.Sprintf("Title %d. An overview.", i)
	}
	return texts
}

func TestEmbedDocumentsBatchesAndNormalizes(t *testing.T) {
	gemini := &fakeGemini{t: t}
	e := testEmbedder(t, gemini)
	texts := numberedTexts(250)

	vectors, err := e.embedDocuments(context.Background(), texts)
	if err != nil {
		t.Fatal(err)
	}
	if len(gemini.batches) != 3 || len(gemini.batches[0]) != 100 || len(gemini.batches[2]) != 50 {
		t.Errorf("batch sizes = %d calls", len(gemini.batches))
	}
	if got := gemini.texts(); strings.Join(got, "|") != strings.Join(texts, "|") {
		t.Error("texts were not sent in order")
	}
	if len(vectors) != len(texts) {
		t.Fatalf("got %d vectors, want %d", len(vectors), len(texts))
	}
	want := 1 / math.Sqrt(embeddingDimensions)
	for i, v := range vectors {
		var sum float64
		for _, x := range v {
			sum += x * x
		}
		if len(v) != embeddingDimensions || math.Abs(sum-1) > 1e-9 || math.Abs(v[0]-want) > 1e-12 {
			t.Fatalf("vector %d: len %d, squared norm %v, v[0] %v", i, len(v), sum, v[0])
		}
	}
}

func TestEmbedBatchErrors(t *testing.T) {
	quota := `{"error":{"code":429,"message":"You exceeded your current quota.","status":"RESOURCE_EXHAUSTED"}}`
	tests := []struct {
		name        string
		gemini      *fakeGemini
		wantErr     []string
		wantLimited bool
	}{
		{name: "full-size vectors", gemini: &fakeGemini{dims: 3072}, wantErr: []string{"3072 dimensions, want 1536"}},
		{name: "short vectors", gemini: &fakeGemini{dims: 8}, wantErr: []string{"8 dimensions"}},
		{name: "free-tier quota", gemini: &fakeGemini{failStatus: http.StatusTooManyRequests, failBody: quota}, wantErr: []string{"HTTP 429", "RESOURCE_EXHAUSTED"}, wantLimited: true},
		{name: "server error", gemini: &fakeGemini{failStatus: http.StatusServiceUnavailable, failBody: "<html>unavailable</html>"}, wantErr: []string{"HTTP 503", "Service Unavailable"}},
		{
			name:    "key echoed in an error body",
			gemini:  &fakeGemini{failStatus: http.StatusBadRequest, failBody: `{"error":{"message":"API key not valid: ` + testGeminiKey + `","status":"INVALID_ARGUMENT"}}`},
			wantErr: []string{"HTTP 400", "[redacted]"},
		},
		{name: "undecodable body", gemini: &fakeGemini{failStatus: http.StatusOK, failBody: "not json"}, wantErr: []string{"decoding"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tc.gemini.t = t
			_, err := testEmbedder(t, tc.gemini).embedBatch(context.Background(), []string{"Heat. A heist."})
			if err == nil {
				t.Fatal("expected an error")
			}
			for _, want := range tc.wantErr {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not contain %q", err, want)
				}
			}
			if strings.Contains(err.Error(), testGeminiKey) {
				t.Errorf("error leaks the key: %q", err)
			}
			if errors.Is(err, errRateLimited) != tc.wantLimited {
				t.Errorf("errors.Is(err, errRateLimited) = %v, want %v", !tc.wantLimited, tc.wantLimited)
			}
			if len(tc.gemini.batches) != 1 {
				t.Errorf("calls = %d, want 1 (no retries)", len(tc.gemini.batches))
			}
		})
	}
}

func TestEmbedBatchRejectsMissingEmbeddings(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"embeddings":[]}`))
	}))
	defer srv.Close()
	e := newDocumentEmbedder(srv.Client(), testGeminiKey, defaultEmbeddingModel)
	e.baseURL = srv.URL
	if _, err := e.embedBatch(context.Background(), []string{"a", "b"}); err == nil || !strings.Contains(err.Error(), "0 embeddings for 2 texts") {
		t.Fatalf("err = %v", err)
	}
}

func TestEmbedDocumentsStopsAtFirstFailure(t *testing.T) {
	gemini := &fakeGemini{t: t, failAfter: 1, failStatus: http.StatusTooManyRequests, failBody: `{"error":{"status":"RESOURCE_EXHAUSTED","message":"quota"}}`}
	vectors, err := testEmbedder(t, gemini).embedDocuments(context.Background(), numberedTexts(250))
	if !errors.Is(err, errRateLimited) {
		t.Fatalf("err = %v, want errRateLimited", err)
	}
	if len(vectors) != 100 {
		t.Errorf("kept %d vectors, want the first batch of 100", len(vectors))
	}
	if len(gemini.batches) != 2 {
		t.Errorf("calls = %d, want 2", len(gemini.batches))
	}
}

func TestEmbedBatchTruncatesLongText(t *testing.T) {
	gemini := &fakeGemini{t: t}
	if _, err := testEmbedder(t, gemini).embedBatch(context.Background(), []string{strings.Repeat("가", 5000)}); err != nil {
		t.Fatal(err)
	}
	if got := len([]rune(gemini.texts()[0])); got != maxEmbedRunes {
		t.Errorf("sent %d runes, want %d", got, maxEmbedRunes)
	}
}

func TestSplitBatches(t *testing.T) {
	long := strings.Repeat("a", maxEmbedRunes)
	tests := []struct {
		name  string
		texts []string
		sizes []int
	}{
		{name: "empty", texts: nil, sizes: nil},
		{name: "under the count cap", texts: numberedTexts(99), sizes: []int{99}},
		{name: "count cap", texts: numberedTexts(201), sizes: []int{100, 100, 1}},
		{name: "token cap", texts: slicesRepeat(long, 60), sizes: []int{29, 29, 2}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			batches := splitBatches(tc.texts)
			var sizes []int
			var joined []string
			for _, b := range batches {
				sizes = append(sizes, len(b))
				joined = append(joined, b...)
				tokens := 0
				for _, text := range b {
					tokens += estimateTokens(text)
				}
				if tokens > maxBatchTokens {
					t.Errorf("batch of %d texts estimates %d tokens", len(b), tokens)
				}
			}
			if fmt.Sprint(sizes) != fmt.Sprint(tc.sizes) {
				t.Errorf("sizes = %v, want %v", sizes, tc.sizes)
			}
			if strings.Join(joined, "|") != strings.Join(tc.texts, "|") {
				t.Error("batches do not reassemble the input in order")
			}
		})
	}
}

func slicesRepeat(s string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = s
	}
	return out
}

// The default pacing must keep any 60-second window to one batch, so the
// free tier's per-minute request and token limits hold.
func TestDefaultPacingFitsTheFreeTier(t *testing.T) {
	e := newDocumentEmbedder(http.DefaultClient, testGeminiKey, defaultEmbeddingModel)
	if e.limiter.Burst() != 1 {
		t.Errorf("burst = %d, want 1", e.limiter.Burst())
	}
	interval := time.Duration(float64(time.Second) / float64(e.limiter.Limit()))
	if interval < time.Minute*maxBatchTexts/freeTierRequestsPerMinute || interval < time.Minute {
		t.Errorf("batch interval = %v, want at least a minute per %d texts", interval, freeTierRequestsPerMinute)
	}
	if maxBatchTexts > freeTierRequestsPerMinute || maxBatchTokens > freeTierTokensPerMinute {
		t.Errorf("one batch (%d texts, %d tokens) exceeds a minute's quota", maxBatchTexts, maxBatchTokens)
	}
	if e.model != "gemini-embedding-001" || newDocumentEmbedder(http.DefaultClient, "k", "models/gemini-embedding-001").model != "gemini-embedding-001" {
		t.Errorf("model = %q", e.model)
	}
}

func TestEstimateTokensOverestimates(t *testing.T) {
	// About 4 bytes a token in English and a token a character in Korean.
	if got := estimateTokens(strings.Repeat("abcd", 100)); got < 100 {
		t.Errorf("English estimate = %d, want at least 100", got)
	}
	if got := estimateTokens(strings.Repeat("영화", 50)); got < 100 {
		t.Errorf("Korean estimate = %d, want at least 100", got)
	}
}

func TestNormalizeVector(t *testing.T) {
	got, err := normalizeVector([]float64{3, 4})
	if err != nil || math.Abs(got[0]-0.6) > 1e-12 || math.Abs(got[1]-0.8) > 1e-12 {
		t.Errorf("normalizeVector(3, 4) = %v, %v", got, err)
	}
	if _, err := normalizeVector([]float64{0, 0}); err == nil {
		t.Error("expected an error for a zero vector")
	}
}
