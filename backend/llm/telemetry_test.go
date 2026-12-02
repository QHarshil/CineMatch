package llm

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/harshilc/cinematch-backend/telemetry"
	"github.com/harshilc/cinematch-backend/telemetry/telemetrytest"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
	"go.opentelemetry.io/otel/trace"
)

const toolCallReply = `{"choices":[{"message":{"content":"Which decade suits you?","tool_calls":[{"id":"call_1","type":"function","function":{"name":"search_catalog","arguments":"{\"query\":\"heist\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":120,"completion_tokens":18}}`

func TestCompleteRecordsChatSpanAndMetrics(t *testing.T) {
	rec := telemetrytest.Install(t)
	client := newTestClient(t, http.StatusOK, toolCallReply, nil)

	prompt := "a slow heist film my sister would like"
	if _, err := client.Complete(context.Background(), []Message{{Role: RoleUser, Content: prompt}}, nil); err != nil {
		t.Fatal(err)
	}

	spans := rec.Named("chat test-model")
	if len(spans) != 1 {
		t.Fatalf("got %d chat spans, want 1", len(spans))
	}
	span := spans[0]
	if span.SpanKind() != trace.SpanKindClient {
		t.Errorf("span kind = %v, want client", span.SpanKind())
	}
	if span.Status().Code == codes.Error {
		t.Errorf("status = %v, want unset", span.Status())
	}
	wantAttrs := map[attribute.Key]string{
		telemetry.OperationName:         "chat",
		telemetry.ProviderName:          "127.0.0.1",
		telemetry.RequestModel:          "test-model",
		semconv.ServerAddressKey:        "127.0.0.1",
		telemetry.UsageInputTokens:      "120",
		telemetry.UsageOutputTokens:     "18",
		telemetry.ResponseFinishReasons: `["tool_calls"]`,
		telemetry.RequestMaxTokens:      "800",
	}
	for key, want := range wantAttrs {
		got, ok := telemetrytest.Attr(span, key)
		if !ok || got.Emit() != want {
			t.Errorf("%s = %q (present %v), want %q", key, got.Emit(), ok, want)
		}
	}
	rec.AssertNoText(t, prompt, "Which decade", "heist", "test-key")

	duration := rec.Metric(t, "gen_ai.client.operation.duration").Data.(metricdata.Histogram[float64])
	if len(duration.DataPoints) != 1 || duration.DataPoints[0].Count != 1 {
		t.Fatalf("duration points = %+v, want one call", duration.DataPoints)
	}
	if _, failed := duration.DataPoints[0].Attributes.Value(semconv.ErrorTypeKey); failed {
		t.Error("a successful call recorded error.type")
	}
	tokens := rec.Metric(t, "gen_ai.client.token.usage").Data.(metricdata.Histogram[int64])
	sums := map[string]int64{}
	for _, p := range tokens.DataPoints {
		kind, _ := p.Attributes.Value(telemetry.TokenType)
		sums[kind.AsString()] = p.Sum
	}
	if sums["input"] != 120 || sums["output"] != 18 {
		t.Errorf("token usage = %v, want input 120 and output 18", sums)
	}
}

func TestCompleteRecordsErrorType(t *testing.T) {
	tests := []struct {
		name   string
		status int
		delay  time.Duration
		want   string
	}{
		{name: "rate limited", status: http.StatusTooManyRequests, want: "429"},
		{name: "server error", status: http.StatusInternalServerError, want: "500"},
		{name: "timeout", status: http.StatusOK, delay: 200 * time.Millisecond, want: "timeout"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := telemetrytest.Install(t)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				select {
				case <-time.After(tc.delay):
				case <-r.Context().Done():
					return
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(`{"error":{"message":"quota for prompt 'secret heist plan' exceeded"}}`))
			}))
			t.Cleanup(srv.Close)
			client := NewClient(Config{BaseURL: srv.URL, Model: "test-model", Timeout: 50 * time.Millisecond})

			if _, err := client.Complete(context.Background(), []Message{{Role: RoleUser, Content: "hi"}}, nil); err == nil {
				t.Fatal("expected an error")
			}

			span := rec.Named("chat test-model")[0]
			if got, _ := telemetrytest.Attr(span, semconv.ErrorTypeKey); got.AsString() != tc.want {
				t.Errorf("error.type = %q, want %q", got.AsString(), tc.want)
			}
			if span.Status().Code != codes.Error {
				t.Errorf("status = %v, want error", span.Status())
			}
			rec.AssertNoText(t, "secret heist plan")

			duration := rec.Metric(t, "gen_ai.client.operation.duration").Data.(metricdata.Histogram[float64])
			if got, _ := duration.DataPoints[0].Attributes.Value(semconv.ErrorTypeKey); got.AsString() != tc.want {
				t.Errorf("duration error.type = %q, want %q", got.AsString(), tc.want)
			}
		})
	}
}

func TestDescribeProvider(t *testing.T) {
	tests := []struct {
		baseURL      string
		wantProvider string
		wantHost     string
		wantPort     int
	}{
		{"https://generativelanguage.googleapis.com/v1beta/openai", "gcp.gemini", "generativelanguage.googleapis.com", 443},
		{"http://localhost:11434/v1", "ollama", "localhost", 11434},
		{"https://api.groq.com/openai/v1", "groq", "api.groq.com", 443},
		{"https://openrouter.ai/api/v1", "openrouter", "openrouter.ai", 443},
		{"https://api.openai.com/v1", "openai", "api.openai.com", 443},
		{"http://models.internal/v1", "models.internal", "models.internal", 80},
		{"not a url", "unknown", "", 0},
	}
	for _, tc := range tests {
		t.Run(tc.baseURL, func(t *testing.T) {
			provider, host, port := describeProvider(tc.baseURL)
			if provider != tc.wantProvider || host != tc.wantHost || port != tc.wantPort {
				t.Errorf("got %s %s %s, want %s %s %s", provider, host, strconv.Itoa(port), tc.wantProvider, tc.wantHost, strconv.Itoa(tc.wantPort))
			}
		})
	}
}
