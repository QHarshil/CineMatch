// Package assistant runs CineMatch's grounded recommendation agent. An LLM
// plans with read-only catalog tools (hybrid search, similar titles, taste
// profile, the two-stage recommender) and must finish by presenting titles
// those tools returned. Picks are checked against tool results before they
// reach the person, so the agent cannot recommend a title outside the catalog.
package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/harshilc/cinematch-backend/db"
	"github.com/harshilc/cinematch-backend/llm"
	"github.com/harshilc/cinematch-backend/search"
	"github.com/harshilc/cinematch-backend/telemetry"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
	"go.opentelemetry.io/otel/trace"
)

const (
	maxModelCalls       = 5
	maxToolCallsPerTurn = 4
	maxToolCallsPerRun  = 8
	// MaxRunTokens bounds one run's share of the global daily token budget.
	// The handler holds this much of the budget while a run is in flight.
	MaxRunTokens = 24_000
	// maxUngroundedReply is the longest text reply allowed before any tool ran,
	// enough for a clarifying question or a decline.
	maxUngroundedReply = 280
	fallbackPicks      = 6
	historyTurns       = 8
	assistantTurns     = "assistant"
)

// ChatModel completes a conversation with tool calling. Implemented by
// llm.Client.
type ChatModel interface {
	Complete(ctx context.Context, messages []llm.Message, tools []llm.Tool) (llm.Completion, error)
	Model() string
}

// Catalog runs hybrid search. Implemented by search.Service.
type Catalog interface {
	Search(ctx context.Context, q string, limit int, f db.SearchFilters) (search.Result, error)
}

// TitleStore looks up titles and a person's likes. Implemented by
// db.SupabaseClient.
type TitleStore interface {
	SimilarToTitle(ctx context.Context, movieID string, limit int, f db.SearchFilters) ([]db.SearchHit, error)
	RecentPositiveTitles(ctx context.Context, userID string, limit int) ([]db.Movie, error)
	TitlesNamed(ctx context.Context, title string) ([]db.Movie, error)
}

// Recommender returns the person's ranked feed and how it was produced.
type Recommender interface {
	Recommend(ctx context.Context, userID string) ([]db.Movie, string, error)
}

// RecommenderFunc adapts a function to Recommender.
type RecommenderFunc func(ctx context.Context, userID string) ([]db.Movie, string, error)

// Recommend calls f.
func (f RecommenderFunc) Recommend(ctx context.Context, userID string) ([]db.Movie, string, error) {
	return f(ctx, userID)
}

// Turn is one message of the conversation as the client sent it.
type Turn struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// Request is one assistant run.
type Request struct {
	UserID string
	Turns  []Turn
	// ModelDisabled skips the LLM, for example once the daily token budget is
	// spent, and serves search results directly.
	ModelDisabled bool
}

// Agent runs the tool-calling loop.
type Agent struct {
	model   ChatModel // nil when no LLM is configured
	catalog Catalog
	titles  TitleStore
	recs    Recommender
	now     func() time.Time
}

// New returns an agent. A nil model serves search results without the LLM.
func New(model ChatModel, catalog Catalog, titles TitleStore, recs Recommender) *Agent {
	return &Agent{model: model, catalog: catalog, titles: titles, recs: recs, now: time.Now}
}

// NoModel is the ModelName of an agent without a chat model, which answers
// from search alone.
const NoModel = "none"

// ModelName is recorded in the audit log.
func (a *Agent) ModelName() string {
	if a.model == nil {
		return NoModel
	}
	return a.model.Model()
}

// Fallback notices shown when results come from search instead of the model.
const (
	noticeOffline = "The assistant model is offline right now, so these are direct search matches for your request."
	noticeBudget  = "The assistant has used its model budget for today, so these are direct search matches for your request."
	noticeBusy    = "The model provider is at capacity right now, so these are direct search matches for your request."
	noticeSteps   = "Top search matches for your request."
)

// Nudges sent when the model answers in plain text: finishNudge after tools
// ran, searchNudge when it recommended from memory before any tool ran.
const (
	finishNudge = "Call present_picks now with the refs of the titles you chose. Do not answer in plain text."
	searchNudge = "Use search_catalog or find_similar to find titles in the catalog before recommending. Reply in plain text only to ask a short question or decline."
)

// Run executes one request, streaming progress through emit.
func (a *Agent) Run(ctx context.Context, req Request, emit Emitter) Outcome {
	out := Outcome{Model: a.ModelName()}
	switch {
	case a.model == nil:
		return a.fallback(ctx, req, emit, out, noticeOffline)
	case req.ModelDisabled:
		return a.fallback(ctx, req, emit, out, noticeBudget)
	}

	emit(Event{EventStart, StartData{Model: out.Model, PromptVersion: PromptVersion}})
	messages := a.conversation(req.Turns)
	grounded := newGroundingSet()
	nudged, searchNudged := false, false
	lastInput := 0

	for call := 0; call < maxModelCalls; call++ {
		// One run cannot spend more than MaxRunTokens of the shared budget. The
		// next call resends the whole conversation, so it costs at least as
		// many input tokens as the last one.
		if out.Usage.InputTokens+out.Usage.OutputTokens+lastInput > MaxRunTokens {
			trace.SpanFromContext(ctx).AddEvent("cinematch.run_token_cap")
			break
		}
		completion, err := a.model.Complete(ctx, messages, toolDefinitions)
		if err != nil {
			if ctx.Err() != nil {
				// A cancelled request has no one to tell; a deadline does.
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					emit(Event{EventError, ErrorData{Code: "timeout", Message: "The assistant took too long. Please try again."}})
				}
				out.Status = StatusError
				return out
			}
			slog.Warn("assistant model call failed", "error", err, "model", out.Model)
			notice := noticeOffline
			if errors.Is(err, llm.ErrRateLimited) {
				notice = noticeBusy
			}
			if grounded.size() > 0 {
				return a.presentGrounded(grounded, emit, out, notice, "")
			}
			return a.fallback(ctx, req, emit, out, notice)
		}
		out.Usage.Add(completion.Usage)
		lastInput = completion.Usage.InputTokens

		calls := completion.Message.ToolCalls
		if len(calls) == 0 {
			text := cleanText(completion.Message.Content, 600)
			// Text after tool calls usually lists titles, which would skip the
			// grounding check. Ask once for present_picks; if the model still
			// answers in text, present the grounded titles it mentioned.
			if grounded.size() > 0 {
				if !nudged {
					nudged = true
					recordNudge(ctx, "finish")
					messages = append(messages, completion.Message, llm.Message{Role: llm.RoleUser, Content: finishNudge})
					continue
				}
				return a.presentGrounded(grounded, emit, out, noticeSteps, text)
			}
			if text == "" {
				return a.fallback(ctx, req, emit, out, noticeOffline)
			}
			// With no tool results, only a short question or decline may go out
			// as text; anything else likely names titles from the model's memory.
			if !isQuestionOrDecline(text) {
				if !searchNudged {
					searchNudged = true
					recordNudge(ctx, "search")
					messages = append(messages, completion.Message, llm.Message{Role: llm.RoleUser, Content: searchNudge})
					continue
				}
				return a.fallback(ctx, req, emit, out, noticeSteps)
			}
			if leaksInstructions(text) {
				slog.Warn("assistant reply blocked: repeated its instructions", "model", out.Model)
				text, out.OutputBlocked = safeDecline, true
			}
			emit(Event{EventMessage, MessageData{Text: text}})
			out.Status, out.Message = StatusAnswered, text
			return out
		}

		messages = append(messages, completion.Message)
		for i, tc := range calls {
			if tc.Function.Name == toolPresentPicks {
				// present_picks is not capped per turn, so only the first calls
				// are traced. That bounds spans per run for the trace quota.
				span := trace.SpanFromContext(context.Background())
				if i < maxToolCallsPerTurn {
					_, span = startToolSpan(ctx, toolPresentPicks, tc.ID)
				}
				message, picks, ungrounded, problem := grounded.resolvePicks(tc.Function.Arguments)
				span.SetAttributes(attribute.Int("cinematch.picks.count", len(picks)), attribute.Int("cinematch.picks.ungrounded", ungrounded))
				if len(picks) == 0 {
					failSpan(span, "ungrounded")
				}
				span.End()
				out.UngroundedDropped += ungrounded
				if len(picks) > 0 {
					if guardPicks(&message, picks) {
						slog.Warn("assistant picks text blocked: repeated its instructions", "model", out.Model)
						out.OutputBlocked = true
					}
					emit(Event{EventPicks, PicksData{Message: message, Picks: picks, Dropped: out.UngroundedDropped}})
					out.Status, out.Message, out.Picks = StatusPicks, message, picks
					return out
				}
				// Nothing grounded: tell the model why and let it try again.
				messages = append(messages, toolMessage(tc.ID, encodeForModel(map[string]string{"error": problem})))
				continue
			}
			// Every tool call needs a reply message, so calls past a cap get an
			// error result instead of running.
			if i >= maxToolCallsPerTurn || len(out.Steps) >= maxToolCallsPerRun {
				messages = append(messages, toolMessage(tc.ID, encodeForModel(map[string]string{"error": "tool call limit reached; present picks from the results you have"})))
				continue
			}
			result, step := a.execute(ctx, req.UserID, tc, grounded, emit)
			out.Steps = append(out.Steps, step)
			messages = append(messages, toolMessage(tc.ID, result.content))
		}
	}

	// The call or token budget ran out before present_picks.
	if grounded.size() > 0 {
		return a.presentGrounded(grounded, emit, out, noticeSteps, "")
	}
	return a.fallback(ctx, req, emit, out, noticeSteps)
}

// conversation builds the model input: instructions, then recent turns.
func (a *Agent) conversation(turns []Turn) []llm.Message {
	if len(turns) > historyTurns {
		turns = turns[len(turns)-historyTurns:]
	}
	messages := make([]llm.Message, 0, len(turns)+1)
	messages = append(messages, llm.Message{Role: llm.RoleSystem, Content: systemPrompt(a.now())})
	for _, t := range turns {
		role := llm.RoleUser
		if t.Role == assistantTurns {
			role = llm.RoleAssistant
		}
		messages = append(messages, llm.Message{Role: role, Content: t.Content})
	}
	return messages
}

func toolMessage(callID, content string) llm.Message {
	return llm.Message{Role: llm.RoleTool, ToolCallID: callID, Content: content}
}

// startToolSpan starts an execute_tool span. The call ID is provider output,
// so it is cleaned and cut to a fixed length.
func startToolSpan(ctx context.Context, name, callID string) (context.Context, trace.Span) {
	return telemetry.Tracer().Start(ctx, telemetry.OperationExecuteTool+" "+name,
		trace.WithSpanKind(trace.SpanKindInternal),
		trace.WithAttributes(
			telemetry.OperationName.String(telemetry.OperationExecuteTool),
			telemetry.ToolName.String(name),
			telemetry.ToolType.String("function"),
			telemetry.ToolCallID.String(cleanText(callID, 64)),
		))
}

// failSpan marks a span failed with a fixed error type, never a message.
func failSpan(span trace.Span, errorType string) {
	span.SetAttributes(semconv.ErrorTypeKey.String(errorType))
	span.SetStatus(codes.Error, errorType)
}

// recordNudge notes on the run span that the model was sent a nudge, so runs
// can be compared on how often each engine needed one.
func recordNudge(ctx context.Context, kind string) {
	trace.SpanFromContext(ctx).AddEvent("cinematch.nudge", trace.WithAttributes(attribute.String("cinematch.nudge.kind", kind)))
}

// execute runs one read-only tool call and records it.
func (a *Agent) execute(ctx context.Context, userID string, tc llm.ToolCall, g *groundingSet, emit Emitter) (toolResult, StepRecord) {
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
	emit(Event{EventToolCall, ToolCallData{ID: tc.ID, Tool: name, Label: label, Args: shown}})

	ctx, span := startToolSpan(ctx, name, tc.ID)
	defer span.End()
	toolCtx, cancel := context.WithTimeout(ctx, toolTimeout)
	defer cancel()
	started := time.Now()

	var result toolResult
	switch name {
	case toolSearchCatalog:
		result = a.searchCatalog(toolCtx, arguments, g)
	case toolFindSimilar:
		result = a.findSimilar(toolCtx, arguments, g)
	case toolTasteProfile:
		result = a.tasteProfile(toolCtx, userID, g)
	case toolGetRecommendations:
		result = a.recommendations(toolCtx, userID, g)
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

	emit(Event{EventToolResult, ToolResultData{
		ID: tc.ID, Tool: name, Count: result.count, LatencyMS: latency,
		Retrieval: result.retrieval, Titles: result.titles, Error: result.err,
	}})
	return result, StepRecord{
		Tool: name, Args: redactForAudit(string(args)), ResultCount: result.count,
		LatencyMS: latency, Error: cleanText(result.err, 200),
	}
}

// presentGrounded shows titles tools already returned when the model could
// not finish. Titles named in the model's text, if any, come first. Reasons
// come from catalog metadata, not the model.
func (a *Agent) presentGrounded(g *groundingSet, emit Emitter, out Outcome, notice, modelText string) Outcome {
	candidates := preferMentioned(g.candidates(), modelText)
	if len(candidates) == 0 {
		emit(Event{EventMessage, MessageData{Text: notice}})
		out.Status, out.Message = StatusFallback, notice
		return out
	}
	picks := make([]Pick, 0, fallbackPicks)
	for _, t := range candidates[:min(len(candidates), fallbackPicks)] {
		picks = append(picks, Pick{Movie: t.movie, Reason: describeTitle(t.movie), Similarity: t.similarity, Source: t.source})
	}
	emit(Event{EventPicks, PicksData{Message: notice, Picks: picks, Dropped: out.UngroundedDropped}})
	out.Status, out.Message, out.Picks = StatusFallback, notice, picks
	return out
}

// fallback answers with hybrid search on the latest message, so the feature
// still returns catalog titles when the model is off, over budget, or down.
func (a *Agent) fallback(ctx context.Context, req Request, emit Emitter, out Outcome, notice string) Outcome {
	query := ""
	for i := len(req.Turns) - 1; i >= 0; i-- {
		if req.Turns[i].Role != assistantTurns {
			query = cleanText(req.Turns[i].Content, 200)
			break
		}
	}
	result, err := a.catalog.Search(ctx, query, fallbackPicks, db.SearchFilters{})
	if err != nil || len(result.Hits) == 0 {
		msg := "Search is unavailable right now. Please try again in a moment."
		if err == nil {
			msg = "Nothing in the catalog matched that. Try describing a mood, a plot, or a title."
		}
		emit(Event{EventError, ErrorData{Code: "no_results", Message: msg}})
		out.Status, out.Message = StatusError, msg
		return out
	}
	g := newGroundingSet()
	for _, hit := range result.Hits {
		g.add(hit.Movie, hit.Similarity, toolSearchCatalog)
	}
	return a.presentGrounded(g, emit, out, notice, "")
}

// preferMentioned moves candidates whose titles appear in text to the front,
// keeping tool order within each group.
func preferMentioned(candidates []*groundedTitle, text string) []*groundedTitle {
	if text == "" {
		return candidates
	}
	lower := strings.ToLower(text)
	mentioned := make([]*groundedTitle, 0, len(candidates))
	rest := make([]*groundedTitle, 0, len(candidates))
	for _, t := range candidates {
		if strings.Contains(lower, strings.ToLower(t.movie.Title)) {
			mentioned = append(mentioned, t)
		} else {
			rest = append(rest, t)
		}
	}
	return append(mentioned, rest...)
}

// isQuestionOrDecline reports whether a reply sent before any tool ran is a
// short clarifying question or the off-topic decline the prompt asks for.
func isQuestionOrDecline(text string) bool {
	if len([]rune(text)) > maxUngroundedReply {
		return false
	}
	if strings.Contains(text, "?") {
		return true
	}
	words := " " + strings.Join(normalizedWords(text), " ") + " "
	return strings.Contains(words, " only help ") || strings.Contains(words, " something to watch ")
}
