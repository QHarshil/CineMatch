package assistant

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/harshilc/cinematch-backend/llm"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// ToolServer serves the assistant's tools over MCP to an engine running in
// another process. Each run is registered with a random bearer token that
// lives only as long as the run, and every call executes on that run's
// runState. A remote engine therefore gets the same grounding check, run cap
// and audit record as the Go loop, and can never act for another run or
// another person: the token, not anything the engine sends, picks the run.
type ToolServer struct {
	mu   sync.Mutex
	runs map[[sha256.Size]byte]*registeredRun

	handler http.Handler
}

// registeredRun is a run the remote engine may call tools on.
type registeredRun struct {
	run *runState
	// ctx is the run's own context, so tool spans join the run's trace and
	// tools stop when the run is cancelled.
	ctx     context.Context
	expires time.Time

	mu         sync.Mutex
	calls      int
	picksCalls int
	// clarifyChecked is set on the first round that searched, when the Go
	// loop runs the clarify policy.
	clarifyChecked bool
}

// nextCallID numbers calls in arrival order. Go assigns the IDs shown in the
// trace, so nothing the engine sends reaches the person's stream unchecked.
func (r *registeredRun) nextCallID(tool string) (id string, traced bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	if tool == toolPresentPicks {
		r.picksCalls++
		// present_picks is not under the run's tool cap, so only the first few
		// calls are traced. That bounds spans per run, as in the Go loop.
		return fmt.Sprintf("r%d", r.calls), r.picksCalls <= maxToolCallsPerTurn
	}
	return fmt.Sprintf("r%d", r.calls), true
}

// roundReply answers POST /round.
type roundReply struct {
	// End means the run has ended and the engine must stop: the clarify
	// policy asked a question or showed a slate, or the run finished.
	End bool `json:"end"`
	// Grounded reports whether tools have returned titles, which decides the
	// nudge when the model next answers in text.
	Grounded bool `json:"grounded"`
}

// checkRound is called by the engine after each model turn that called tools,
// the point where the Go loop runs the clarify policy. The policy runs on the
// first round that searched and never again, as in the Go loop.
func (r *registeredRun) checkRound() roundReply {
	r.mu.Lock()
	check := !r.clarifyChecked && r.run.searched()
	if check {
		r.clarifyChecked = true
	}
	r.mu.Unlock()
	if check {
		r.run.clarify(r.ctx)
	}
	return roundReply{End: r.run.finished(), Grounded: r.run.hasGrounded()}
}

const runInfoKey = "cinematch.run"

// NewToolServer builds the MCP server and its HTTP handler. Bind the handler
// to a loopback address only.
func NewToolServer() *ToolServer {
	t := &ToolServer{runs: map[[sha256.Size]byte]*registeredRun{}}
	server := mcp.NewServer(&mcp.Implementation{Name: "cinematch-tools", Version: PromptVersion}, nil)
	for _, def := range toolDefinitions {
		server.AddTool(&mcp.Tool{
			Name:        def.Function.Name,
			Description: def.Function.Description,
			// The raw schemas from toolDefinitions, so the engine sees exactly
			// what the Go loop offers, and lenient parsing (quoted numbers,
			// comma-separated genres) keeps working.
			InputSchema: def.Function.Parameters,
		}, t.callTool(def.Function.Name))
	}
	streamable := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{Stateless: true})
	mux := http.NewServeMux()
	mux.HandleFunc("POST /round", t.round)
	mux.Handle("/", streamable)
	t.handler = auth.RequireBearerToken(t.verify, nil)(mux)
	return t
}

// Handler serves MCP over streamable HTTP, and POST /round for the engine's
// round check. Both need the run's bearer token.
func (t *ToolServer) Handler() http.Handler { return t.handler }

func (t *ToolServer) round(w http.ResponseWriter, r *http.Request) {
	info := auth.TokenInfoFromContext(r.Context())
	if info == nil {
		http.Error(w, "no run for this token", http.StatusUnauthorized)
		return
	}
	reg, _ := info.Extra[runInfoKey].(*registeredRun)
	if reg == nil {
		http.Error(w, "no run for this token", http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(reg.checkRound())
}

// register makes a run callable with a fresh 256-bit token until release is
// called or ttl passes.
func (t *ToolServer) register(ctx context.Context, run *runState, ttl time.Duration) (token string, release func()) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		// crypto/rand does not fail on supported platforms; a run without a
		// token would be unreachable, never unauthenticated.
		panic(fmt.Sprintf("assistant: no randomness for a run token: %v", err))
	}
	token = base64.RawURLEncoding.EncodeToString(raw)
	key := sha256.Sum256([]byte(token))
	t.mu.Lock()
	t.runs[key] = &registeredRun{run: run, ctx: ctx, expires: time.Now().Add(ttl)}
	t.mu.Unlock()
	return token, func() {
		t.mu.Lock()
		delete(t.runs, key)
		t.mu.Unlock()
	}
}

// verify maps a bearer token to its run. Tokens are stored hashed, so the map
// lookup does not compare the secret itself.
func (t *ToolServer) verify(_ context.Context, token string, _ *http.Request) (*auth.TokenInfo, error) {
	key := sha256.Sum256([]byte(token))
	t.mu.Lock()
	reg, ok := t.runs[key]
	t.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("unknown run token: %w", auth.ErrInvalidToken)
	}
	return &auth.TokenInfo{Expiration: reg.expires, Extra: map[string]any{runInfoKey: reg}}, nil
}

func (t *ToolServer) callTool(name string) mcp.ToolHandler {
	return func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		reg := runFromRequest(req)
		if reg == nil {
			return nil, fmt.Errorf("no run for this token")
		}
		arguments := "{}"
		if len(req.Params.Arguments) > 0 {
			arguments = string(req.Params.Arguments)
		}
		id, traced := reg.nextCallID(name)
		call := llm.ToolCall{ID: id, Type: "function", Function: llm.FunctionCall{Name: name, Arguments: arguments}}
		if name == toolPresentPicks {
			done, problem := reg.run.presentPicks(reg.ctx, call, traced)
			if done {
				return textResult(encodeForModel(map[string]string{"status": "presented"}), false), nil
			}
			return textResult(problem, true), nil
		}
		result := reg.run.execute(reg.ctx, call)
		return textResult(result.content, result.err != ""), nil
	}
}

func runFromRequest(req *mcp.CallToolRequest) *registeredRun {
	if req.Extra == nil || req.Extra.TokenInfo == nil {
		return nil
	}
	reg, _ := req.Extra.TokenInfo.Extra[runInfoKey].(*registeredRun)
	return reg
}

func textResult(content string, isError bool) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: content}}, IsError: isError}
}
