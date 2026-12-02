package assistant

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/harshilc/cinematch-backend/db"
	"github.com/harshilc/cinematch-backend/llm"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// runState is one assistant run: the titles tools returned, the audit record,
// and the events sent so far. Every way a run can end goes through it, so the
// grounding check, the run's tool cap and the final events are enforced in one
// place whichever loop drives the model.
//
// mu is held across each whole tool call and each way of finishing, so two
// calls cannot both pass the run cap, and a check on the grounding set cannot
// race with a write to it. Events have their own lock, so emitting while mu is
// held cannot deadlock.
type runState struct {
	agent  *Agent
	userID string
	// query is the latest user message, searched directly when the model is
	// unavailable.
	query string

	mu       sync.Mutex
	grounded *groundingSet
	out      Outcome

	emitMu sync.Mutex
	closed bool
	sink   Emitter
}

func (a *Agent) newRun(req Request, emit Emitter) *runState {
	query := ""
	for i := len(req.Turns) - 1; i >= 0; i-- {
		if req.Turns[i].Role != assistantTurns {
			query = cleanText(req.Turns[i].Content, 200)
			break
		}
	}
	return &runState{
		agent:    a,
		userID:   req.UserID,
		query:    query,
		grounded: newGroundingSet(),
		out:      Outcome{Model: a.ModelName(), Engine: EngineGo},
		sink:     emit,
	}
}

// emit forwards an event unless the run has closed. A loop that keeps calling
// tools after the run ended cannot add events after the final answer.
func (s *runState) emit(e Event) {
	s.emitMu.Lock()
	defer s.emitMu.Unlock()
	if !s.closed {
		s.sink(e)
	}
}

// close ends the run. Later events are dropped and later tool calls refused.
func (s *runState) close() {
	s.emitMu.Lock()
	s.closed = true
	s.emitMu.Unlock()
}

func (s *runState) isClosed() bool {
	s.emitMu.Lock()
	defer s.emitMu.Unlock()
	return s.closed
}

// outcome returns the run's record so far.
func (s *runState) outcome() Outcome {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.out
}

func (s *runState) addUsage(u llm.Usage) {
	s.mu.Lock()
	s.out.Usage.Add(u)
	s.mu.Unlock()
}

// tokensUsed is the run's input plus output tokens so far.
func (s *runState) tokensUsed() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.out.Usage.InputTokens + s.out.Usage.OutputTokens
}

// recordModelCall adds one model call and its duration to the run's timing.
func (s *runState) recordModelCall(took time.Duration) {
	s.mu.Lock()
	s.out.Timing.ModelCalls++
	s.out.Timing.ModelMS += int(took.Milliseconds())
	s.mu.Unlock()
}

// setTiming records the timing a remote engine reported.
func (s *runState) setTiming(t Timing) {
	s.mu.Lock()
	s.out.Timing = t
	s.mu.Unlock()
}

func (s *runState) hasGrounded() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.grounded.size() > 0
}

// toolCapMessage tells the model a call was over a tool cap.
const toolCapMessage = "tool call limit reached; present picks from the results you have"

// refusedResult is the reply to a tool call the run would not run. It records
// no step and sends no events.
func refusedResult(msg string) toolResult {
	return toolResult{content: encodeForModel(map[string]string{"error": msg})}
}

// execute runs one read-only tool call and records it. Calls past the run's
// tool cap, or after the run closed, get an error result without running.
func (s *runState) execute(ctx context.Context, tc llm.ToolCall) toolResult {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.isClosed() {
		return refusedResult("this run has finished")
	}
	if len(s.out.Steps) >= maxToolCallsPerRun {
		return refusedResult(toolCapMessage)
	}

	name, arguments := tc.Function.Name, tc.Function.Arguments
	if strings.TrimSpace(arguments) == "" {
		arguments = "{}"
	}
	args := json.RawMessage(arguments)
	if !json.Valid(args) {
		args = json.RawMessage("{}")
	}
	// The name is model output too; an unknown one is never echoed or stored.
	if !knownTools[name] {
		name = toolUnknown
	}
	// Tool arguments are model output, so the label and arguments shown in the
	// trace pass the same guard as replies. Decoded text is checked because
	// JSON escapes would hide a copied sentence from the raw string.
	label, shown := labelFor(name, arguments), args
	if leaksInstructions(label) || leaksInstructions(argumentText(arguments)) {
		label, shown = labelFor(name, "{}"), json.RawMessage("{}")
	}
	s.emit(Event{EventToolCall, ToolCallData{ID: tc.ID, Tool: name, Label: label, Args: shown}})

	ctx, span := startToolSpan(ctx, name, tc.ID)
	defer span.End()
	toolCtx, cancel := context.WithTimeout(ctx, toolTimeout)
	defer cancel()
	started := time.Now()

	var result toolResult
	switch name {
	case toolSearchCatalog:
		result = s.searchCatalog(toolCtx, arguments)
	case toolFindSimilar:
		result = s.findSimilar(toolCtx, arguments)
	case toolTasteProfile:
		result = s.tasteProfile(toolCtx)
	case toolGetRecommendations:
		result = s.recommendations(toolCtx)
	default:
		result = errorResult("unknown tool; use one of the tools provided")
	}
	latency := int(time.Since(started).Milliseconds())
	span.SetAttributes(attribute.Int("cinematch.tool.result_count", result.count))
	if result.retrieval != "" {
		span.SetAttributes(attribute.String("cinematch.tool.retrieval", result.retrieval))
	}
	if result.err != "" {
		failSpan(span, "tool_error")
	}

	s.emit(Event{EventToolResult, ToolResultData{
		ID: tc.ID, Tool: name, Count: result.count, LatencyMS: latency,
		Retrieval: result.retrieval, Titles: result.titles, Error: result.err,
	}})
	s.out.Steps = append(s.out.Steps, StepRecord{
		Tool: name, Args: redactForAudit(string(args)), ResultCount: result.count,
		LatencyMS: latency, Error: cleanText(result.err, 200),
	})
	return result
}

// presentPicks validates a present_picks call. When at least one pick is
// grounded the run ends with those picks and done is true. Otherwise problem
// is the tool result that tells the model why, so it can try again. traced is
// false for calls past the per-turn cap, which bounds spans per run.
func (s *runState) presentPicks(ctx context.Context, tc llm.ToolCall, traced bool) (done bool, problem string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.isClosed() {
		return false, encodeForModel(map[string]string{"error": "this run has finished"})
	}
	span := trace.SpanFromContext(context.Background())
	if traced {
		_, span = startToolSpan(ctx, toolPresentPicks, tc.ID)
	}
	message, picks, ungrounded, reason := s.grounded.resolvePicks(tc.Function.Arguments)
	span.SetAttributes(attribute.Int("cinematch.picks.count", len(picks)), attribute.Int("cinematch.picks.ungrounded", ungrounded))
	if len(picks) == 0 {
		failSpan(span, "ungrounded")
	}
	span.End()
	s.out.UngroundedDropped += ungrounded
	if len(picks) == 0 {
		return false, encodeForModel(map[string]string{"error": reason})
	}
	if guardPicks(&message, picks) {
		slog.Warn("assistant picks text blocked: repeated its instructions", "model", s.out.Model)
		s.out.OutputBlocked = true
	}
	s.emit(Event{EventPicks, PicksData{Message: message, Picks: picks, Dropped: s.out.UngroundedDropped}})
	s.out.Status, s.out.Message, s.out.Picks = StatusPicks, message, picks
	return true, ""
}

// answer ends the run with a text reply: a clarifying question or a decline.
// A reply that repeats the instructions is replaced.
func (s *runState) answer(text string) Outcome {
	s.mu.Lock()
	defer s.mu.Unlock()
	if leaksInstructions(text) {
		slog.Warn("assistant reply blocked: repeated its instructions", "model", s.out.Model)
		text, s.out.OutputBlocked = safeDecline, true
	}
	s.emit(Event{EventMessage, MessageData{Text: text}})
	s.out.Status, s.out.Message = StatusAnswered, text
	return s.out
}

// finishText applies the text rule to a model's final text reply, whichever
// engine produced it. After tools ran, text would skip the grounding check, so
// the grounded titles it names are shown instead. Before any tool ran, only a
// short question or decline goes out; anything else likely names titles from
// the model's memory, so search results are shown.
func (s *runState) finishText(ctx context.Context, text string) Outcome {
	switch {
	case s.hasGrounded():
		return s.finishGrounded(ctx, noticeSteps, text)
	case text == "":
		return s.fallback(ctx, noticeOffline)
	case !isQuestionOrDecline(text):
		return s.fallback(ctx, noticeSteps)
	}
	return s.answer(text)
}

// fail ends the run with nothing to show.
func (s *runState) fail() Outcome {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.out.Status = StatusError
	return s.out
}

// finishGrounded ends a run the model did not finish. It shows titles tools
// already returned, with any the model's text named first, and searches the
// latest message when tools returned nothing.
func (s *runState) finishGrounded(ctx context.Context, notice, modelText string) Outcome {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.grounded.size() > 0 {
		return s.presentLocked(s.grounded, notice, modelText)
	}
	return s.fallbackLocked(ctx, notice)
}

// fallback answers with hybrid search on the latest message, so the feature
// still returns catalog titles when the model is off, over budget, or down.
func (s *runState) fallback(ctx context.Context, notice string) Outcome {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fallbackLocked(ctx, notice)
}

func (s *runState) fallbackLocked(ctx context.Context, notice string) Outcome {
	result, err := s.agent.catalog.Search(ctx, s.query, fallbackPicks, db.SearchFilters{})
	if err != nil || len(result.Hits) == 0 {
		msg := "Search is unavailable right now. Please try again in a moment."
		if err == nil {
			msg = "Nothing in the catalog matched that. Try describing a mood, a plot, or a title."
		}
		s.emit(Event{EventError, ErrorData{Code: "no_results", Message: msg}})
		s.out.Status, s.out.Message = StatusError, msg
		return s.out
	}
	g := newGroundingSet()
	for _, hit := range result.Hits {
		g.add(hit.Movie, hit.Similarity, toolSearchCatalog)
	}
	return s.presentLocked(g, notice, "")
}

// presentLocked shows titles from g when the model could not finish. Reasons
// come from catalog metadata, not the model. The caller holds mu.
func (s *runState) presentLocked(g *groundingSet, notice, modelText string) Outcome {
	candidates := preferMentioned(g.candidates(), modelText)
	if len(candidates) == 0 {
		s.emit(Event{EventMessage, MessageData{Text: notice}})
		s.out.Status, s.out.Message = StatusFallback, notice
		return s.out
	}
	picks := make([]Pick, 0, fallbackPicks)
	for _, t := range candidates[:min(len(candidates), fallbackPicks)] {
		picks = append(picks, Pick{Movie: t.movie, Reason: describeTitle(t.movie), Similarity: t.similarity, Source: t.source})
	}
	s.emit(Event{EventPicks, PicksData{Message: notice, Picks: picks, Dropped: s.out.UngroundedDropped}})
	s.out.Status, s.out.Message, s.out.Picks = StatusFallback, notice, picks
	return s.out
}
