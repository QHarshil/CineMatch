// Package assistant runs CineMatch's grounded recommendation agent. An LLM
// plans with read-only catalog tools (hybrid search, similar titles, taste
// profile, the two-stage recommender) and must finish by presenting titles
// those tools returned. Picks are checked against tool results before they
// reach the person, so the agent cannot recommend a title outside the catalog.
package assistant

import (
	"context"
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
	// RunID is the reserved audit row, recorded on preferences the run saves.
	RunID string
	// ConversationID scopes session preferences to one chat. Empty disables
	// them for clients that send none.
	ConversationID string
	// TurnIndex counts the person's earlier messages in this chat.
	TurnIndex int
	Turns     []Turn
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
	prefs   PreferenceStore // nil disables preferences
	clarify ClarifyMode
	policy  ClarifyPolicy
	now     func() time.Time
}

// New returns an agent. A nil model serves search results without the LLM.
func New(model ChatModel, catalog Catalog, titles TitleStore, recs Recommender) *Agent {
	return &Agent{model: model, catalog: catalog, titles: titles, recs: recs, policy: defaultClarifyPolicy, now: time.Now}
}

// WithPreferences lets runs read and save the person's preference facets.
func (a *Agent) WithPreferences(store PreferenceStore) *Agent {
	a.prefs = store
	return a
}

// WithClarifyPolicy sets whether the clarify policy is off, logged only
// (shadow), or acted on.
func (a *Agent) WithClarifyPolicy(mode ClarifyMode) *Agent {
	a.clarify = mode
	return a
}

// WithClarifyWeights replaces the embedded clarify policy, for offline runs
// that compare policies.
func (a *Agent) WithClarifyWeights(p ClarifyPolicy) *Agent {
	a.policy = p
	return a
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
	run := a.newRun(req, emit)
	defer run.close()
	// Loaded before the model checks, so search-only answers also respect
	// what the person said they avoid.
	run.loadPreferences(ctx)
	switch {
	case a.model == nil:
		return run.fallback(ctx, noticeOffline)
	case req.ModelDisabled:
		return run.fallback(ctx, noticeBudget)
	}

	run.emit(Event{EventStart, StartData{Model: a.ModelName(), PromptVersion: PromptVersion}})
	messages := a.conversation(req.Turns, run.snapshot())
	return a.runLoop(ctx, run, goLoop, messages)
}

// conversation builds the model input: instructions with the preference
// snapshot, then recent turns.
func (a *Agent) conversation(turns []Turn, snapshot string) []llm.Message {
	return messagesFor(systemPrompt(a.now())+snapshot, turns)
}

// messagesFor is the system message followed by the last historyTurns turns.
func messagesFor(system string, turns []Turn) []llm.Message {
	if len(turns) > historyTurns {
		turns = turns[len(turns)-historyTurns:]
	}
	messages := make([]llm.Message, 0, len(turns)+1)
	messages = append(messages, llm.Message{Role: llm.RoleSystem, Content: system})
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
