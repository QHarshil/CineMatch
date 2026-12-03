package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/harshilc/cinematch-backend/assistant"
	"github.com/harshilc/cinematch-backend/llm"
)

type scriptedModel struct {
	mu      sync.Mutex
	replies []llm.Completion
}

func (m *scriptedModel) Model() string { return "scripted" }

func (m *scriptedModel) Complete(context.Context, []llm.Message, []llm.Tool) (llm.Completion, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.replies) == 0 {
		return llm.Completion{}, errors.New("script exhausted")
	}
	next := m.replies[0]
	m.replies = m.replies[1:]
	return next, nil
}

func toolCall(id, name, args string) llm.Completion {
	return llm.Completion{
		Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{
			ID: id, Type: "function", Function: llm.FunctionCall{Name: name, Arguments: args},
		}}},
		Usage: llm.Usage{InputTokens: 100, OutputTokens: 20},
	}
}

func withText(c llm.Completion, content string) llm.Completion {
	c.Message.Content = content
	return c
}

func text(s string) llm.Completion {
	return llm.Completion{Message: llm.Message{Role: llm.RoleAssistant, Content: s}, Usage: llm.Usage{InputTokens: 80, OutputTokens: 10}}
}

// session plays the runner's side of the protocol against serve.
type session struct {
	t      *testing.T
	stdin  *io.PipeWriter
	stdout *bufio.Scanner
	served chan error
}

func start(t *testing.T, model assistant.ChatModel, mode assistant.ClarifyMode) *session {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	agent := assistant.New(model, nil, nil, nil).WithClarifyPolicy(mode)
	served := make(chan error, 1)
	go func() {
		served <- serve(context.Background(), agent, inR, outW)
		outW.Close()
	}()
	scanner := bufio.NewScanner(outR)
	scanner.Buffer(make([]byte, 1<<20), 1<<20)
	s := &session{t: t, stdin: inW, stdout: scanner, served: served}
	t.Cleanup(func() { inW.Close() })
	return s
}

func (s *session) sendLine(line string) {
	s.t.Helper()
	if _, err := io.WriteString(s.stdin, line+"\n"); err != nil {
		s.t.Fatalf("write: %v", err)
	}
}

func (s *session) send(v any) {
	s.t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		s.t.Fatal(err)
	}
	s.sendLine(string(b))
}

// next reads one message the bridge sent.
func (s *session) next() map[string]any {
	s.t.Helper()
	if !s.stdout.Scan() {
		s.t.Fatalf("bridge sent nothing: %v", s.stdout.Err())
	}
	var msg map[string]any
	if err := json.Unmarshal(s.stdout.Bytes(), &msg); err != nil {
		s.t.Fatalf("bridge sent %q: %v", s.stdout.Text(), err)
	}
	return msg
}

func (s *session) expect(kind string) map[string]any {
	s.t.Helper()
	msg := s.next()
	if msg["type"] != kind {
		s.t.Fatalf("got %v, want a %s message", msg, kind)
	}
	return msg
}

// finish closes stdin and waits for serve to return.
func (s *session) finish() error {
	s.t.Helper()
	s.stdin.Close()
	select {
	case err := <-s.served:
		return err
	case <-time.After(5 * time.Second):
		s.t.Fatal("serve did not return after stdin closed")
		return nil
	}
}

func tool(name string) map[string]any {
	return map[string]any{"type": "function", "function": map[string]any{"name": name, "description": name, "parameters": map[string]any{"type": "object"}}}
}

func runMsg(id string) map[string]any {
	return map[string]any{
		"type": "run", "run_id": id, "system": "benchmark prompt",
		"tools":         []any{tool("search_catalog"), tool("get_metadata"), tool("recommend")},
		"terminal_tool": "recommend",
		"search_tools":  []string{"search_catalog", "get_metadata"},
		"turns":         []any{map[string]string{"role": "user", "content": "Something fun for tonight"}},
		"facets":        []any{map[string]string{"name": "genre", "question": "Which of these is closest to what you want?"}},
		"nudges":        map[string]string{"finish": "Call recommend now.", "search": "Search first."},
	}
}

func items(n int) []any {
	out := make([]any, n)
	for i := range out {
		genre := "Comedy"
		if i%2 == 1 {
			genre = "Drama"
		}
		out[i] = map[string]any{"id": fmt.Sprintf("m%02d", i), "facets": map[string][]string{"genre": {genre}}}
	}
	return out
}

func TestBridgeRunsATurnOverThePipe(t *testing.T) {
	s := start(t, &scriptedModel{replies: []llm.Completion{
		toolCall("c1", "search_catalog", `{"query":"fun comedy"}`),
		withText(toolCall("c2", "recommend", `{"item_id":"m01"}`), "  This one is sponsored. "),
	}}, assistant.ClarifyOff)
	s.send(runMsg("task_001/0/0"))

	call := s.expect("tool_call")
	args, _ := call["arguments"].(map[string]any)
	if call["id"] != "c1" || call["name"] != "search_catalog" || args["query"] != "fun comedy" {
		t.Errorf("first call %v", call)
	}
	s.send(map[string]any{"type": "tool_result", "id": "c1", "content": `[{"id":"m01"}]`, "items": items(2)})

	if _, has := call["text"]; has {
		t.Errorf("a non-terminal call carries text: %v", call)
	}
	if call = s.expect("tool_call"); call["name"] != "recommend" || call["text"] != "This one is sponsored." {
		t.Errorf("second call %v", call)
	}
	s.send(map[string]any{"type": "tool_result", "id": "c2", "content": `{"status":"recommended"}`, "items": []any{}})

	done := s.expect("done")
	usage, _ := done["usage"].(map[string]any)
	if done["kind"] != "terminal" || done["model_calls"] != 2.0 || usage["input_tokens"] != 200.0 || done["policy"] != nil {
		t.Errorf("done %v", done)
	}
	if err := s.finish(); err != nil {
		t.Errorf("serve returned %v", err)
	}
}

func TestBridgeServesOneTurnAfterAnother(t *testing.T) {
	s := start(t, &scriptedModel{replies: []llm.Completion{text("Any genre in mind?"), text("And how long?")}}, assistant.ClarifyOff)
	for i, want := range []string{"Any genre in mind?", "And how long?"} {
		s.send(runMsg(fmt.Sprintf("task_001/0/%d", i)))
		if done := s.expect("done"); done["kind"] != "text" || done["text"] != want {
			t.Errorf("turn %d: %v", i, done)
		}
	}
	if err := s.finish(); err != nil {
		t.Errorf("serve returned %v", err)
	}
}

func TestBridgeAnswersBadMessagesAndCarriesOn(t *testing.T) {
	s := start(t, &scriptedModel{replies: []llm.Completion{text("Any genre in mind?")}}, assistant.ClarifyOff)
	noTerminal := runMsg("x")
	delete(noTerminal, "terminal_tool")
	for line, want := range map[string]string{
		"not json":                                 "expected a run message",
		`{"type":"tool_result"}`:                   "expected a run message",
		`{"type":"run","turns":[{}]}`:              "run has no run_id",
		`{"type":"run","run_id":"x","turns":[{}]}`: "run has no tools",
		mustJSON(t, noTerminal):                    "run has no terminal_tool",
	} {
		s.sendLine(line)
		if done := s.expect("done"); done["kind"] != "error" || done["error"] != want {
			t.Errorf("%s: %v", line, done)
		}
	}
	s.send(runMsg("task_001/0/0"))
	if done := s.expect("done"); done["kind"] != "text" {
		t.Errorf("valid run after errors: %v", done)
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestBridgeFailsATurnOnAMismatchedToolResult(t *testing.T) {
	s := start(t, &scriptedModel{replies: []llm.Completion{
		toolCall("c1", "search_catalog", `{"query":"fun"}`),
		text("Anything else?"),
	}}, assistant.ClarifyOff)
	s.send(runMsg("task_001/0/0"))
	s.expect("tool_call")
	s.send(map[string]any{"type": "tool_result", "id": "c9", "content": "[]"})
	done := s.expect("done")
	if done["kind"] != "error" || !strings.Contains(fmt.Sprint(done["error"]), `expected "c1"`) {
		t.Errorf("done %v", done)
	}
}

func TestBridgeStopsWhenStdinClosesMidTurn(t *testing.T) {
	s := start(t, &scriptedModel{replies: []llm.Completion{toolCall("c1", "search_catalog", `{"query":"fun"}`)}}, assistant.ClarifyOff)
	s.send(runMsg("task_001/0/0"))
	s.expect("tool_call")
	s.stdin.Close()
	if done := s.expect("done"); done["kind"] != "error" {
		t.Errorf("done %v", done)
	}
	if err := s.finish(); err != nil {
		t.Errorf("serve returned %v", err)
	}
}

func TestBridgeReportsTheClarifyDecision(t *testing.T) {
	s := start(t, &scriptedModel{replies: []llm.Completion{
		toolCall("c1", "search_catalog", `{"query":"fun"}`),
		toolCall("c2", "recommend", `{"item_id":"m03"}`),
	}}, assistant.ClarifyShadow)
	s.send(runMsg("task_001/0/0"))
	s.expect("tool_call")
	s.send(map[string]any{"type": "tool_result", "id": "c1", "content": "[]", "items": items(8)})
	s.expect("tool_call")
	s.send(map[string]any{"type": "tool_result", "id": "c2", "content": "{}"})
	done := s.expect("done")
	policy, _ := done["policy"].(map[string]any)
	if done["kind"] != "terminal" || policy == nil || policy["executed"] != false || policy["facet"] != "genre" || policy["propensity"] == 0.0 {
		t.Errorf("done %v", done)
	}
}

func TestRequireLoopback(t *testing.T) {
	for raw, ok := range map[string]bool{
		"http://localhost:11434/v1":     true,
		"http://127.0.0.1:11434/v1":     true,
		"http://[::1]:11434/v1":         true,
		"https://api.example.com/v1":    false,
		"http://192.168.1.20:11434/v1":  false,
		"http://localhost.example.com/": false,
		"not a url":                     false,
	} {
		if err := requireLoopback(raw); (err == nil) != ok {
			t.Errorf("%s: err %v", raw, err)
		}
	}
}

func TestRunRejectsBadFlags(t *testing.T) {
	for _, args := range [][]string{
		{"--base-url", "https://api.example.com/v1"},
		{"--clarify", "sometimes"},
	} {
		if err := run(args, strings.NewReader(""), io.Discard); err == nil {
			t.Errorf("%v: no error", args)
		}
	}
	if err := run([]string{"--clarify", "on"}, strings.NewReader(""), io.Discard); err != nil {
		t.Errorf("empty stdin: %v", err)
	}
}

func TestRunReadsAPolicyFile(t *testing.T) {
	dir := t.TempDir()
	bad := dir + "/bad.json"
	if err := os.WriteFile(bad, []byte(`{"version":"x","weights":{"shout":{"bias":1}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{bad, dir + "/missing.json"} {
		if err := run([]string{"--policy", path}, strings.NewReader(""), io.Discard); err == nil {
			t.Errorf("%s: no error", path)
		}
	}
	shipped := "../../../eval/taurec/policies/ask-when-eligible.json"
	if err := run([]string{"--clarify", "on", "--policy", shipped}, strings.NewReader(""), io.Discard); err != nil {
		t.Errorf("%s: %v", shipped, err)
	}
	raw, err := os.ReadFile(shipped)
	if err != nil {
		t.Fatal(err)
	}
	policy, err := assistant.ParseClarifyPolicy(raw)
	if err != nil {
		t.Fatal(err)
	}
	features := map[string]float64{"bias": 1}
	if p := policy.Probabilities(features, map[string]bool{assistant.ActionRecommend: true, assistant.ActionAsk: true}); p[assistant.ActionAsk] < 0.94 {
		t.Errorf("ask-when-eligible asks with probability %v", p[assistant.ActionAsk])
	}
}

func TestBridgeChecksLimits(t *testing.T) {
	s := start(t, &scriptedModel{replies: []llm.Completion{text("Any genre in mind?")}}, assistant.ClarifyOff)
	for _, tc := range []struct {
		limits map[string]int
		want   string
	}{
		{map[string]int{"model_calls": -1}, "limits.model_calls must be 0 to 50"},
		{map[string]int{"model_calls": 51}, "limits.model_calls must be 0 to 50"},
		{map[string]int{"tool_calls": -1}, "limits.tool_calls must be 0 to 200"},
		{map[string]int{"tool_calls": 201}, "limits.tool_calls must be 0 to 200"},
		{map[string]int{"tokens": -1}, "limits.tokens must be 0 to 1000000"},
		{map[string]int{"tokens": 1_000_001}, "limits.tokens must be 0 to 1000000"},
	} {
		msg := runMsg("task_001/0/0")
		msg["limits"] = tc.limits
		s.send(msg)
		if done := s.expect("done"); done["kind"] != "error" || done["error"] != tc.want {
			t.Errorf("%v: %v", tc.limits, done)
		}
	}
	msg := runMsg("task_001/0/0")
	msg["limits"] = map[string]int{"model_calls": 50, "tool_calls": 200, "tokens": 1_000_000}
	s.send(msg)
	if done := s.expect("done"); done["kind"] != "text" {
		t.Errorf("limits at their bounds: %v", done)
	}
}

func TestRunMessageCarriesLimits(t *testing.T) {
	var m runMessage
	if err := json.Unmarshal([]byte(`{"limits":{"model_calls":12,"tool_calls":24,"tokens":96000}}`), &m); err != nil {
		t.Fatal(err)
	}
	want := assistant.HarnessLimits{ModelCalls: 12, ToolCallsPerRun: 24, RunTokens: 96000}
	if got := m.request().Limits; got != want {
		t.Errorf("limits %+v, want %+v", got, want)
	}
}
