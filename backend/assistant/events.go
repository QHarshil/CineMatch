package assistant

import (
	"encoding/json"

	"github.com/harshilc/cinematch-backend/db"
	"github.com/harshilc/cinematch-backend/llm"
)

// Event types streamed to the client as server-sent events.
const (
	EventStart      = "start"
	EventToolCall   = "tool_call"
	EventToolResult = "tool_result"
	EventPicks      = "picks"
	EventMessage    = "message"
	EventPreference = "preference"
	EventClarify    = "clarify"
	EventDone       = "done"
	EventError      = "error"
)

// Run statuses, stored in assistant_runs.status.
const (
	StatusPicks    = "picks"    // the model presented grounded titles
	StatusAnswered = "answered" // the model replied in text (a question or a decline)
	StatusFallback = "fallback" // search results served without the model's final answer
	StatusError    = "error"    // nothing could be returned
)

// Event is one streamed update. Data is JSON-encoded as the SSE payload.
type Event struct {
	Type string
	Data any
}

// Emitter receives events as the run progresses.
type Emitter func(Event)

// StartData opens the stream.
type StartData struct {
	Model         string `json:"model"`
	PromptVersion string `json:"prompt_version"`
}

// ToolCallData announces a tool call before it runs, with a readable label,
// so the person sees what the agent is doing as it does it.
type ToolCallData struct {
	ID    string          `json:"id"`
	Tool  string          `json:"tool"`
	Label string          `json:"label"`
	Args  json.RawMessage `json:"args"`
}

// ToolResultData reports what a tool returned.
type ToolResultData struct {
	ID        string   `json:"id"`
	Tool      string   `json:"tool"`
	Count     int      `json:"count"`
	LatencyMS int      `json:"latency_ms"`
	Retrieval string   `json:"retrieval,omitempty"`
	Titles    []string `json:"titles,omitempty"`
	Error     string   `json:"error,omitempty"`
}

// Pick is one recommended title. Similarity is the retrieval score behind it
// when one exists; the UI shows it as a confidence signal.
type Pick struct {
	Movie      db.Movie `json:"movie"`
	Reason     string   `json:"reason"`
	Similarity *float64 `json:"similarity,omitempty"`
	Source     string   `json:"source"`
}

// PicksData carries the final recommendations.
type PicksData struct {
	Message string `json:"message"`
	Picks   []Pick `json:"picks"`
	// Dropped counts picks rejected because no tool returned them.
	Dropped int `json:"dropped"`
}

// MessageData carries a text reply: a clarifying question, a decline, or a
// notice that results came from the fallback path.
type MessageData struct {
	Text string `json:"text"`
}

// PreferenceData reports a facet the run saved, so the person can see what
// the assistant learned and delete it. Label is built from the vocabulary
// and catalog titles, never from model text.
type PreferenceData struct {
	ID       string `json:"id"`
	Facet    string `json:"facet"`
	Value    string `json:"value,omitempty"`
	MovieID  string `json:"movie_id,omitempty"`
	Label    string `json:"label"`
	Polarity string `json:"polarity"`
	Strength string `json:"strength"`
	// Scope is "saved" or "session".
	Scope  string `json:"scope"`
	Source string `json:"source"`
	// Status is created, updated or unchanged.
	Status string `json:"status"`
}

// ClarifyData is a question the clarify policy asks instead of recommending.
// The question and options come from Go templates and the vocabulary. A
// message event with the same question follows, for clients that do not show
// options.
type ClarifyData struct {
	Facet    string          `json:"facet"`
	Question string          `json:"question"`
	Options  []clarifyOption `json:"options"`
}

// ErrorData reports a failure the client should display.
type ErrorData struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// StepRecord is the audit entry for one tool call.
type StepRecord struct {
	Tool        string          `json:"tool"`
	Args        json.RawMessage `json:"args"`
	ResultCount int             `json:"result_count"`
	LatencyMS   int             `json:"latency_ms"`
	Error       string          `json:"error,omitempty"`
}

// Outcome summarizes a run for the audit log and the done event.
type Outcome struct {
	Status            string
	Message           string
	Picks             []Pick
	Steps             []StepRecord
	UngroundedDropped int
	// OutputBlocked is set when a reply was replaced because it repeated the
	// system instructions.
	OutputBlocked bool
	Usage         llm.Usage
	Model         string
	// Engine is the loop that drove the model: EngineGo or a remote engine.
	Engine string
	Timing Timing
	// Policy is the clarify decision, when the policy ran.
	Policy *PolicyDecision
}

// Timing is where a run's model time went. Tool time is the sum of the
// steps' latencies, so it is not repeated here.
type Timing struct {
	ModelCalls int
	ModelMS    int
}
