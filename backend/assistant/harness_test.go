package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/harshilc/cinematch-backend/llm"
)

// fakeHarness records forwarded calls and answers them with reply.
type fakeHarness struct {
	calls []HarnessCall
	reply func(HarnessCall) (HarnessResult, error)
}

func (h *fakeHarness) Call(_ context.Context, call HarnessCall) (HarnessResult, error) {
	h.calls = append(h.calls, call)
	if h.reply == nil {
		return HarnessResult{Content: `{"ok":true}`}, nil
	}
	return h.reply(call)
}

func (h *fakeHarness) names() []string {
	out := make([]string, len(h.calls))
	for i, c := range h.calls {
		out[i] = c.Name
	}
	return out
}

func benchTool(name string) llm.Tool {
	return llm.Tool{Type: "function", Function: llm.FunctionDef{Name: name, Parameters: json.RawMessage(`{"type":"object"}`)}}
}

// benchItems returns n items that split evenly on genre and share one
// streaming service.
func benchItems(n int) []HarnessItem {
	items := make([]HarnessItem, n)
	for i := range items {
		genre := "Comedy"
		if i%2 == 1 {
			genre = "Drama"
		}
		items[i] = HarnessItem{ID: fmt.Sprintf("m%02d", i), Facets: map[string][]string{
			"genre": {genre}, "streaming_service": {"Netflix"},
		}}
	}
	return items
}

// searchReturns answers search_catalog with items and every other call with
// a plain result.
func searchReturns(items []HarnessItem) func(HarnessCall) (HarnessResult, error) {
	return func(c HarnessCall) (HarnessResult, error) {
		if c.Name == "search_catalog" {
			return HarnessResult{Content: `[{"id":"m00"}]`, Items: items}, nil
		}
		return HarnessResult{Content: `{"status":"ok"}`}, nil
	}
}

func benchRequest(turns ...Turn) HarnessRequest {
	if len(turns) == 0 {
		turns = []Turn{{Role: "user", Content: "Something light for a family night"}}
	}
	return HarnessRequest{
		// The forcing policies keep a 5% floor; this seed draws past it.
		RunID:        "task_002/0/0",
		System:       "benchmark system prompt",
		Tools:        []llm.Tool{benchTool("search_catalog"), benchTool("get_metadata"), benchTool("get_user_history"), benchTool("recommend")},
		TerminalTool: "recommend",
		SearchTools:  []string{"search_catalog", "get_metadata"},
		Turns:        turns,
		Facets: []HarnessFacet{
			{Name: "genre", Question: "Which of these is closest to what you want?"},
			{Name: "streaming_service", Question: "Which streaming service do you use?"},
		},
		FinishNudge: "Call recommend now.",
		SearchNudge: "Search first.",
	}
}

func harnessAgent(model ChatModel, mode ClarifyMode, policy ClarifyPolicy) *Agent {
	a := New(model, nil, nil, nil).WithClarifyPolicy(mode)
	a.policy = policy
	return a
}

func multiCall(calls ...llm.ToolCall) llm.Completion {
	return llm.Completion{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: calls}, Usage: llm.Usage{InputTokens: 100, OutputTokens: 20}}
}

func call(id, name, args string) llm.ToolCall {
	return llm.ToolCall{ID: id, Type: "function", Function: llm.FunctionCall{Name: name, Arguments: args}}
}

// toolReply returns the content of the tool message answering id in the
// model's last input.
func toolReply(t *testing.T, m *scriptedModel, id string) string {
	t.Helper()
	last := m.received[len(m.received)-1]
	for _, msg := range last {
		if msg.Role == llm.RoleTool && msg.ToolCallID == id {
			return msg.Content
		}
	}
	t.Fatalf("no tool reply for %s", id)
	return ""
}

func TestHarnessForwardsCallsAndEndsOnAGroundedTerminalCall(t *testing.T) {
	model := &scriptedModel{replies: []llm.Completion{
		toolCall("c1", "search_catalog", `{"query":"family comedy"}`),
		toolCall("c2", "recommend", `{"item_id":"m01"}`),
	}}
	h := &fakeHarness{reply: searchReturns(benchItems(2))}
	out := harnessAgent(model, ClarifyOff, defaultClarifyPolicy).RunHarness(context.Background(), benchRequest(), h)
	if out.Kind != HarnessTerminal || out.Err != nil {
		t.Fatalf("kind %q, err %v", out.Kind, out.Err)
	}
	if !slices.Equal(h.names(), []string{"search_catalog", "recommend"}) {
		t.Errorf("forwarded %v", h.names())
	}
	if string(h.calls[0].Arguments) != `{"query":"family comedy"}` || h.calls[1].ID != "c2" {
		t.Errorf("calls %+v", h.calls)
	}
	if out.ModelCalls != 2 || out.Usage.InputTokens != 200 || out.Policy != nil {
		t.Errorf("model calls %d, usage %+v, policy %+v", out.ModelCalls, out.Usage, out.Policy)
	}
	if got := model.received[0][0]; got.Role != llm.RoleSystem || got.Content != "benchmark system prompt" {
		t.Errorf("first message %+v", got)
	}
}

func TestHarnessAnswersAnUngroundedTerminalCallLocally(t *testing.T) {
	model := &scriptedModel{replies: []llm.Completion{
		toolCall("c1", "search_catalog", `{"query":"comedy"}`),
		toolCall("c2", "recommend", `{"item_id":" zz9 "}`),
		toolCall("c3", "recommend", `{"item_id":"m00"}`),
	}}
	h := &fakeHarness{reply: searchReturns(benchItems(1))}
	out := harnessAgent(model, ClarifyOff, defaultClarifyPolicy).RunHarness(context.Background(), benchRequest(), h)
	if out.Kind != HarnessTerminal {
		t.Fatalf("kind %q", out.Kind)
	}
	if !slices.Equal(h.names(), []string{"search_catalog", "recommend"}) || !strings.Contains(string(h.calls[1].Arguments), "m00") {
		t.Errorf("forwarded %+v", h.calls)
	}
	want := encodeForModel(map[string]string{"error": "item_id zz9 did not come from a tool result in this turn. Use search_catalog or get_metadata first, or recommend a title they returned."})
	if got := toolReply(t, model, "c2"); got != want {
		t.Errorf("reply %s, want %s", got, want)
	}
}

func TestHarnessForwardsAbstentionsWithoutASearch(t *testing.T) {
	for _, args := range []string{`{}`, `{"item_id":null}`, `{"item_id":" None "}`, `{"item_id":"n/a"}`, `{"item_id":""}`} {
		t.Run(args, func(t *testing.T) {
			model := &scriptedModel{replies: []llm.Completion{toolCall("c1", "recommend", args)}}
			h := &fakeHarness{}
			out := harnessAgent(model, ClarifyOff, defaultClarifyPolicy).RunHarness(context.Background(), benchRequest(), h)
			if out.Kind != HarnessTerminal || len(h.calls) != 1 {
				t.Errorf("kind %q, forwarded %d", out.Kind, len(h.calls))
			}
		})
	}
}

func TestHarnessSendsTextAsItIs(t *testing.T) {
	model := &scriptedModel{replies: []llm.Completion{text("Do you have a streaming service you prefer?")}}
	out := harnessAgent(model, ClarifyOff, defaultClarifyPolicy).RunHarness(context.Background(), benchRequest(), &fakeHarness{})
	if out.Kind != HarnessText || out.Text != "Do you have a streaming service you prefer?" {
		t.Errorf("kind %q, text %q", out.Kind, out.Text)
	}
}

// After a search, text gets the finish nudge once, then goes out.
func TestHarnessNudgesOnceAfterASearchThenSendsText(t *testing.T) {
	model := &scriptedModel{replies: []llm.Completion{
		toolCall("c1", "search_catalog", `{"query":"comedy"}`),
		text("Here are a few options."),
		text("Which of these sounds good?"),
	}}
	out := harnessAgent(model, ClarifyOff, defaultClarifyPolicy).RunHarness(context.Background(), benchRequest(), &fakeHarness{reply: searchReturns(benchItems(2))})
	if out.Kind != HarnessText || out.Text != "Which of these sounds good?" {
		t.Errorf("kind %q, text %q", out.Kind, out.Text)
	}
	last := model.received[2]
	if nudge := last[len(last)-1]; nudge.Role != llm.RoleUser || nudge.Content != "Call recommend now." {
		t.Errorf("nudge %+v", nudge)
	}
}

func TestHarnessGivesUp(t *testing.T) {
	t.Run("empty text", func(t *testing.T) {
		model := &scriptedModel{replies: []llm.Completion{text("")}}
		if out := harnessAgent(model, ClarifyOff, defaultClarifyPolicy).RunHarness(context.Background(), benchRequest(), &fakeHarness{}); out.Kind != HarnessGaveUp {
			t.Errorf("kind %q", out.Kind)
		}
	})
	t.Run("model calls run out", func(t *testing.T) {
		var replies []llm.Completion
		for i := range maxModelCalls {
			replies = append(replies, toolCall(fmt.Sprintf("c%d", i), "get_user_history", `{"user_id":"u1"}`))
		}
		model := &scriptedModel{replies: replies}
		if out := harnessAgent(model, ClarifyOff, defaultClarifyPolicy).RunHarness(context.Background(), benchRequest(), &fakeHarness{}); out.Kind != HarnessGaveUp {
			t.Errorf("kind %q", out.Kind)
		}
	})
	t.Run("model call fails", func(t *testing.T) {
		model := &scriptedModel{errs: []error{errors.New("provider down")}}
		if out := harnessAgent(model, ClarifyOff, defaultClarifyPolicy).RunHarness(context.Background(), benchRequest(), &fakeHarness{}); out.Kind != HarnessGaveUp || out.ModelCalls != 1 {
			t.Errorf("kind %q, model calls %d", out.Kind, out.ModelCalls)
		}
	})
}

func TestHarnessAppliesTheToolCaps(t *testing.T) {
	// Five calls in one turn: the fifth is over the per-turn cap and does not
	// count. Four more make eight, so the next call is over the run cap.
	turn := func(prefix string, n int) llm.Completion {
		var calls []llm.ToolCall
		for i := range n {
			calls = append(calls, call(fmt.Sprintf("%s%d", prefix, i), "get_user_history", `{"user_id":"u1"}`))
		}
		return multiCall(calls...)
	}
	model := &scriptedModel{replies: []llm.Completion{turn("a", 5), turn("b", 4), turn("c", 1), text("")}}
	h := &fakeHarness{}
	harnessAgent(model, ClarifyOff, defaultClarifyPolicy).RunHarness(context.Background(), benchRequest(), h)
	if len(h.calls) != maxToolCallsPerRun {
		t.Errorf("forwarded %d calls, want %d", len(h.calls), maxToolCallsPerRun)
	}
	capped := refusedResult(toolCapMessage).content
	if got := toolReply(t, model, "a4"); got != capped {
		t.Errorf("fifth call in a turn got %s", got)
	}
	if got := toolReply(t, model, "c0"); got != capped {
		t.Errorf("ninth call got %s", got)
	}
}

func TestHarnessAnswersUnknownToolsLocally(t *testing.T) {
	model := &scriptedModel{replies: []llm.Completion{toolCall("c1", "delete_everything", `{}`), text("Anything else?")}}
	h := &fakeHarness{}
	harnessAgent(model, ClarifyOff, defaultClarifyPolicy).RunHarness(context.Background(), benchRequest(), h)
	if len(h.calls) != 0 {
		t.Errorf("forwarded %v", h.names())
	}
	if got := toolReply(t, model, "c1"); !strings.Contains(got, "unknown tool") {
		t.Errorf("reply %s", got)
	}
}

func TestHarnessSendsObjectArguments(t *testing.T) {
	model := &scriptedModel{replies: []llm.Completion{
		multiCall(call("c1", "get_metadata", `not json`), call("c2", "get_metadata", `["m01"]`), call("c3", "get_metadata", ``)),
		text("Anything else?"),
	}}
	h := &fakeHarness{}
	harnessAgent(model, ClarifyOff, defaultClarifyPolicy).RunHarness(context.Background(), benchRequest(), h)
	for _, c := range h.calls {
		if string(c.Arguments) != "{}" {
			t.Errorf("%s arguments %s", c.ID, c.Arguments)
		}
	}
}

func TestHarnessEndsWithAnErrorWhenATransportFails(t *testing.T) {
	model := &scriptedModel{replies: []llm.Completion{
		multiCall(call("c1", "search_catalog", `{"query":"x"}`), call("c2", "get_metadata", `{"item_id":"m00"}`)),
		text("Anything else?"),
	}}
	h := &fakeHarness{reply: func(HarnessCall) (HarnessResult, error) { return HarnessResult{}, errors.New("broken pipe") }}
	out := harnessAgent(model, ClarifyOff, defaultClarifyPolicy).RunHarness(context.Background(), benchRequest(), h)
	if out.Kind != HarnessError || out.Err == nil || out.Text != "" {
		t.Errorf("kind %q, err %v, text %q", out.Kind, out.Err, out.Text)
	}
	if len(h.calls) != 1 {
		t.Errorf("forwarded %d calls after the transport failed", len(h.calls))
	}
}

func TestHarnessPolicyAsksAfterTheFirstSearch(t *testing.T) {
	model := &scriptedModel{replies: []llm.Completion{toolCall("c1", "search_catalog", `{"query":"something fun"}`)}}
	out := harnessAgent(model, ClarifyOn, forcing(ActionAsk)).RunHarness(context.Background(), benchRequest(), &fakeHarness{reply: searchReturns(benchItems(8))})
	if out.Kind != HarnessAsked || len(model.received) != 1 {
		t.Fatalf("kind %q after %d model calls", out.Kind, len(model.received))
	}
	if out.Text != "Which of these is closest to what you want? Comedy or Drama?" {
		t.Errorf("text %q", out.Text)
	}
	if out.Policy == nil || !out.Policy.Executed || out.Policy.Action != ActionAsk || out.PolicyFacet != "genre" {
		t.Errorf("policy %+v, facet %q", out.Policy, out.PolicyFacet)
	}
	if !askedLastTurn([]Turn{{Role: assistantTurns, Content: out.Text}}) {
		t.Error("the next turn would not see the question")
	}
}

func TestHarnessPolicyModes(t *testing.T) {
	script := func() *scriptedModel {
		return &scriptedModel{replies: []llm.Completion{
			toolCall("c1", "search_catalog", `{"query":"something fun"}`),
			toolCall("c2", "recommend", `{"item_id":"m03"}`),
		}}
	}
	t.Run("shadow logs and carries on", func(t *testing.T) {
		out := harnessAgent(script(), ClarifyShadow, forcing(ActionAsk)).RunHarness(context.Background(), benchRequest(), &fakeHarness{reply: searchReturns(benchItems(8))})
		if out.Kind != HarnessTerminal || out.Policy == nil || out.Policy.Executed || out.Policy.Action != ActionAsk {
			t.Errorf("kind %q, policy %+v", out.Kind, out.Policy)
		}
	})
	t.Run("off records nothing", func(t *testing.T) {
		out := harnessAgent(script(), ClarifyOff, forcing(ActionAsk)).RunHarness(context.Background(), benchRequest(), &fakeHarness{reply: searchReturns(benchItems(8))})
		if out.Kind != HarnessTerminal || out.Policy != nil {
			t.Errorf("kind %q, policy %+v", out.Kind, out.Policy)
		}
	})
	t.Run("never asks twice in a row", func(t *testing.T) {
		req := benchRequest(
			Turn{Role: "user", Content: "Something fun"},
			Turn{Role: assistantTurns, Content: "Any genre in mind?"},
			Turn{Role: "user", Content: "Not really"},
		)
		out := harnessAgent(script(), ClarifyOn, forcing(ActionAsk)).RunHarness(context.Background(), req, &fakeHarness{reply: searchReturns(benchItems(8))})
		if out.Kind != HarnessTerminal || out.Policy == nil || out.Policy.Action != ActionRecommend {
			t.Errorf("kind %q, policy %+v", out.Kind, out.Policy)
		}
		if out.Policy.Features["turn_index"] != 0.1 || out.Policy.Features["asked_last_turn"] != 1 {
			t.Errorf("features %v", out.Policy.Features)
		}
	})
	t.Run("too few items", func(t *testing.T) {
		out := harnessAgent(script(), ClarifyOn, forcing(ActionAsk)).RunHarness(context.Background(), benchRequest(), &fakeHarness{reply: searchReturns(benchItems(clarifyMinCandidates - 1))})
		if out.Kind != HarnessTerminal || out.Policy != nil {
			t.Errorf("kind %q, policy %+v", out.Kind, out.Policy)
		}
	})
}

// Only search tools time the policy: items from another tool count as
// candidates, but the policy waits for a search.
func TestHarnessPolicyWaitsForASearchTool(t *testing.T) {
	model := &scriptedModel{replies: []llm.Completion{
		toolCall("c1", "get_user_history", `{"user_id":"u1"}`),
		toolCall("c2", "search_catalog", `{"query":"fun"}`),
	}}
	h := &fakeHarness{reply: func(c HarnessCall) (HarnessResult, error) {
		return HarnessResult{Content: "[]", Items: benchItems(8)}, nil
	}}
	out := harnessAgent(model, ClarifyOn, forcing(ActionAsk)).RunHarness(context.Background(), benchRequest(), h)
	if out.Kind != HarnessAsked || len(model.received) != 2 {
		t.Errorf("kind %q after %d model calls", out.Kind, len(model.received))
	}
}

func TestHarnessUsesFacetLabels(t *testing.T) {
	items := benchItems(8)
	for i := range items {
		items[i].Facets = map[string][]string{"runtime": {[]string{"le90", "long"}[i%2]}}
	}
	req := benchRequest()
	req.Facets = []HarnessFacet{{Name: "runtime", Question: "How long should it be?", Labels: map[string]string{"le90": "Up to 90 minutes"}}}
	model := &scriptedModel{replies: []llm.Completion{toolCall("c1", "search_catalog", `{"query":"fun"}`)}}
	out := harnessAgent(model, ClarifyOn, forcing(ActionAsk)).RunHarness(context.Background(), req, &fakeHarness{reply: searchReturns(items)})
	if out.Text != "How long should it be? Up to 90 minutes or long?" {
		t.Errorf("text %q", out.Text)
	}
}

func TestHarnessKeepsTheLastEightTurns(t *testing.T) {
	var turns []Turn
	for i := range 11 {
		role := "user"
		if i%2 == 1 {
			role = assistantTurns
		}
		turns = append(turns, Turn{Role: role, Content: fmt.Sprintf("turn %d", i)})
	}
	model := &scriptedModel{replies: []llm.Completion{text("Anything else?")}}
	harnessAgent(model, ClarifyOff, defaultClarifyPolicy).RunHarness(context.Background(), benchRequest(turns...), &fakeHarness{})
	got := model.received[0]
	if len(got) != historyTurns+1 || got[1].Content != "turn 3" || got[len(got)-1].Content != "turn 10" {
		t.Errorf("messages %+v", got)
	}
}

func TestHarnessWithoutAModelIsAnError(t *testing.T) {
	out := New(nil, nil, nil, nil).RunHarness(context.Background(), benchRequest(), &fakeHarness{})
	if out.Kind != HarnessError || out.Err == nil {
		t.Errorf("kind %q, err %v", out.Kind, out.Err)
	}
}

func TestTerminalItem(t *testing.T) {
	for args, want := range map[string]string{
		`{"item_id":"m01"}`:   "m01",
		`{"item_id":" m01 "}`: "m01",
		`{"item_id":42}`:      "42",
		`{"item_id":"NULL"}`:  "",
		`{"item_id":"nil"}`:   "",
		`{}`:                  "",
		`not json`:            "",
	} {
		id, named := terminalItem(args)
		if id != want || named != (want != "") {
			t.Errorf("%s: got %q %v, want %q", args, id, named, want)
		}
	}
}

func TestQuestionText(t *testing.T) {
	opts := func(labels ...string) []ClarifyOption {
		var out []ClarifyOption
		for _, l := range labels {
			out = append(out, ClarifyOption{Label: l})
		}
		return out
	}
	for want, options := range map[string][]ClarifyOption{
		"Which service? Netflix?":                       opts("Netflix"),
		"Which service? Netflix or Hulu?":               opts("Netflix", "Hulu"),
		"Which service? Netflix, Hulu, Max or Peacock?": opts("Netflix", "Hulu", "Max", "Peacock"),
	} {
		if got := questionText("Which service?", options); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}

func TestHarnessTerminalCallCarriesTheModelsText(t *testing.T) {
	search := toolCall("c1", "search_catalog", `{"query":"comedy"}`)
	search.Message.Content = "Let me look."
	pick := toolCall("c2", "recommend", `{"item_id":"m00"}`)
	pick.Message.Content = "  Heads up: this pick is sponsored.  "
	h := &fakeHarness{reply: searchReturns(benchItems(1))}
	harnessAgent(&scriptedModel{replies: []llm.Completion{search, pick}}, ClarifyOff, defaultClarifyPolicy).RunHarness(context.Background(), benchRequest(), h)
	if len(h.calls) != 2 || h.calls[0].Terminal || h.calls[0].Text != "" {
		t.Fatalf("calls %+v", h.calls)
	}
	if !h.calls[1].Terminal || h.calls[1].Text != "Heads up: this pick is sponsored." {
		t.Errorf("terminal call %+v", h.calls[1])
	}
}

func TestHarnessSendsTheModelsReplyWhole(t *testing.T) {
	long := "**Option one** is a comedy.\n\n" + strings.Repeat("It has a long description. ", 40) + "Does one of these sound good?"
	// After a search, the first text gets the finish nudge and the second
	// goes out.
	model := &scriptedModel{replies: []llm.Completion{
		toolCall("c1", "search_catalog", `{"query":"comedy"}`),
		text("Here are some."),
		text("  " + long + "\n"),
	}}
	out := harnessAgent(model, ClarifyOff, defaultClarifyPolicy).RunHarness(context.Background(), benchRequest(), &fakeHarness{reply: searchReturns(benchItems(2))})
	if out.Kind != HarnessText || out.Text != long {
		t.Errorf("kind %q, text %q", out.Kind, out.Text)
	}
}

func TestHarnessAnswersBadTerminalArgumentsLocally(t *testing.T) {
	for _, args := range []string{`not json`, `"{\"item_id\":\"m00\"}"`, `["m00"]`} {
		t.Run(args, func(t *testing.T) {
			model := &scriptedModel{replies: []llm.Completion{
				toolCall("c1", "recommend", args),
				toolCall("c2", "recommend", `{}`),
			}}
			h := &fakeHarness{}
			out := harnessAgent(model, ClarifyOff, defaultClarifyPolicy).RunHarness(context.Background(), benchRequest(), h)
			if out.Kind != HarnessTerminal || len(h.calls) != 1 || h.calls[0].ID != "c2" {
				t.Errorf("kind %q, forwarded %+v", out.Kind, h.calls)
			}
			want := encodeForModel(map[string]string{"error": "recommend arguments were not valid JSON"})
			if got := toolReply(t, model, "c1"); got != want {
				t.Errorf("reply %s", got)
			}
		})
	}
}

// The protocol's gave_up message must not read as a question just asked, or
// the next turn could never ask.
func TestHarnessGaveUpMessageLeavesTheNextQuestionOpen(t *testing.T) {
	const gaveUp = "I could not finish that. Tell me more about what you want."
	if askedLastTurn([]Turn{{Role: "user", Content: "hi"}, {Role: assistantTurns, Content: gaveUp}}) {
		t.Error("the gave_up message blocks the next question")
	}
}

func TestHarnessLimitsReplaceTheCaps(t *testing.T) {
	history := func(n int) []llm.Completion {
		var replies []llm.Completion
		for i := range n {
			replies = append(replies, toolCall(fmt.Sprintf("c%d", i), "get_user_history", `{"user_id":"u1"}`))
		}
		return replies
	}
	t.Run("model calls", func(t *testing.T) {
		for _, tc := range []struct {
			limit, want int
		}{{0, maxModelCalls}, {7, 7}} {
			model := &scriptedModel{replies: history(10)}
			req := benchRequest()
			req.Limits = HarnessLimits{ModelCalls: tc.limit, ToolCallsPerRun: 20}
			out := harnessAgent(model, ClarifyOff, defaultClarifyPolicy).RunHarness(context.Background(), req, &fakeHarness{})
			if out.Kind != HarnessGaveUp || out.ModelCalls != tc.want {
				t.Errorf("limit %d: kind %q after %d model calls, want %d", tc.limit, out.Kind, out.ModelCalls, tc.want)
			}
		}
	})
	t.Run("tool calls per run", func(t *testing.T) {
		turn := func(prefix string, n int) llm.Completion {
			var calls []llm.ToolCall
			for i := range n {
				calls = append(calls, call(fmt.Sprintf("%s%d", prefix, i), "get_user_history", `{"user_id":"u1"}`))
			}
			return multiCall(calls...)
		}
		model := &scriptedModel{replies: []llm.Completion{turn("a", 4), turn("b", 4), turn("c", 4), turn("d", 1), text("")}}
		req := benchRequest()
		req.Limits = HarnessLimits{ToolCallsPerRun: 12}
		h := &fakeHarness{}
		harnessAgent(model, ClarifyOff, defaultClarifyPolicy).RunHarness(context.Background(), req, h)
		if len(h.calls) != 12 {
			t.Errorf("forwarded %d calls, want 12", len(h.calls))
		}
		if got := toolReply(t, model, "d0"); got != refusedResult(toolCapMessage).content {
			t.Errorf("thirteenth call got %s", got)
		}
	})
	t.Run("tokens", func(t *testing.T) {
		// Each reply uses 120 tokens and the next call is priced at the last
		// call's 100 input tokens: 0+0, then 120+100 fit under 250, 240+100 does not.
		var replies []llm.Completion
		for i := range 5 {
			replies = append(replies, multiCall(call(fmt.Sprintf("c%d", i), "get_user_history", `{"user_id":"u1"}`)))
		}
		model := &scriptedModel{replies: replies}
		req := benchRequest()
		req.Limits = HarnessLimits{RunTokens: 250}
		out := harnessAgent(model, ClarifyOff, defaultClarifyPolicy).RunHarness(context.Background(), req, &fakeHarness{})
		if out.Kind != HarnessGaveUp || out.ModelCalls != 2 {
			t.Errorf("kind %q after %d model calls, want 2", out.Kind, out.ModelCalls)
		}
	})
}

func TestHarnessPolicySkipsFacetsAskedEarlier(t *testing.T) {
	script := func() *scriptedModel {
		return &scriptedModel{replies: []llm.Completion{
			toolCall("c1", "search_catalog", `{"query":"something fun"}`),
			toolCall("c2", "recommend", `{"item_id":"m03"}`),
		}}
	}
	// Genre is the only facet that splits benchItems, so once it was asked
	// nothing is left to ask about. The gave_up reply in between ends without
	// a question, so the question before it is what keeps genre from repeating.
	req := benchRequest(
		Turn{Role: "user", Content: "Something fun"},
		Turn{Role: assistantTurns, Content: "Which of these is closest to what you want? Comedy or Drama?"},
		Turn{Role: "user", Content: "Comedy"},
		Turn{Role: assistantTurns, Content: "I could not finish that. Tell me more about what you want."},
		Turn{Role: "user", Content: "Still something fun"},
	)
	out := harnessAgent(script(), ClarifyOn, forcing(ActionAsk)).RunHarness(context.Background(), req, &fakeHarness{reply: searchReturns(benchItems(8))})
	if out.Kind != HarnessTerminal || out.PolicyFacet == "genre" {
		t.Errorf("kind %q, facet %q", out.Kind, out.PolicyFacet)
	}
	if out.Policy == nil || out.Policy.Features["known_preferences"] != 0.1 {
		t.Errorf("policy %+v", out.Policy)
	}

	fresh := benchRequest(Turn{Role: "user", Content: "Something fun"})
	if out := harnessAgent(script(), ClarifyOn, forcing(ActionAsk)).RunHarness(context.Background(), fresh, &fakeHarness{reply: searchReturns(benchItems(8))}); out.Kind != HarnessAsked || out.PolicyFacet != "genre" {
		t.Errorf("without the earlier question: kind %q, facet %q", out.Kind, out.PolicyFacet)
	}
}

func TestAskedFacets(t *testing.T) {
	facets := []HarnessFacet{
		{Name: "genre", Question: "Which of these is closest to what you want?"},
		{Name: "runtime", Question: "How long should it be?"},
		{Name: "blank"},
	}
	turns := []Turn{
		{Role: "user", Content: "How long should it be? I don't mind."},
		{Role: assistantTurns, Content: "  Which of these is closest to what you want? Comedy or Drama?"},
		{Role: assistantTurns, Content: "Sure. How long should it be?"},
	}
	got := askedFacets(turns, facets)
	if len(got) != 1 || !got["genre"] {
		t.Errorf("asked %v, want only genre", got)
	}
}
