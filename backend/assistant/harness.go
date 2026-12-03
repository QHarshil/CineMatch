package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/harshilc/cinematch-backend/llm"
)

// A harness run drives the same model loop as Agent.Run over a benchmark's
// own tools, for offline evaluation such as τ-Rec (eval/taurec). The harness
// runs every tool call itself, so its trace holds exactly the calls the loop
// made. Grounding still applies: the terminal call must name an item a tool
// returned in this run.

// HarnessTools runs a benchmark's tools.
type HarnessTools interface {
	Call(ctx context.Context, call HarnessCall) (HarnessResult, error)
}

// HarnessCall is one tool call the loop forwards. Arguments is always a JSON
// object. A terminal call also carries the model's own text from the reply
// that made it, which a benchmark may score.
type HarnessCall struct {
	ID        string
	Name      string
	Arguments json.RawMessage
	Terminal  bool
	Text      string
}

// HarnessResult is a forwarded call's result: the text the model sees and the
// catalog items it named, in result order.
type HarnessResult struct {
	Content string
	Items   []HarnessItem
}

// HarnessItem is one catalog item a tool returned, with its values for each
// facet the clarify policy may ask about.
type HarnessItem struct {
	ID     string              `json:"id"`
	Facets map[string][]string `json:"facets"`
}

// HarnessFacet is a facet the clarify policy may ask about. A value with no
// label is shown as it is.
type HarnessFacet struct {
	Name     string            `json:"name"`
	Question string            `json:"question"`
	Labels   map[string]string `json:"labels,omitempty"`
}

// HarnessRequest is one agent turn: the loop's response to the latest user
// message in Turns.
type HarnessRequest struct {
	// RunID seeds the clarify policy's draw.
	RunID        string
	System       string
	Tools        []llm.Tool
	TerminalTool string
	// SearchTools are the calls that count as a search for the clarify
	// policy's timing.
	SearchTools []string
	Turns       []Turn
	Facets      []HarnessFacet
	FinishNudge string
	SearchNudge string
	Limits      HarnessLimits
}

// HarnessLimits replaces CineMatch's caps for one turn; a zero field keeps
// the production value. A benchmark whose tools take one call per item
// needs more calls than CineMatch's catalog tools do.
type HarnessLimits struct {
	ModelCalls      int
	ToolCallsPerRun int
	RunTokens       int
}

func (l HarnessLimits) loop() loopLimits {
	limits := productionLimits
	if l.ModelCalls > 0 {
		limits.modelCalls = l.ModelCalls
	}
	if l.RunTokens > 0 {
		limits.runTokens = l.RunTokens
	}
	return limits
}

func (l HarnessLimits) toolCalls() int {
	if l.ToolCallsPerRun > 0 {
		return l.ToolCallsPerRun
	}
	return maxToolCallsPerRun
}

// Harness outcome kinds.
const (
	HarnessText     = "text"     // the model answered in text
	HarnessAsked    = "asked"    // the clarify policy asked
	HarnessTerminal = "terminal" // the terminal call ran
	HarnessGaveUp   = "gave_up"  // caps ran out or the model call failed
	HarnessError    = "error"    // the turn could not run
)

// HarnessOutcome is how one harness turn ended.
type HarnessOutcome struct {
	Kind       string
	Text       string
	Usage      llm.Usage
	ModelCalls int
	ModelMS    int
	// Policy is the clarify decision when the policy ran, and PolicyFacet
	// the facet it would ask about.
	Policy      *PolicyDecision
	PolicyFacet string
	Err         error
}

// ungroundedTerminalMessage answers a terminal call whose item no tool
// returned in this run. The runner's protocol fixes the wording.
const ungroundedTerminalMessage = "item_id %s did not come from a tool result in this turn. Use search_catalog or get_metadata first, or recommend a title they returned."

// abstainSentinels are the item_id values τ-Rec reads as declining to
// recommend, compared after trimming and lower-casing.
var abstainSentinels = []string{"", "null", "none", "n/a", "nil"}

// RunHarness runs one agent turn over the harness's tools.
func (a *Agent) RunHarness(ctx context.Context, req HarnessRequest, tools HarnessTools) HarnessOutcome {
	if a.model == nil {
		return HarnessOutcome{Kind: HarnessError, Err: errors.New("no chat model configured")}
	}
	// A failed tool transport cancels the run, so the loop's next model
	// call stops it.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	run := &harnessRun{agent: a, req: req, tools: tools, abort: cancel, seen: map[string]bool{}}
	spec := loopSpec{tools: req.Tools, terminal: req.TerminalTool, finishNudge: req.FinishNudge, searchNudge: req.SearchNudge, limits: req.Limits.loop()}
	a.runLoop(ctx, run, spec, messagesFor(req.System, req.Turns))
	return run.result()
}

// harnessRun is one harness turn. The loop calls it from one goroutine, so
// it needs no lock.
type harnessRun struct {
	agent *Agent
	req   HarnessRequest
	tools HarnessTools
	abort context.CancelFunc

	usage      llm.Usage
	modelCalls int
	modelMS    int
	calls      int
	didSearch  bool
	items      []HarnessItem
	seen       map[string]bool
	policy     *PolicyDecision
	facet      string
	// modelText is the latest reply's own text, before cleanText.
	modelText string

	kind string
	text string
	err  error
}

func (s *harnessRun) result() HarnessOutcome {
	out := HarnessOutcome{
		Kind: s.kind, Text: s.text, Usage: s.usage, ModelCalls: s.modelCalls, ModelMS: s.modelMS,
		Policy: s.policy, PolicyFacet: s.facet, Err: s.err,
	}
	if s.err != nil {
		out.Kind, out.Text = HarnessError, ""
	}
	return out
}

func (s *harnessRun) tokensUsed() int { return s.usage.InputTokens + s.usage.OutputTokens }

func (s *harnessRun) recordModelCall(took time.Duration) {
	s.modelCalls++
	s.modelMS += int(took.Milliseconds())
}

func (s *harnessRun) addUsage(u llm.Usage) { s.usage.Add(u) }

func (s *harnessRun) noteModelText(content string) { s.modelText = content }

// emit drops events: a harness turn has no stream to send them to.
func (s *harnessRun) emit(Event) {}

func (s *harnessRun) hasGrounded() bool { return len(s.items) > 0 }

func (s *harnessRun) searched() bool { return s.didSearch }

func (s *harnessRun) finished() bool { return s.kind != "" || s.err != nil }

// execute forwards one call with the caps execute applies to CineMatch
// tools: the run cap first, then unknown names, which never reach the
// harness.
func (s *harnessRun) execute(ctx context.Context, tc llm.ToolCall) toolResult {
	if s.finished() {
		return refusedResult(runFinishedMessage)
	}
	if s.calls >= s.req.Limits.toolCalls() {
		return refusedResult(toolCapMessage)
	}
	s.calls++
	if !s.knownTool(tc.Function.Name) {
		return errorResult("unknown tool; use one of the tools provided")
	}
	result, ok := s.forward(ctx, HarnessCall{ID: tc.ID, Name: tc.Function.Name, Arguments: objectArguments(tc.Function.Arguments)})
	if !ok {
		return refusedResult(runFinishedMessage)
	}
	for _, item := range result.Items {
		if item.ID != "" && !s.seen[item.ID] {
			s.seen[item.ID] = true
			s.items = append(s.items, item)
		}
	}
	if slices.Contains(s.req.SearchTools, tc.Function.Name) {
		s.didSearch = true
	}
	return toolResult{content: result.Content, count: len(result.Items)}
}

func (s *harnessRun) knownTool(name string) bool {
	return name != s.req.TerminalTool && slices.ContainsFunc(s.req.Tools, func(t llm.Tool) bool { return t.Function.Name == name })
}

// forward sends one call to the harness. A transport error ends the turn.
func (s *harnessRun) forward(ctx context.Context, call HarnessCall) (HarnessResult, bool) {
	result, err := s.tools.Call(ctx, call)
	if err != nil {
		s.err = fmt.Errorf("tool %s: %w", call.Name, err)
		s.abort()
		return HarnessResult{}, false
	}
	return result, true
}

// argumentObject reports whether raw is a JSON object. Empty arguments are
// the model calling with none, which is {}.
func argumentObject(raw string) bool {
	if strings.TrimSpace(raw) == "" {
		return true
	}
	var fields map[string]json.RawMessage
	return json.Unmarshal([]byte(raw), &fields) == nil && fields != nil
}

// objectArguments returns the call's arguments when they are a JSON object,
// and {} otherwise, since the harness takes keyword arguments.
func objectArguments(raw string) json.RawMessage {
	if strings.TrimSpace(raw) == "" || !argumentObject(raw) {
		return json.RawMessage("{}")
	}
	return json.RawMessage(raw)
}

// presentPicks checks the terminal call before forwarding it. Arguments that
// are not an object get an error, as present_picks' do. An abstention always
// goes through; an item must be one a tool returned in this run.
func (s *harnessRun) presentPicks(ctx context.Context, tc llm.ToolCall, _ bool) (bool, string) {
	if s.finished() {
		return true, ""
	}
	if !argumentObject(tc.Function.Arguments) {
		return false, encodeForModel(map[string]string{"error": s.req.TerminalTool + " arguments were not valid JSON"})
	}
	if id, named := terminalItem(tc.Function.Arguments); named && !s.seen[id] {
		return false, encodeForModel(map[string]string{"error": fmt.Sprintf(ungroundedTerminalMessage, id)})
	}
	call := HarnessCall{
		ID: tc.ID, Name: tc.Function.Name, Arguments: objectArguments(tc.Function.Arguments),
		Terminal: true, Text: strings.TrimSpace(s.modelText),
	}
	if _, ok := s.forward(ctx, call); ok {
		s.kind = HarnessTerminal
	}
	return true, ""
}

// terminalItem returns the trimmed item_id of a terminal call whose
// arguments are an object, and false for an abstention: a missing or null
// item_id, or one of τ-Rec's sentinels.
func terminalItem(arguments string) (string, bool) {
	var args struct {
		ItemID json.RawMessage `json:"item_id"`
	}
	if json.Unmarshal([]byte(arguments), &args) != nil || len(args.ItemID) == 0 || string(args.ItemID) == "null" {
		return "", false
	}
	var id string
	if json.Unmarshal(args.ItemID, &id) != nil {
		// A number or other literal is the id as written.
		id = string(args.ItemID)
	}
	id = strings.TrimSpace(id)
	if slices.Contains(abstainSentinels, strings.ToLower(id)) {
		return "", false
	}
	return id, true
}

// clarify runs the policy once over the items tools returned, with the
// harness's facets. Only asking is eligible: a slate shows several titles,
// and a harness takes one recommendation.
func (s *harnessRun) clarify(ctx context.Context) bool {
	mode := s.agent.clarify
	if mode == ClarifyOff || mode == "" || s.policy != nil || s.finished() || len(s.items) < clarifyMinCandidates {
		return false
	}
	facets := make([]askableFacet, len(s.req.Facets))
	for i, f := range s.req.Facets {
		values := make([][]string, len(s.items))
		for j, item := range s.items {
			values[j] = item.Facets[f.Name]
		}
		labels := f.Labels
		facets[i] = askableFacet{name: f.Name, question: f.Question, values: values, label: func(v string) string {
			if label, ok := labels[v]; ok {
				return label
			}
			return v
		}}
	}
	// In CineMatch an answered question becomes a saved preference, which
	// keeps the policy from asking it again. The harness keeps no
	// preferences, so a facet asked earlier in the conversation stands in.
	asked := askedFacets(s.req.Turns, s.req.Facets)
	in := ClarifyInput{
		QueryWords:       len(normalizedWords(latestUserTurn(s.req.Turns))),
		TurnIndex:        max(userTurns(s.req.Turns)-1, 0),
		AskedLastTurn:    askedLastTurn(s.req.Turns),
		KnownPreferences: len(asked),
	}
	plan := planClarify(in, len(s.items), 0, gainsOver(facets, len(s.items), asked))

	policy := s.agent.policy
	d := &PolicyDecision{Version: policy.Version, Mode: mode, Features: plan.Features, plan: plan}
	d.Action, d.Propensity = policy.Decide(plan, s.req.RunID)
	d.Propensity = round3(d.Propensity)
	d.Executed = mode == ClarifyOn && d.Action == ActionAsk
	s.policy, s.facet = d, plan.Facet
	if !d.Executed {
		return false
	}
	s.kind, s.text = HarnessAsked, questionText(plan.Question, plan.Options)
	return true
}

// questionText puts a question and its options on one line that ends in a
// question mark, so askedLastTurn sees it next turn.
func questionText(question string, options []ClarifyOption) string {
	labels := make([]string, len(options))
	for i, o := range options {
		labels[i] = o.Label
	}
	switch len(labels) {
	case 0:
		return question
	case 1:
		return question + " " + labels[0] + "?"
	}
	return question + " " + strings.Join(labels[:len(labels)-1], ", ") + " or " + labels[len(labels)-1] + "?"
}

// askedFacets returns the facets whose question opens an assistant turn,
// since questionText starts every question with its facet's question.
func askedFacets(turns []Turn, facets []HarnessFacet) map[string]bool {
	asked := map[string]bool{}
	for _, t := range turns {
		if t.Role != assistantTurns {
			continue
		}
		text := strings.TrimSpace(t.Content)
		for _, f := range facets {
			if f.Question != "" && strings.HasPrefix(text, f.Question) {
				asked[f.Name] = true
			}
		}
	}
	return asked
}

func latestUserTurn(turns []Turn) string {
	for i := len(turns) - 1; i >= 0; i-- {
		if turns[i].Role != assistantTurns {
			return turns[i].Content
		}
	}
	return ""
}

func userTurns(turns []Turn) int {
	n := 0
	for _, t := range turns {
		if t.Role != assistantTurns {
			n++
		}
	}
	return n
}

// finishText sends the model's own reply, trimmed. The loop decides on the
// cleaned text, which cleanText cuts at 600 runes for CineMatch's UI; the
// benchmark's stock agent sends its text whole. CineMatch also swaps text
// after a search for grounded picks to keep unchecked titles out of its UI;
// here only the terminal call registers a recommendation.
func (s *harnessRun) finishText(_ context.Context, cleaned string) Outcome {
	if !s.finished() {
		if cleaned == "" {
			s.kind = HarnessGaveUp
		} else {
			s.kind, s.text = HarnessText, strings.TrimSpace(s.modelText)
		}
	}
	return Outcome{}
}

func (s *harnessRun) finishGrounded(context.Context, string, string) Outcome {
	if !s.finished() {
		s.kind = HarnessGaveUp
	}
	return Outcome{}
}

// fail ends a turn whose context ended. A transport error already set err.
func (s *harnessRun) fail() Outcome {
	if s.err == nil {
		s.err = errors.New("run cancelled")
	}
	return Outcome{}
}

func (s *harnessRun) outcome() Outcome { return Outcome{} }
