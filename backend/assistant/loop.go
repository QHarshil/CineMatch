package assistant

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/harshilc/cinematch-backend/llm"
	"go.opentelemetry.io/otel/trace"
)

// loopRun is what the model loop needs from one run: its counters, its tool
// calls, and how it ends. runState implements it for CineMatch requests;
// harnessRun implements it for a benchmark harness that runs its own tools.
type loopRun interface {
	tokensUsed() int
	recordModelCall(took time.Duration)
	addUsage(u llm.Usage)
	// noteModelText sees each reply's own text before the loop acts on it.
	noteModelText(content string)
	emit(e Event)
	// hasGrounded reports whether tools returned titles the run can show.
	hasGrounded() bool
	// searched reports whether a search ran, which times the clarify policy.
	searched() bool
	execute(ctx context.Context, tc llm.ToolCall) toolResult
	// presentPicks handles the terminal call. done ends the run; otherwise
	// problem is the tool result that tells the model why.
	presentPicks(ctx context.Context, tc llm.ToolCall, traced bool) (done bool, problem string)
	// clarify runs the clarify policy once and reports whether it ended the
	// run.
	clarify(ctx context.Context) bool
	finishText(ctx context.Context, text string) Outcome
	finishGrounded(ctx context.Context, notice, modelText string) Outcome
	fail() Outcome
	outcome() Outcome
}

// loopSpec is what the loop's callers set: the tools the model sees, the
// call that ends a run, the nudge texts that name them, and the run's caps.
type loopSpec struct {
	tools       []llm.Tool
	terminal    string
	finishNudge string
	searchNudge string
	limits      loopLimits
}

// loopLimits caps the model calls in one run and the tokens they spend.
type loopLimits struct {
	modelCalls int
	runTokens  int
}

// productionLimits are the caps every CineMatch request runs under.
var productionLimits = loopLimits{modelCalls: maxModelCalls, runTokens: MaxRunTokens}

// goLoop is the spec for CineMatch requests.
var goLoop = loopSpec{tools: toolDefinitions, terminal: toolPresentPicks, finishNudge: finishNudge, searchNudge: searchNudge, limits: productionLimits}

// runLoop calls the model until the run ends: the caps, nudges, per-turn tool
// rule and clarify timing every CineMatch loop shares.
func (a *Agent) runLoop(ctx context.Context, run loopRun, spec loopSpec, messages []llm.Message) Outcome {
	nudged, searchNudged, clarifyChecked := false, false, false
	lastInput := 0

	for call := 0; call < spec.limits.modelCalls; call++ {
		// One run cannot spend more than its token cap, MaxRunTokens of the
		// shared budget for CineMatch requests. The next call resends the whole
		// conversation, so it costs at least as many input tokens as the last.
		if run.tokensUsed()+lastInput > spec.limits.runTokens {
			trace.SpanFromContext(ctx).AddEvent("cinematch.run_token_cap")
			break
		}
		started := time.Now()
		completion, err := a.model.Complete(ctx, messages, spec.tools)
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
		run.noteModelText(completion.Message.Content)
		lastInput = completion.Usage.InputTokens

		calls := completion.Message.ToolCalls
		if len(calls) == 0 {
			text := cleanText(completion.Message.Content, 600)
			// Text after tool calls usually lists titles, which would skip the
			// grounding check. Ask once for the terminal call; if the model
			// still answers in text, the run's finishText decides.
			if run.hasGrounded() {
				if !nudged {
					nudged = true
					recordNudge(ctx, "finish")
					messages = append(messages, completion.Message, llm.Message{Role: llm.RoleUser, Content: spec.finishNudge})
					continue
				}
				return run.finishText(ctx, text)
			}
			// With no tool results, only a short question or decline may go out
			// as text; ask once to search first.
			if text != "" && !isQuestionOrDecline(text) && !searchNudged {
				searchNudged = true
				recordNudge(ctx, "search")
				messages = append(messages, completion.Message, llm.Message{Role: llm.RoleUser, Content: spec.searchNudge})
				continue
			}
			return run.finishText(ctx, text)
		}

		messages = append(messages, completion.Message)
		for i, tc := range calls {
			if tc.Function.Name == spec.terminal {
				// The terminal call is not capped per turn, so only the first calls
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
			if run.clarify(ctx) {
				return run.outcome()
			}
		}
	}

	// The call or token budget ran out before the terminal call.
	return run.finishGrounded(ctx, noticeSteps, "")
}
