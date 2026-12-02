package assistant

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/harshilc/cinematch-backend/db"
	"github.com/harshilc/cinematch-backend/llm"
	"github.com/harshilc/cinematch-backend/telemetry"
	"github.com/harshilc/cinematch-backend/telemetry/telemetrytest"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
)

// runTraced runs the agent under a parent span, as the handler does, and
// returns the finished parent.
func runTraced(t *testing.T, rec *telemetrytest.Recorder, agent *Agent, req Request) (Outcome, sdktrace.ReadOnlySpan) {
	t.Helper()
	ctx, parent := telemetry.Tracer().Start(context.Background(), "invoke_agent test")
	_, emit := collect()
	out := agent.Run(ctx, req, emit)
	parent.End()
	return out, rec.Named("invoke_agent test")[0]
}

func spanAttr(t *testing.T, span sdktrace.ReadOnlySpan, key attribute.Key) string {
	t.Helper()
	v, ok := telemetrytest.Attr(span, key)
	if !ok {
		t.Errorf("span %q has no %s", span.Name(), key)
	}
	return v.Emit()
}

func nudges(span sdktrace.ReadOnlySpan) []string {
	var kinds []string
	for _, e := range span.Events() {
		if e.Name != "cinematch.nudge" {
			continue
		}
		for _, kv := range e.Attributes {
			if kv.Key == "cinematch.nudge.kind" {
				kinds = append(kinds, kv.Value.AsString())
			}
		}
	}
	return kinds
}

func TestRunTracesToolCallsUnderTheRunSpan(t *testing.T) {
	rec := telemetrytest.Install(t)
	catalog := &stubCatalog{hits: []db.SearchHit{hit(oldboy, 0.56), hit(iSawTheDevil, 0.53)}}
	model := &scriptedModel{replies: []llm.Completion{
		toolCall("c1", toolSearchCatalog, `{"query":"revenge thriller","language":"korean"}`),
		text("Oldboy is a strong pick."),
		toolCall("c2", toolPresentPicks, `{"message":"Two Korean revenge classics.","picks":[{"ref":"t1","reason":"A man hunts his captor."},{"ref":"t9","reason":"Invented."}]}`),
	}}

	out, run := runTraced(t, rec, newTestAgent(model, catalog, &stubTitles{}), request)
	if out.Status != StatusPicks {
		t.Fatalf("status = %q, want picks", out.Status)
	}

	search := rec.Named("execute_tool search_catalog")
	picks := rec.Named("execute_tool present_picks")
	if len(search) != 1 || len(picks) != 1 {
		t.Fatalf("got %d search and %d present_picks spans, want 1 each", len(search), len(picks))
	}
	for _, span := range []sdktrace.ReadOnlySpan{search[0], picks[0]} {
		if span.Parent().SpanID() != run.SpanContext().SpanID() {
			t.Errorf("%q is not a child of the run span", span.Name())
		}
		if got := spanAttr(t, span, telemetry.OperationName); got != "execute_tool" {
			t.Errorf("%q operation = %q", span.Name(), got)
		}
		if span.Status().Code == codes.Error {
			t.Errorf("%q failed: %v", span.Name(), span.Status())
		}
	}
	if got := spanAttr(t, search[0], telemetry.ToolCallID); got != "c1" {
		t.Errorf("call id = %q, want c1", got)
	}
	if got := spanAttr(t, search[0], "cinematch.tool.result_count"); got != "2" {
		t.Errorf("result count = %q, want 2", got)
	}
	if got := spanAttr(t, search[0], "cinematch.tool.retrieval"); got != "hybrid" {
		t.Errorf("retrieval = %q, want hybrid", got)
	}
	if got := spanAttr(t, picks[0], "cinematch.picks.count"); got != "1" {
		t.Errorf("picks = %q, want 1", got)
	}
	if got := spanAttr(t, picks[0], "cinematch.picks.ungrounded"); got != "1" {
		t.Errorf("ungrounded = %q, want 1", got)
	}
	if got := nudges(run); len(got) != 1 || got[0] != "finish" {
		t.Errorf("nudges = %v, want [finish]", got)
	}
	rec.AssertNoText(t, request.Turns[0].Content, "revenge thriller", "Oldboy", "Two Korean", "hunts his captor", "user-1")
}

func TestRunTracesFailures(t *testing.T) {
	tests := []struct {
		name      string
		catalog   *stubCatalog
		replies   []llm.Completion
		span      string
		wantError string
		wantNudge []string
	}{
		{
			name:      "tool error",
			catalog:   &stubCatalog{err: errors.New("db down")},
			replies:   []llm.Completion{toolCall("c1", toolSearchCatalog, `{"query":"revenge"}`), text("Which mood are you after?")},
			span:      "execute_tool search_catalog",
			wantError: "tool_error",
		},
		{
			name:    "no grounded picks",
			catalog: &stubCatalog{hits: []db.SearchHit{hit(oldboy, 0.5)}},
			replies: []llm.Completion{
				toolCall("c1", toolSearchCatalog, `{"query":"revenge"}`),
				toolCall("c2", toolPresentPicks, `{"message":"Picks.","picks":[{"ref":"t7","reason":"Invented."}]}`),
				toolCall("c3", toolPresentPicks, `{"message":"Picks.","picks":[{"ref":"t1","reason":"Grounded."}]}`),
			},
			span:      "execute_tool present_picks",
			wantError: "ungrounded",
		},
		{
			name:      "titles from memory before any tool",
			catalog:   &stubCatalog{hits: []db.SearchHit{hit(oldboy, 0.5)}},
			replies:   []llm.Completion{text("Try Inception and Interstellar."), text("Try Inception and Interstellar.")},
			wantNudge: []string{"search"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := telemetrytest.Install(t)
			_, run := runTraced(t, rec, newTestAgent(&scriptedModel{replies: tc.replies}, tc.catalog, &stubTitles{}), request)
			if tc.span != "" {
				failed := rec.Named(tc.span)[0]
				if got := spanAttr(t, failed, semconv.ErrorTypeKey); got != tc.wantError {
					t.Errorf("error.type = %q, want %q", got, tc.wantError)
				}
				if failed.Status().Code != codes.Error {
					t.Errorf("status = %v, want error", failed.Status())
				}
			}
			if got := nudges(run); len(got) != len(tc.wantNudge) || (len(got) > 0 && got[0] != tc.wantNudge[0]) {
				t.Errorf("nudges = %v, want %v", got, tc.wantNudge)
			}
			rec.AssertNoText(t, "db down", "Inception", "Invented")
		})
	}
}

func TestRunMarksTheRunTokenCap(t *testing.T) {
	rec := telemetrytest.Install(t)
	heavy := toolCall("c1", toolSearchCatalog, `{"query":"revenge"}`)
	heavy.Usage = llm.Usage{InputTokens: 13_000, OutputTokens: 10}
	catalog := &stubCatalog{hits: []db.SearchHit{hit(oldboy, 0.5)}}

	_, run := runTraced(t, rec, newTestAgent(&scriptedModel{replies: []llm.Completion{heavy, heavy}}, catalog, &stubTitles{}), request)

	for _, e := range run.Events() {
		if e.Name == "cinematch.run_token_cap" {
			return
		}
	}
	t.Error("run span has no cinematch.run_token_cap event")
}

// A completion can hold any number of present_picks calls; only the first
// maxToolCallsPerTurn are traced.
func TestRunBoundsPresentPicksSpans(t *testing.T) {
	rec := telemetrytest.Install(t)
	catalog := &stubCatalog{hits: []db.SearchHit{hit(oldboy, 0.5)}}
	flood := llm.Completion{Message: llm.Message{Role: llm.RoleAssistant}, Usage: llm.Usage{InputTokens: 100, OutputTokens: 20}}
	for i := range 12 {
		flood.Message.ToolCalls = append(flood.Message.ToolCalls, llm.ToolCall{
			ID: fmt.Sprintf("p%d", i), Type: "function",
			Function: llm.FunctionCall{Name: toolPresentPicks, Arguments: `{"message":"Picks.","picks":[{"ref":"t9","reason":"Invented."}]}`},
		})
	}
	model := &scriptedModel{replies: []llm.Completion{toolCall("c1", toolSearchCatalog, `{"query":"revenge"}`), flood}}

	runTraced(t, rec, newTestAgent(model, catalog, &stubTitles{}), request)

	if got := len(rec.Named("execute_tool present_picks")); got != maxToolCallsPerTurn {
		t.Errorf("present_picks spans = %d, want %d", got, maxToolCallsPerTurn)
	}
}
