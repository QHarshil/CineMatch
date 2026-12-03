package assistant

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/harshilc/cinematch-backend/db"
	"github.com/harshilc/cinematch-backend/llm"
	"github.com/harshilc/cinematch-backend/telemetry"
	"github.com/harshilc/cinematch-backend/telemetry/telemetrytest"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// fakeEngine stands in for the LangGraph engine: it calls the given tools
// back over MCP with the run's token, then sends reply.
type fakeEngine struct {
	calls []mcp.CallToolParams
	// checkRound posts the round check after the calls, as the engine does
	// after each model turn that called tools.
	checkRound bool
	reply      string
	status     int
	delay      time.Duration
	received   engineRequest
	header     http.Header
	round      roundReply
}

func (f *fakeEngine) serve(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.header = r.Header.Clone()
		if err := json.NewDecoder(r.Body).Decode(&f.received); err != nil {
			t.Errorf("engine request: %v", err)
		}
		if len(f.calls) > 0 {
			session, err := connectEngine(t, f.received.Tools.URL, f.received.Tools.Token)
			if err != nil {
				t.Errorf("engine connect: %v", err)
				return
			}
			for _, call := range f.calls {
				if _, err := session.CallTool(r.Context(), &call); err != nil {
					t.Errorf("engine tool call %s: %v", call.Name, err)
				}
			}
		}
		if f.checkRound {
			req, _ := http.NewRequestWithContext(r.Context(), http.MethodPost, strings.TrimRight(f.received.Tools.URL, "/")+"/round", strings.NewReader("{}"))
			req.Header.Set("Authorization", "Bearer "+f.received.Tools.Token)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Errorf("engine round check: %v", err)
				return
			}
			if err := json.NewDecoder(resp.Body).Decode(&f.round); err != nil {
				t.Errorf("engine round reply: %v", err)
			}
			resp.Body.Close()
		}
		if f.delay > 0 {
			select {
			case <-time.After(f.delay):
			case <-r.Context().Done():
				return
			}
		}
		if f.status != 0 {
			w.WriteHeader(f.status)
		}
		_, _ = w.Write([]byte(f.reply))
	}))
	t.Cleanup(srv.Close)
	return srv
}

var (
	engineSearch  = mcp.CallToolParams{Name: toolSearchCatalog, Arguments: map[string]any{"query": "korean revenge"}}
	enginePresent = mcp.CallToolParams{Name: toolPresentPicks, Arguments: map[string]any{
		"message": "One to start with.", "picks": []map[string]string{{"ref": "t1", "reason": "A revenge thriller."}},
	}}
)

func TestRemoteRunnerComposesEveryEnding(t *testing.T) {
	tests := []struct {
		name       string
		engine     fakeEngine
		deadline   time.Duration
		wantStatus string
		wantText   string // substring of the outcome message
		wantTokens int    // input plus output tokens charged to the run
		wantSteps  int
	}{
		{
			name:       "picks through the tool server",
			engine:     fakeEngine{calls: []mcp.CallToolParams{engineSearch, enginePresent}, reply: `{"kind":"picks","usage":{"input_tokens":900,"output_tokens":60},"model_calls":2,"model_ms":1500}`},
			wantStatus: StatusPicks, wantText: "One to start with.", wantTokens: 960, wantSteps: 1,
		},
		{
			name:       "clarifying question before any tool",
			engine:     fakeEngine{reply: `{"kind":"text","text":"Films or series?","usage":{"input_tokens":300,"output_tokens":8},"model_calls":1}`},
			wantStatus: StatusAnswered, wantText: "Films or series?", wantTokens: 308,
		},
		{
			name:       "titles from memory before any tool get search results",
			engine:     fakeEngine{reply: `{"kind":"text","text":"Watch Oldboy and Mother.","usage":{"input_tokens":300,"output_tokens":8}}`},
			wantStatus: StatusFallback, wantText: noticeSteps, wantTokens: 308,
		},
		{
			name:       "text after tools shows grounded titles",
			engine:     fakeEngine{calls: []mcp.CallToolParams{engineSearch}, reply: `{"kind":"text","text":"Oldboy is great.","usage":{"input_tokens":500,"output_tokens":20}}`},
			wantStatus: StatusFallback, wantText: noticeSteps, wantTokens: 520, wantSteps: 1,
		},
		{
			name:       "caps ran out",
			engine:     fakeEngine{calls: []mcp.CallToolParams{engineSearch}, reply: `{"kind":"gave_up","usage":{"input_tokens":24000}}`},
			wantStatus: StatusFallback, wantText: noticeSteps, wantTokens: 24000, wantSteps: 1,
		},
		{
			name:       "provider at capacity",
			engine:     fakeEngine{reply: `{"kind":"error","error_code":"rate_limited"}`},
			wantStatus: StatusFallback, wantText: noticeBusy,
		},
		{
			name:       "picks claimed but never accepted",
			engine:     fakeEngine{reply: `{"kind":"picks","usage":{"input_tokens":100}}`},
			wantStatus: StatusFallback, wantText: noticeSteps, wantTokens: 100,
		},
		{
			name:       "engine down is charged the whole run",
			engine:     fakeEngine{status: http.StatusInternalServerError, reply: `oops`},
			wantStatus: StatusFallback, wantText: noticeOffline, wantTokens: MaxRunTokens,
		},
		{
			name:       "malformed reply",
			engine:     fakeEngine{reply: `{"kind":`},
			wantStatus: StatusFallback, wantText: noticeOffline, wantTokens: MaxRunTokens,
		},
		{
			name:       "unknown kind",
			engine:     fakeEngine{reply: `{"kind":"shrug"}`},
			wantStatus: StatusFallback, wantText: noticeOffline, wantTokens: MaxRunTokens,
		},
		{
			name:       "engine past its deadline",
			engine:     fakeEngine{delay: 5 * time.Second, reply: `{"kind":"text","text":"late?"}`},
			deadline:   10 * time.Millisecond,
			wantStatus: StatusFallback, wantText: noticeOffline, wantTokens: MaxRunTokens,
		},
		{
			name:       "accepted picks stand when the engine then fails",
			engine:     fakeEngine{calls: []mcp.CallToolParams{engineSearch, enginePresent}, status: http.StatusInternalServerError, reply: `oops`},
			wantStatus: StatusPicks, wantText: "One to start with.", wantTokens: MaxRunTokens, wantSteps: 1,
		},
		{
			name:       "ended with no ending recorded",
			engine:     fakeEngine{calls: []mcp.CallToolParams{engineSearch}, reply: `{"kind":"ended","usage":{"input_tokens":400}}`},
			wantStatus: StatusFallback, wantText: noticeSteps, wantTokens: 400, wantSteps: 1,
		},
		{
			name:       "negative usage is not credited back",
			engine:     fakeEngine{reply: `{"kind":"text","text":"Films or series?","usage":{"input_tokens":-5000,"output_tokens":-1}}`},
			wantStatus: StatusAnswered, wantText: "Films or series?",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			engine := tc.engine
			engineSrv := engine.serve(t)
			tools := NewToolServer()
			toolsSrv := httptest.NewServer(tools.Handler())
			defer toolsSrv.Close()
			deadline := tc.deadline
			if deadline == 0 {
				deadline = 5 * time.Second
			}
			catalog := &stubCatalog{hits: []db.SearchHit{hit(oldboy, 0.9), hit(mother, 0.7)}}
			runner := NewRemoteRunner(newTestAgent(nil, catalog, &stubTitles{}), tools, RemoteConfig{
				EngineURL: engineSrv.URL, ToolsURL: toolsSrv.URL, Engine: EngineLangGraph,
				Model: "test-model", Temperature: 0.3, MaxTokens: 800, Deadline: deadline,
			})
			events, emit := collect()

			out := runner.Run(context.Background(), Request{UserID: "user-1", Turns: []Turn{{Role: "user", Content: "a korean revenge thriller"}}}, emit)

			if out.Status != tc.wantStatus || !strings.Contains(out.Message, tc.wantText) {
				t.Fatalf("outcome %q %q, want %q containing %q", out.Status, out.Message, tc.wantStatus, tc.wantText)
			}
			if got := out.Usage.InputTokens + out.Usage.OutputTokens; got != tc.wantTokens {
				t.Errorf("tokens charged = %d, want %d", got, tc.wantTokens)
			}
			if len(out.Steps) != tc.wantSteps {
				t.Errorf("steps = %d, want %d", len(out.Steps), tc.wantSteps)
			}
			if out.Model != "langgraph/test-model" || out.Engine != EngineLangGraph {
				t.Errorf("model %q engine %q", out.Model, out.Engine)
			}
			types := eventTypes(*events)
			if len(types) == 0 || types[0] != EventStart {
				t.Errorf("events = %v, want start first", types)
			}
			answers := 0
			for _, typ := range types {
				if typ == EventPicks {
					answers++
				}
			}
			if answers > 1 {
				t.Errorf("events = %v, want at most one picks event", types)
			}
		})
	}
}

// A clarify decision taken at the round check is the run's answer, whatever
// the engine replies afterwards.
func TestRemoteRunnerKeepsTheRoundCheckAnswer(t *testing.T) {
	tests := []struct {
		name       string
		engine     fakeEngine
		wantTokens int
	}{
		{"engine reports ended", fakeEngine{reply: `{"kind":"ended","usage":{"input_tokens":700,"output_tokens":30},"model_calls":1}`}, 730},
		{"engine fails after the round", fakeEngine{status: http.StatusBadGateway, reply: `oops`}, MaxRunTokens},
		{"engine claims text", fakeEngine{reply: `{"kind":"text","text":"Watch Oldboy.","usage":{"input_tokens":10}}`}, 10},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			engine := tc.engine
			engine.calls = []mcp.CallToolParams{{Name: toolSearchCatalog, Arguments: map[string]any{"query": "korean"}}}
			engine.checkRound = true
			engineSrv := engine.serve(t)
			tools := NewToolServer()
			toolsSrv := httptest.NewServer(tools.Handler())
			defer toolsSrv.Close()
			agent := askingAgent(ClarifyOn, &stubCatalog{hits: eightTitles()}, &stubTitles{})
			runner := NewRemoteRunner(agent, tools, RemoteConfig{
				EngineURL: engineSrv.URL, ToolsURL: toolsSrv.URL + "/", Engine: EngineLangGraph,
				Model: "test-model", Deadline: 5 * time.Second,
			})
			events, emit := collect()

			out := runner.Run(context.Background(), vagueRequest, emit)

			if !engine.round.End || !engine.round.Grounded {
				t.Fatalf("round reply %+v, want end and grounded", engine.round)
			}
			if out.Status != StatusAnswered || out.Message != "Films or series?" || !out.Policy.Executed {
				t.Fatalf("outcome %s %q, policy %+v", out.Status, out.Message, out.Policy)
			}
			if got := out.Usage.InputTokens + out.Usage.OutputTokens; got != tc.wantTokens {
				t.Errorf("tokens charged = %d, want %d", got, tc.wantTokens)
			}
			want := []string{EventStart, EventToolCall, EventToolResult, EventClarify, EventMessage}
			if got := eventTypes(*events); !slices.Equal(got, want) {
				t.Fatalf("events = %v, want %v", got, want)
			}
		})
	}
}

// The engine request carries the run's trace context, so the engine's spans
// join the same trace.
func TestRemoteRunnerSendsTheTraceContext(t *testing.T) {
	telemetrytest.Install(t)
	engine := fakeEngine{reply: `{"kind":"text","text":"Films or series?"}`}
	engineSrv := engine.serve(t)
	runner := NewRemoteRunner(newTestAgent(nil, &stubCatalog{}, &stubTitles{}), NewToolServer(), RemoteConfig{
		EngineURL: engineSrv.URL, ToolsURL: "http://127.0.0.1:1/", Engine: EngineLangGraph,
		Model: "test-model", Deadline: time.Second,
	})
	ctx, span := telemetry.Tracer().Start(context.Background(), "invoke_agent test")
	defer span.End()

	runner.Run(ctx, request, func(Event) {})

	traceID := span.SpanContext().TraceID().String()
	if got := engine.header.Get("traceparent"); !strings.Contains(got, traceID) {
		t.Fatalf("traceparent %q, want trace %s", got, traceID)
	}
}

// The engine gets what the Go loop would send: the dated instructions, the
// trimmed history, the nudges and the caps, plus a token for this run only.
func TestRemoteRunnerSendsTheGoLoopConversation(t *testing.T) {
	engine := fakeEngine{reply: `{"kind":"text","text":"Films or series?"}`}
	engineSrv := engine.serve(t)
	agent := newTestAgent(nil, &stubCatalog{}, &stubTitles{})
	runner := NewRemoteRunner(agent, NewToolServer(), RemoteConfig{
		EngineURL: engineSrv.URL, ToolsURL: "http://127.0.0.1:1/mcp", Engine: EngineLangGraph,
		Model: "test-model", Temperature: 0.3, MaxTokens: 800, Deadline: time.Second,
	})
	turns := make([]Turn, 0, historyTurns+2)
	for i := range historyTurns + 2 {
		turns = append(turns, Turn{Role: "user", Content: strings.Repeat("x", i+1)})
	}

	runner.Run(context.Background(), Request{UserID: "user-1", Turns: turns}, func(Event) {})

	want := agent.conversation(turns, "")
	got := engine.received.Messages
	if len(got) != len(want) || got[0].Role != llm.RoleSystem || got[0].Content != want[0].Content {
		t.Fatalf("engine messages differ from the Go loop's: %d vs %d", len(got), len(want))
	}
	if engine.received.Nudges.Finish != finishNudge || engine.received.Limits.MaxToolCallsPerRun != maxToolCallsPerRun {
		t.Fatalf("nudges or limits missing: %+v", engine.received)
	}
	if len(engine.received.Tools.Token) < 40 || engine.received.Model.Temperature != 0.3 || engine.received.DeadlineMS != 1000 {
		t.Fatalf("tools, model or deadline missing: %+v", engine.received)
	}
}

func TestRemoteRunnerSkipsTheEngineWhenTheModelIsOff(t *testing.T) {
	engine := fakeEngine{reply: `{"kind":"text","text":"unused?"}`}
	engineSrv := engine.serve(t)
	runner := NewRemoteRunner(newTestAgent(nil, &stubCatalog{hits: []db.SearchHit{hit(oldboy, 0.9)}}, &stubTitles{}), NewToolServer(), RemoteConfig{
		EngineURL: engineSrv.URL, Engine: EngineLangGraph, Model: "test-model", Deadline: time.Second,
	})

	out := runner.Run(context.Background(), Request{UserID: "user-1", Turns: []Turn{{Role: "user", Content: "heist"}}, ModelDisabled: true}, func(Event) {})

	if out.Status != StatusFallback || out.Message != noticeBudget || engine.received.Messages != nil {
		t.Fatalf("budget-off run reached the engine: %+v", out)
	}
}

// The engine starts from the same preference snapshot as the Go loop.
func TestRemoteRunnerSendsThePreferenceSnapshot(t *testing.T) {
	engine := fakeEngine{reply: `{"kind":"text","text":"Films or series?"}`}
	engineSrv := engine.serve(t)
	store := &stubPreferences{facets: []db.PreferenceFacet{saved(facetGenre, "horror", polarityAvoid, strengthStrong)}}
	agent := newTestAgent(nil, &stubCatalog{}, &stubTitles{}).WithPreferences(store)
	runner := NewRemoteRunner(agent, NewToolServer(), RemoteConfig{
		EngineURL: engineSrv.URL, ToolsURL: "http://127.0.0.1:1/mcp", Engine: EngineLangGraph,
		Model: "test-model", Deadline: time.Second,
	})

	runner.Run(context.Background(), Request{UserID: "user-1", Turns: []Turn{{Role: "user", Content: "something tense"}}}, func(Event) {})

	if got := engine.received.Messages[0].Content; !strings.Contains(got, "- avoid horror (strong, saved)") {
		t.Fatalf("engine instructions lack the snapshot:\n%s", got)
	}
}
