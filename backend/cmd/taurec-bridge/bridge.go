package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/harshilc/cinematch-backend/assistant"
	"github.com/harshilc/cinematch-backend/llm"
)

// maxLine bounds one protocol line. A τ-Rec search result is about 10 KB.
const maxLine = 8 << 20

// errLineTooLong is the one read error the bridge recovers from: the line is
// skipped and the next one read.
var errLineTooLong = fmt.Errorf("line is over the %d byte limit", maxLine)

// runMessage starts one agent turn.
type runMessage struct {
	Type         string                   `json:"type"`
	RunID        string                   `json:"run_id"`
	System       string                   `json:"system"`
	Tools        []llm.Tool               `json:"tools"`
	TerminalTool string                   `json:"terminal_tool"`
	SearchTools  []string                 `json:"search_tools"`
	Turns        []assistant.Turn         `json:"turns"`
	Facets       []assistant.HarnessFacet `json:"facets"`
	Nudges       struct {
		Finish string `json:"finish"`
		Search string `json:"search"`
	} `json:"nudges"`
	// Limits replaces CineMatch's caps for the turn; zero or absent keeps
	// the production value.
	Limits struct {
		ModelCalls int `json:"model_calls"`
		ToolCalls  int `json:"tool_calls"`
		Tokens     int `json:"tokens"`
	} `json:"limits"`
}

// Upper bounds on limits, so a typo cannot start a turn that runs for hours.
const (
	maxLimitModelCalls = 50
	maxLimitToolCalls  = 200
	maxLimitTokens     = 1_000_000
)

// problem returns why a run message cannot start a turn, or "".
func (m runMessage) problem() string {
	switch {
	case m.Type != "run":
		return "expected a run message"
	case m.RunID == "":
		return "run has no run_id"
	case len(m.Tools) == 0:
		return "run has no tools"
	case m.TerminalTool == "":
		return "run has no terminal_tool"
	case len(m.Turns) == 0:
		return "run has no turns"
	case m.Limits.ModelCalls < 0 || m.Limits.ModelCalls > maxLimitModelCalls:
		return fmt.Sprintf("limits.model_calls must be 0 to %d", maxLimitModelCalls)
	case m.Limits.ToolCalls < 0 || m.Limits.ToolCalls > maxLimitToolCalls:
		return fmt.Sprintf("limits.tool_calls must be 0 to %d", maxLimitToolCalls)
	case m.Limits.Tokens < 0 || m.Limits.Tokens > maxLimitTokens:
		return fmt.Sprintf("limits.tokens must be 0 to %d", maxLimitTokens)
	}
	return ""
}

func (m runMessage) request() assistant.HarnessRequest {
	return assistant.HarnessRequest{
		RunID: m.RunID, System: m.System, Tools: m.Tools, TerminalTool: m.TerminalTool,
		SearchTools: m.SearchTools, Turns: m.Turns, Facets: m.Facets,
		FinishNudge: m.Nudges.Finish, SearchNudge: m.Nudges.Search,
		Limits: assistant.HarnessLimits{
			ModelCalls: m.Limits.ModelCalls, ToolCallsPerRun: m.Limits.ToolCalls, RunTokens: m.Limits.Tokens,
		},
	}
}

type toolCallMessage struct {
	Type      string          `json:"type"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
	// Text is set on the terminal call only.
	Text *string `json:"text,omitempty"`
}

type toolResultMessage struct {
	Type    string                  `json:"type"`
	ID      string                  `json:"id"`
	Content string                  `json:"content"`
	Items   []assistant.HarnessItem `json:"items"`
}

type policyMessage struct {
	Action     string  `json:"action"`
	Propensity float64 `json:"propensity"`
	Executed   bool    `json:"executed"`
	Facet      string  `json:"facet"`
}

type doneMessage struct {
	Type       string         `json:"type"`
	Kind       string         `json:"kind"`
	Text       string         `json:"text"`
	Usage      llm.Usage      `json:"usage"`
	ModelCalls int            `json:"model_calls"`
	Policy     *policyMessage `json:"policy"`
	Error      string         `json:"error,omitempty"`
}

func doneFrom(out assistant.HarnessOutcome) doneMessage {
	d := doneMessage{Type: "done", Kind: out.Kind, Text: out.Text, Usage: out.Usage, ModelCalls: out.ModelCalls}
	if out.Policy != nil {
		d.Policy = &policyMessage{Action: out.Policy.Action, Propensity: out.Policy.Propensity, Executed: out.Policy.Executed, Facet: out.PolicyFacet}
	}
	if out.Err != nil {
		d.Error = out.Err.Error()
	}
	return d
}

func failed(problem string) doneMessage {
	return doneMessage{Type: "done", Kind: assistant.HarnessError, Error: problem}
}

// conn reads and writes one JSON object per line.
type conn struct {
	in  *bufio.Reader
	out io.Writer
	// closed is set once stdin has ended, so serve stops after the turn.
	closed bool
}

// read returns the next non-blank line, or io.EOF once stdin has ended.
func (c *conn) read() ([]byte, error) {
	for {
		line, err := c.in.ReadBytes('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}
		if errors.Is(err, io.EOF) {
			c.closed = true
		}
		if len(line) > maxLine {
			return nil, errLineTooLong
		}
		if line = bytes.TrimSpace(line); len(line) > 0 {
			return line, nil
		}
		if c.closed {
			return nil, io.EOF
		}
	}
}

func (c *conn) write(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = c.out.Write(append(b, '\n'))
	return err
}

// pipeTools forwards the loop's tool calls to the runner and waits for each
// result.
type pipeTools struct{ conn *conn }

func (p *pipeTools) Call(_ context.Context, call assistant.HarnessCall) (assistant.HarnessResult, error) {
	request := toolCallMessage{Type: "tool_call", ID: call.ID, Name: call.Name, Arguments: call.Arguments}
	if call.Terminal {
		request.Text = &call.Text
	}
	if err := p.conn.write(request); err != nil {
		return assistant.HarnessResult{}, err
	}
	line, err := p.conn.read()
	if err != nil {
		return assistant.HarnessResult{}, fmt.Errorf("reading tool_result: %w", err)
	}
	var msg toolResultMessage
	if err := json.Unmarshal(line, &msg); err != nil || msg.Type != "tool_result" {
		return assistant.HarnessResult{}, errors.New("expected a tool_result message")
	}
	if msg.ID != call.ID {
		return assistant.HarnessResult{}, fmt.Errorf("tool_result for %q, expected %q", msg.ID, call.ID)
	}
	return assistant.HarnessResult{Content: msg.Content, Items: msg.Items}, nil
}

// serve runs one turn per run message until stdin ends. A bad message gets a
// done error and the bridge waits for the next run.
func serve(ctx context.Context, agent *assistant.Agent, stdin io.Reader, stdout io.Writer) error {
	c := &conn{in: bufio.NewReaderSize(stdin, 64<<10), out: stdout}
	for {
		line, err := c.read()
		switch {
		case errors.Is(err, io.EOF):
			return nil
		case errors.Is(err, errLineTooLong):
			if err := c.write(failed(err.Error())); err != nil {
				return err
			}
			continue
		case err != nil:
			return err
		}
		var msg runMessage
		if err := json.Unmarshal(line, &msg); err != nil {
			msg = runMessage{}
		}
		if problem := msg.problem(); problem != "" {
			if err := c.write(failed(problem)); err != nil {
				return err
			}
			continue
		}
		out := agent.RunHarness(ctx, msg.request(), &pipeTools{conn: c})
		if err := c.write(doneFrom(out)); err != nil {
			return err
		}
		if c.closed {
			return nil
		}
	}
}
