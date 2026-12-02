package handlers_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/harshilc/cinematch-backend/assistant"
	"github.com/harshilc/cinematch-backend/db"
	"github.com/harshilc/cinematch-backend/handlers"
	"github.com/harshilc/cinematch-backend/llm"
	"github.com/harshilc/cinematch-backend/middleware"
	"github.com/harshilc/cinematch-backend/telemetry"
	"github.com/harshilc/cinematch-backend/telemetry/telemetrytest"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
)

// childSpanRunner starts a span from the run context, as the agent's tool
// and model calls do.
type childSpanRunner struct{ stubRunner }

func (r *childSpanRunner) Run(ctx context.Context, req assistant.Request, emit assistant.Emitter) assistant.Outcome {
	_, span := telemetry.Tracer().Start(ctx, "execute_tool search_catalog")
	span.End()
	return r.stubRunner.Run(ctx, req, emit)
}

const tracedPrompt = `{"messages":[{"role":"user","content":"a mind-bending dream heist film"}]}`

// serveAssistant posts body as the signed-in test user.
func serveAssistant(t *testing.T, handler http.HandlerFunc, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/assistant", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(middleware.WithUserID(req.Context(), "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"))
	rec := httptest.NewRecorder()
	handler(rec, req)
	return rec
}

func doneEvent(t *testing.T, body string) handlers.DoneData {
	t.Helper()
	events := parseSSE(t, body)
	var done handlers.DoneData
	if err := json.Unmarshal([]byte(events[len(events)-1].data), &done); err != nil {
		t.Fatal(err)
	}
	return done
}

func TestRunAssistantTracesTheRun(t *testing.T) {
	rec := telemetrytest.Install(t)
	runner := &childSpanRunner{stubRunner{model: "qwen3:8b", outcome: assistant.Outcome{
		Status: assistant.StatusPicks,
		Model:  "qwen3:8b",
		Picks:  []assistant.Pick{{Movie: sampleMovies[0], Reason: "Dream heist."}},
		Steps:  []assistant.StepRecord{{Tool: "search_catalog", ResultCount: 8}},
		Usage:  llm.Usage{InputTokens: 900, OutputTokens: 120},
	}}}
	srv := handlers.RunAssistant(runner, &stubAssistantStore{}, testLimits)

	resp := serveAssistant(t, srv, tracedPrompt)
	if resp.Code != http.StatusOK {
		t.Fatalf("status = %d", resp.Code)
	}
	done := doneEvent(t, resp.Body.String())

	runs := rec.Named("invoke_agent cinematch-assistant")
	if len(runs) != 1 {
		t.Fatalf("got %d run spans, want 1", len(runs))
	}
	run := runs[0]
	if done.TraceID == "" || done.TraceID != run.SpanContext().TraceID().String() {
		t.Errorf("done trace_id = %q, run trace %s", done.TraceID, run.SpanContext().TraceID())
	}
	want := map[string]string{
		"gen_ai.operation.name":        "invoke_agent",
		"gen_ai.agent.name":            "cinematch-assistant",
		"gen_ai.request.model":         "qwen3:8b",
		"gen_ai.usage.input_tokens":    "900",
		"gen_ai.usage.output_tokens":   "120",
		"cinematch.run_id":             done.RunID,
		"cinematch.status":             "picks",
		"cinematch.tool_calls":         "1",
		"cinematch.picks":              "1",
		"cinematch.model_allowed":      "true",
		"cinematch.ungrounded_dropped": "0",
	}
	for key, value := range want {
		got, ok := telemetrytest.Attr(run, attribute.Key(key))
		if !ok || got.Emit() != value {
			t.Errorf("%s = %q (present %v), want %q", key, got.Emit(), ok, value)
		}
	}
	child := rec.Named("execute_tool search_catalog")[0]
	if child.Parent().SpanID() != run.SpanContext().SpanID() {
		t.Error("spans started by the runner are not children of the run span")
	}
	rec.AssertNoText(t, "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", "mind-bending", "Dream heist", sampleMovies[0].Title)
}

func TestRunAssistantMarksFailedRuns(t *testing.T) {
	rec := telemetrytest.Install(t)
	runner := &stubRunner{model: "qwen3:8b", outcome: assistant.Outcome{Status: assistant.StatusError, Model: "qwen3:8b"}}

	serveAssistant(t, handlers.RunAssistant(runner, &stubAssistantStore{}, testLimits), tracedPrompt)

	run := rec.Named("invoke_agent cinematch-assistant")[0]
	if run.Status().Code != codes.Error {
		t.Errorf("status = %v, want error", run.Status())
	}
	if got, _ := telemetrytest.Attr(run, semconv.ErrorTypeKey); got.AsString() != "run_error" {
		t.Errorf("error.type = %q, want run_error", got.AsString())
	}
}

func TestRunAssistantTracesOnlyReservedRuns(t *testing.T) {
	rec := telemetrytest.Install(t)
	runner := &stubRunner{model: "qwen3:8b"}
	store := &stubAssistantStore{deny: "user", usage: db.AssistantUsage{UserRuns: testLimits.UserDailyRuns}}

	resp := serveAssistant(t, handlers.RunAssistant(runner, store, testLimits), tracedPrompt)

	if resp.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", resp.Code)
	}
	if spans := rec.Spans(); len(spans) != 0 {
		t.Errorf("a refused run recorded %d spans", len(spans))
	}
}

func TestRunAssistantOmitsTraceIDWithoutTracing(t *testing.T) {
	runner := &stubRunner{model: "qwen3:8b", outcome: assistant.Outcome{Status: assistant.StatusPicks, Model: "qwen3:8b"}}

	resp := serveAssistant(t, handlers.RunAssistant(runner, &stubAssistantStore{}, testLimits), tracedPrompt)

	if done := doneEvent(t, resp.Body.String()); done.TraceID != "" {
		t.Errorf("trace_id = %q with tracing off", done.TraceID)
	}
}
