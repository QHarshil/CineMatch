package assistant

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/harshilc/cinematch-backend/llm"
	"go.opentelemetry.io/otel/propagation"
)

// Engine names, recorded in the audit log's model field as "<engine>/<model>"
// and in the done event.
const (
	EngineGo        = "go"
	EngineLangGraph = "langgraph"
)

// RemoteConfig configures a RemoteRunner.
type RemoteConfig struct {
	// EngineURL receives one POST per run.
	EngineURL string
	// ToolsURL is where the engine reaches the ToolServer, on loopback.
	ToolsURL string
	// Engine names the engine, such as EngineLangGraph.
	Engine string
	// Model is the LLM the engine calls, for the audit log.
	Model       string
	Temperature float64
	MaxTokens   int
	// Deadline bounds the engine's whole run. Keep it below the handler's run
	// timeout so Go still has time to finish the run when the engine is slow.
	Deadline time.Duration
}

// RemoteRunner runs the model loop in another process and serves it the
// tools through a ToolServer. Go keeps everything else: the conversation it
// sends, the caps, the text rule, the output guard and the final events. The
// engine only decides which tool to call next and when to stop.
type RemoteRunner struct {
	agent  *Agent
	tools  *ToolServer
	cfg    RemoteConfig
	client *http.Client
}

// NewRemoteRunner returns a runner backed by agent's catalog, titles and
// recommender. agent needs no chat model; the engine has its own client.
func NewRemoteRunner(agent *Agent, tools *ToolServer, cfg RemoteConfig) *RemoteRunner {
	return &RemoteRunner{agent: agent, tools: tools, cfg: cfg, client: &http.Client{}}
}

// ModelName is recorded in the audit log.
func (r *RemoteRunner) ModelName() string {
	if r.cfg.Model == "" {
		return NoModel
	}
	return r.cfg.Engine + "/" + r.cfg.Model
}

// maxEngineReply bounds the engine's response body.
const maxEngineReply = 64 << 10

// Engine reply kinds.
const (
	engineKindPicks  = "picks"   // the engine called present_picks and it was accepted
	engineKindText   = "text"    // the model finished with a text reply
	engineKindGaveUp = "gave_up" // a call or token cap ended the run
	engineKindError  = "error"   // the model call failed
	engineKindEnded  = "ended"   // the round check ended the run
)

type engineRequest struct {
	Messages []engineMessage `json:"messages"`
	Nudges   engineNudges    `json:"nudges"`
	Limits   engineLimits    `json:"limits"`
	Model    engineModel     `json:"model"`
	Tools    engineTools     `json:"tools"`
	// DeadlineMS is the time the engine has, measured from receipt.
	DeadlineMS int `json:"deadline_ms"`
}

type engineMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type engineNudges struct {
	Finish string `json:"finish"`
	Search string `json:"search"`
}

type engineLimits struct {
	MaxModelCalls       int `json:"max_model_calls"`
	MaxToolCallsPerTurn int `json:"max_tool_calls_per_turn"`
	MaxToolCallsPerRun  int `json:"max_tool_calls_per_run"`
	MaxRunTokens        int `json:"max_run_tokens"`
	MaxUngroundedReply  int `json:"max_ungrounded_reply"`
}

type engineModel struct {
	Temperature float64 `json:"temperature"`
	MaxTokens   int     `json:"max_tokens"`
}

type engineTools struct {
	URL   string `json:"url"`
	Token string `json:"token"`
}

type engineReply struct {
	Kind       string    `json:"kind"`
	Text       string    `json:"text"`
	Usage      llm.Usage `json:"usage"`
	ModelCalls int       `json:"model_calls"`
	ModelMS    int       `json:"model_ms"`
	ErrorCode  string    `json:"error_code"`
}

// Run sends one run to the engine and composes the result from runState.
func (r *RemoteRunner) Run(ctx context.Context, req Request, emit Emitter) Outcome {
	run := r.agent.newRun(req, emit)
	run.out.Model, run.out.Engine = r.ModelName(), r.cfg.Engine
	defer run.close()
	run.loadPreferences(ctx)
	if r.cfg.Model == "" {
		return run.fallback(ctx, noticeOffline)
	}
	if req.ModelDisabled {
		return run.fallback(ctx, noticeBudget)
	}

	run.emit(Event{EventStart, StartData{Model: r.ModelName(), PromptVersion: PromptVersion}})
	token, release := r.tools.register(ctx, run, r.cfg.Deadline+toolTimeout)
	defer release()

	reply, err := r.call(ctx, r.request(req, token, run.snapshot()))
	// Accepted picks or a clarify decision, reached through the tool server,
	// are the run's answer whatever the engine reports or however it fails.
	switch {
	case err != nil && ctx.Err() != nil:
		if run.settled() {
			return run.outcome()
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			run.emit(Event{EventError, ErrorData{Code: "timeout", Message: "The assistant took too long. Please try again."}})
		}
		return run.fail()
	case err != nil:
		// The engine may have spent tokens before it failed, and nothing says
		// how many, so the run is charged its whole share of the budget.
		run.addUsage(llm.Usage{InputTokens: MaxRunTokens})
		slog.Warn("assistant engine call failed", "engine", r.cfg.Engine, "error", err)
		if run.settled() {
			return run.outcome()
		}
		return run.finishGrounded(ctx, noticeOffline, "")
	}
	run.addUsage(llm.Usage{InputTokens: max(reply.Usage.InputTokens, 0), OutputTokens: max(reply.Usage.OutputTokens, 0)})
	run.setTiming(Timing{ModelCalls: max(reply.ModelCalls, 0), ModelMS: max(reply.ModelMS, 0)})
	if run.settled() {
		return run.outcome()
	}
	switch reply.Kind {
	case engineKindText:
		return run.finishText(ctx, cleanText(reply.Text, 600))
	case engineKindError:
		notice := noticeOffline
		if reply.ErrorCode == "rate_limited" {
			notice = noticeBusy
		}
		return run.finishGrounded(ctx, notice, "")
	default:
		// gave_up, or picks or an ending the tool server never recorded.
		return run.finishGrounded(ctx, noticeSteps, cleanText(reply.Text, 600))
	}
}

// request builds what the engine receives: the same dated instructions,
// preference snapshot and trimmed history the Go loop sends, the nudges, and
// the caps.
func (r *RemoteRunner) request(req Request, token, snapshot string) engineRequest {
	conversation := r.agent.conversation(req.Turns, snapshot)
	messages := make([]engineMessage, 0, len(conversation))
	for _, m := range conversation {
		messages = append(messages, engineMessage{Role: m.Role, Content: m.Content})
	}
	return engineRequest{
		Messages: messages,
		Nudges:   engineNudges{Finish: finishNudge, Search: searchNudge},
		Limits: engineLimits{
			MaxModelCalls: maxModelCalls, MaxToolCallsPerTurn: maxToolCallsPerTurn,
			MaxToolCallsPerRun: maxToolCallsPerRun, MaxRunTokens: MaxRunTokens,
			MaxUngroundedReply: maxUngroundedReply,
		},
		Model:      engineModel{Temperature: r.cfg.Temperature, MaxTokens: r.cfg.MaxTokens},
		Tools:      engineTools{URL: r.cfg.ToolsURL, Token: token},
		DeadlineMS: int(r.cfg.Deadline.Milliseconds()),
	}
}

func (r *RemoteRunner) call(ctx context.Context, body engineRequest) (engineReply, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return engineReply{}, fmt.Errorf("encode engine request: %w", err)
	}
	// A little past the engine's own deadline, so the engine reports a cap
	// before Go gives up on it.
	callCtx, cancel := context.WithTimeout(ctx, r.cfg.Deadline+2*time.Second)
	defer cancel()
	httpReq, err := http.NewRequestWithContext(callCtx, http.MethodPost, r.cfg.EngineURL, bytes.NewReader(payload))
	if err != nil {
		return engineReply{}, fmt.Errorf("build engine request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	// traceparent lets the engine's spans join the run's trace. It carries
	// only trace and span IDs.
	propagation.TraceContext{}.Inject(callCtx, propagation.HeaderCarrier(httpReq.Header))
	resp, err := r.client.Do(httpReq)
	if err != nil {
		return engineReply{}, fmt.Errorf("call engine: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxEngineReply+1))
	if err != nil {
		return engineReply{}, fmt.Errorf("read engine reply: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return engineReply{}, fmt.Errorf("engine returned HTTP %d", resp.StatusCode)
	}
	if len(raw) > maxEngineReply {
		return engineReply{}, fmt.Errorf("engine reply over %d bytes", maxEngineReply)
	}
	var reply engineReply
	if err := json.Unmarshal(raw, &reply); err != nil {
		return engineReply{}, fmt.Errorf("decode engine reply: %w", err)
	}
	switch reply.Kind {
	case engineKindPicks, engineKindText, engineKindGaveUp, engineKindError, engineKindEnded:
		return reply, nil
	}
	return engineReply{}, fmt.Errorf("engine reply has unknown kind %q", cleanText(reply.Kind, 40))
}
