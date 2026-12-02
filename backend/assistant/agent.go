// Package assistant runs CineMatch's grounded recommendation agent. An LLM
// plans with read-only catalog tools (hybrid search, similar titles, taste
// profile, the two-stage recommender) and must finish by presenting titles
// those tools returned. Picks are checked against tool results before they
// reach the person, so the agent cannot recommend a title outside the catalog.
package assistant

import (
	"context"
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
	policy  clarifyPolicy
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
	nudged, searchNudged, clarifyChecked := false, false, false
	lastInput := 0

	for call := 0; call < maxModelCalls; call++ {
		// One run cannot spend more than MaxRunTokens of the shared budget. The
		// next call resends the whole conversation, so it costs at least as
		// many input tokens as the last one.
		if run.tokensUsed()+lastInput > MaxRunTokens {
			trace.SpanFromContext(ctx).AddEvent("cinematch.run_token_cap")
			break
		}
		started := time.Now()
		completion, err := a.model.Complete(ctx, messages, toolDefinitions)
		run.recordModelCall(time.Since(started))
		if err != nil {
			if ctx.Err() != nil {
				// A cancelled request has no one to tell; a deadline does.
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					run.emit(Event{EventError, ErrorData{Code: "timeout", Message: "The assistant took too long. Please try again."}})
				}
				return run.fail()
			}
			slog.Warn("assistant model call failed", "error", err, "model", a.ModelName())
			notice := noticeOffline
			if errors.Is(err, llm.ErrRateLimited) {
				notice = noticeBusy
			}
			return run.finishGrounded(ctx, notice, "")
		}
		run.addUsage(completion.Usage)
		lastInput = completion.Usage.InputTokens

		calls := completion.Message.ToolCalls
		if len(calls) == 0 {
			text := cleanText(completion.Message.Content, 600)
			// Text after tool calls usually lists titles, which would skip the
			// grounding check. Ask once for present_picks; if the model still
			// answers in text, present the grounded titles it mentioned.
			if run.hasGrounded() {
				if !nudged {
					nudged = true
					recordNudge(ctx, "finish")
					messages = append(messages, completion.Message, llm.Message{Role: llm.RoleUser, Content: finishNudge})
					continue
				}
				return run.finishText(ctx, text)
			}
			// With no tool results, only a short question or decline may go out
			// as text; ask once to search first.
			if text != "" && !isQuestionOrDecline(text) && !searchNudged {
				searchNudged = true
				recordNudge(ctx, "search")
				messages = append(messages, completion.Message, llm.Message{Role: llm.RoleUser, Content: searchNudge})
				continue
			}
			return run.finishText(ctx, text)
		}

		messages = append(messages, completion.Message)
		for i, tc := range calls {
			if tc.Function.Name == toolPresentPicks {
				// present_picks is not capped per turn, so only the first calls
				// are traced. That bounds spans per run for the trace quota.
				done, problem := run.presentPicks(ctx, tc, i < maxToolCallsPerTurn)
				if done {
					return run.outcome()
				}
				// Nothing grounded: tell the model why and let it try again.
				messages = append(messages, toolMessage(tc.ID, problem))
				continue
			}
			// Every tool call needs a reply message, so calls past the per-turn
			// cap get an error result instead of running. The run's own cap is
			// enforced inside execute.
			if i >= maxToolCallsPerTurn {
				messages = append(messages, toolMessage(tc.ID, refusedResult(toolCapMessage).content))
				continue
			}
			result := run.execute(ctx, tc)
			messages = append(messages, toolMessage(tc.ID, result.content))
		}
		// The clarify policy runs once, after the first round that searched.
		if !clarifyChecked && run.searched() {
			clarifyChecked = true
			if d := run.decideClarify(ctx); d != nil && d.Executed {
				return run.finishClarify(d)
			}
		}
	}

	// The call or token budget ran out before present_picks.
	return run.finishGrounded(ctx, noticeSteps, "")
}

// conversation builds the model input: instructions with the preference
// snapshot, then recent turns.
func (a *Agent) conversation(turns []Turn, snapshot string) []llm.Message {
	if len(turns) > historyTurns {
		turns = turns[len(turns)-historyTurns:]
	}
	messages := make([]llm.Message, 0, len(turns)+1)
	messages = append(messages, llm.Message{Role: llm.RoleSystem, Content: systemPrompt(a.now()) + snapshot})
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
