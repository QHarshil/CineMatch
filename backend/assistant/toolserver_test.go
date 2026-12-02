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
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// bearerTransport adds a run token to every request, as the engine does.
type bearerTransport struct{ token string }

func (b bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(r)
}

// connectEngine opens an MCP session the way the Python engine does.
func connectEngine(t *testing.T, url, token string) (*mcp.ClientSession, error) {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-engine", Version: "1"}, nil)
	transport := &mcp.StreamableClientTransport{
		Endpoint:             url,
		HTTPClient:           &http.Client{Transport: bearerTransport{token}},
		MaxRetries:           -1,
		DisableStandaloneSSE: true,
	}
	session, err := client.Connect(context.Background(), transport, nil)
	if err == nil {
		t.Cleanup(func() { session.Close() })
	}
	return session, err
}

func toolText(t *testing.T, result *mcp.CallToolResult) string {
	t.Helper()
	if len(result.Content) != 1 {
		t.Fatalf("content blocks = %d, want 1", len(result.Content))
	}
	text, ok := result.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("content is %T, want text", result.Content[0])
	}
	return text.Text
}

func newToolServerHarness(t *testing.T, catalog *stubCatalog) (*ToolServer, *Agent, string) {
	t.Helper()
	tools := NewToolServer()
	srv := httptest.NewServer(tools.Handler())
	t.Cleanup(srv.Close)
	return tools, newTestAgent(&scriptedModel{}, catalog, &stubTitles{liked: []db.Movie{mother}}), srv.URL
}

func TestToolServerOffersTheGoLoopTools(t *testing.T) {
	tools, agent, url := newToolServerHarness(t, &stubCatalog{})
	run := agent.newRun(Request{UserID: "user-1"}, func(Event) {})
	token, release := tools.register(context.Background(), run, time.Minute)
	defer release()

	session, err := connectEngine(t, url, token)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	listed, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	var got, want []string
	for _, tool := range listed.Tools {
		got = append(got, tool.Name)
	}
	for _, def := range toolDefinitions {
		want = append(want, def.Function.Name)
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("tools = %v, want %v", got, want)
	}
}

// A call through MCP runs on the token's run: it records a step, streams the
// Go-assigned trace events, and grounds titles that present_picks can use.
func TestToolServerRunsCallsOnTheTokensRun(t *testing.T) {
	tools, agent, url := newToolServerHarness(t, &stubCatalog{hits: []db.SearchHit{hit(oldboy, 0.9), hit(iSawTheDevil, 0.8)}})
	events, emit := collect()
	run := agent.newRun(Request{UserID: "user-1"}, emit)
	token, release := tools.register(context.Background(), run, time.Minute)
	defer release()
	session, err := connectEngine(t, url, token)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}

	// A quoted limit still parses, since the raw schema is passed through.
	searched, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: toolSearchCatalog, Arguments: map[string]any{"query": "korean revenge", "limit": "2"},
	})
	if err != nil || searched.IsError {
		t.Fatalf("search_catalog: err %v, result %+v", err, searched)
	}
	if body := toolText(t, searched); !strings.Contains(body, `"ref":"t1"`) {
		t.Fatalf("search result has no refs: %s", body)
	}

	ungrounded, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: toolPresentPicks, Arguments: map[string]any{"message": "x", "picks": []map[string]string{{"ref": "t9", "reason": "made up"}}},
	})
	if err != nil || !ungrounded.IsError {
		t.Fatalf("ungrounded present_picks accepted: err %v, result %+v", err, ungrounded)
	}
	presented, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: toolPresentPicks, Arguments: map[string]any{"message": "Two picks.", "picks": []map[string]string{{"ref": "t1", "reason": "Revenge thriller."}}},
	})
	if err != nil || presented.IsError {
		t.Fatalf("present_picks: err %v, result %+v", err, presented)
	}

	out := run.outcome()
	if out.Status != StatusPicks || len(out.Picks) != 1 || out.Picks[0].Movie.ID != oldboy.ID {
		t.Fatalf("outcome = %+v, want one grounded pick", out)
	}
	if len(out.Steps) != 1 || out.Steps[0].Tool != toolSearchCatalog || out.UngroundedDropped != 1 {
		t.Fatalf("steps %+v, ungrounded %d", out.Steps, out.UngroundedDropped)
	}
	wantTypes := []string{EventToolCall, EventToolResult, EventPicks}
	if got := eventTypes(*events); !slices.Equal(got, wantTypes) {
		t.Fatalf("events = %v, want %v", got, wantTypes)
	}
	if call := (*events)[0].Data.(ToolCallData); call.ID != "r1" {
		t.Fatalf("trace call id = %q, want the Go-assigned r1", call.ID)
	}
}

func TestToolServerRejectsTokensOutsideTheirRun(t *testing.T) {
	tools, agent, url := newToolServerHarness(t, &stubCatalog{hits: []db.SearchHit{hit(oldboy, 0.9)}})
	run := agent.newRun(Request{UserID: "user-1"}, func(Event) {})

	if _, err := connectEngine(t, url, "not-a-run-token"); err == nil {
		t.Fatal("unknown token connected")
	}

	expired, releaseExpired := tools.register(context.Background(), run, -time.Second)
	defer releaseExpired()
	if _, err := connectEngine(t, url, expired); err == nil {
		t.Fatal("expired token connected")
	}

	token, release := tools.register(context.Background(), run, time.Minute)
	session, err := connectEngine(t, url, token)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	release()
	if _, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: toolSearchCatalog, Arguments: map[string]any{"query": "heist"},
	}); err == nil {
		t.Fatal("call after release succeeded")
	}
	if steps := len(run.outcome().Steps); steps != 0 {
		t.Fatalf("released token ran %d tools", steps)
	}
}

// The token picks the run. Two runs open at once never see each other's
// titles, so one person's engine cannot present another person's results.
func TestToolServerKeepsRunsApart(t *testing.T) {
	tools, agent, url := newToolServerHarness(t, &stubCatalog{hits: []db.SearchHit{hit(oldboy, 0.9)}})
	first := agent.newRun(Request{UserID: "user-1"}, func(Event) {})
	second := agent.newRun(Request{UserID: "user-2"}, func(Event) {})
	firstToken, releaseFirst := tools.register(context.Background(), first, time.Minute)
	defer releaseFirst()
	secondToken, releaseSecond := tools.register(context.Background(), second, time.Minute)
	defer releaseSecond()

	firstSession, err := connectEngine(t, url, firstToken)
	if err != nil {
		t.Fatalf("connect first: %v", err)
	}
	if _, err := firstSession.CallTool(context.Background(), &mcp.CallToolParams{
		Name: toolSearchCatalog, Arguments: map[string]any{"query": "revenge"},
	}); err != nil {
		t.Fatalf("search: %v", err)
	}
	secondSession, err := connectEngine(t, url, secondToken)
	if err != nil {
		t.Fatalf("connect second: %v", err)
	}
	result, err := secondSession.CallTool(context.Background(), &mcp.CallToolParams{
		Name: toolPresentPicks, Arguments: map[string]any{"message": "x", "picks": []map[string]string{{"ref": "t1", "reason": "y"}}},
	})
	if err != nil || !result.IsError {
		t.Fatalf("second run presented the first run's ref: err %v, result %+v", err, result)
	}
	if got := len(first.outcome().Steps) + len(second.outcome().Steps); got != 1 {
		t.Fatalf("steps across runs = %d, want 1", got)
	}
	var problem map[string]string
	if err := json.Unmarshal([]byte(toolText(t, result)), &problem); err != nil || problem["error"] == "" {
		t.Fatalf("refusal is not an error object: %q", toolText(t, result))
	}
}
