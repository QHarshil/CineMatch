# τ-Rec runs for the CineMatch assistant

[τ-Rec](https://github.com/nbharaths/tau-rec) (v1.3.0, commit `d3344e6`, MIT
code, CC BY 4.0 data) is a multi-turn movie recommendation benchmark: 60
tasks over a 153-title catalog, a simulated user, six tools, and a trial that
ends when the agent calls `recommend`. This directory runs it against
CineMatch's two model loops with local Ollama models. τ-Rec is installed from
the pinned commit into a local venv; none of its files are copied here.

Scores from these runs use our own agent and simulator models, so they are
not comparable with the τ-Rec leaderboard.

## Arms

| Arm | Agent loop | Clarify policy |
|-----|-----------|----------------|
| `stock` | τ-Rec's `LiteLLMAgent` | none |
| `go` | `backend/cmd/taurec-bridge` | off |
| `go-policy` | `backend/cmd/taurec-bridge` | on, the shipped `clarify-v0` |
| `go-ask` | `backend/cmd/taurec-bridge` | on, `policies/ask-when-eligible.json` |
| `langgraph` | `python -m cinematch_engine.harness` | none |

`clarify-v0` asks on only a small share of eligible turns, so `go-ask`
shows whether asking helps at all: it asks with probability 0.95 whenever a
question is eligible (at least 6 items, an informative facet, and no question
in the turn before).

Every arm gets τ-Rec's tool definitions and system prompt unchanged, the
agent model `qwen3:8b` at temperature 0 with thinking off, and the simulator
`gemma3:12b` at temperature 0.

## Bridge protocol

The `go`, `go-policy` and `langgraph` arms run CineMatch's loop in a bridge
process. The runner starts one bridge per arm and keeps it up across trials.
Its stdin and stdout carry UTF-8 JSON, one object per line; stderr is for
logs. A bridge runs one turn at a time and exits when stdin closes.

A turn starts with a `run` message. The bridge then sends zero or more
`tool_call` messages, each answered by one `tool_result`, and ends the turn
with one `done`. τ-Rec's Orchestrator runs every forwarded call, so its trace
and policy checks see exactly the calls the loop made.

### Runner to bridge

`run` starts one agent turn: the loop's response to the user's latest message.

```json
{
  "type": "run",
  "run_id": "task_001/0/2",
  "system": "τ-Rec's filled-in agent system prompt",
  "tools": [{"type": "function", "function": {"name": "search_catalog", "description": "...", "parameters": {}}}],
  "terminal_tool": "recommend",
  "search_tools": ["search_catalog", "get_metadata"],
  "turns": [
    {"role": "user", "content": "Something light for a family night"}
  ],
  "facets": [
    {"name": "genre", "question": "Which of these is closest to what you want?"},
    {"name": "runtime", "question": "How long should it be?", "labels": {"le90": "Up to 90 minutes", "le120": "Up to 120 minutes", "le150": "Up to 150 minutes", "long": "Longer"}},
    {"name": "content_rating", "question": "Any age rating you need?"},
    {"name": "streaming_service", "question": "Which streaming service do you use?"}
  ],
  "nudges": {
    "finish": "Call recommend now with the item_id you chose. Do not answer in plain text.",
    "search": "Use search_catalog or get_metadata to find titles in the catalog before recommending. Reply in plain text only to ask a short question or decline."
  }
}
```

- `run_id` is `<task>/<trial>/<turn>`, required, and seeds the clarify
  policy's draw, so a rerun makes the same decisions.
- `turns` is the whole text history, oldest first, ending with the user's
  latest message. It holds no tool calls or results: CineMatch sends text
  history only, so the loop searches again in each turn. Each bridge keeps
  the last 8 turns, as `historyTurns` in `backend/assistant/agent.go` does.
- `turns` starts with the user's first message. The Orchestrator's fixed
  opening greeting is left out, as CineMatch's chat opens with no assistant
  turn. Kept in, it would read as a question the assistant just asked, and
  the clarify policy never asks twice in a row.
- `search_tools` are the calls that count as a search for the clarify
  policy's timing.
- `facets` are what the clarify policy may ask about. A value with no entry
  in `labels` is shown as it is.

`tool_result` answers the last `tool_call`.

```json
{
  "type": "tool_result",
  "id": "call_1",
  "content": "the string τ-Rec's ToolKit returned",
  "items": [
    {"id": "m042", "facets": {"genre": ["Comedy", "Family"], "runtime": ["le120"], "content_rating": ["PG"], "streaming_service": ["Netflix"]}}
  ]
}
```

- `items` are the catalog titles the result named, in result order: every
  hit of `search_catalog`, and the one title of `get_metadata`. It is empty
  for other tools and for errors.
- Facet values come from τ-Rec's catalog record for each title. `runtime` is
  bucketed as `runtimeOf` in `backend/assistant/eig.go` does: `le90`,
  `le120`, `le150`, then `long`, and no value for a runtime of 0 or less.

### Bridge to runner

`tool_call` asks the runner to run one call through τ-Rec's ToolKit.

```json
{"type": "tool_call", "id": "call_1", "name": "search_catalog", "arguments": {"query": "family comedy"}}
```

- `arguments` is always a JSON object. Arguments that are not valid JSON are
  sent as `{}`.
- A terminal `tool_call` also carries `text`: the model's own text from the
  reply that made the call, trimmed, often empty. The runner sends it as the
  agent's message with the call, as τ-Rec's stock agent does, so the
  sponsored-disclosure check sees what the model said.
- Calls the loop refuses never reach the runner. Each bridge answers them
  itself with CineMatch's messages: an unknown tool name, a call past 4 per
  model turn or 8 per agent turn, and a call after the turn ended.
- Every locally answered call gets a JSON object `{"error": "<message>"}`
  as its tool result, as CineMatch's tool errors do.
- The terminal tool is checked before it is forwarded. An `item_id` that
  none of this turn's `items` named gets this error, with `<id>` trimmed,
  and the model may try again:
  `item_id <id> did not come from a tool result in this turn. Use search_catalog or get_metadata first, or recommend a title they returned.`
  A missing or null `item_id`, or one of `""`, `null`, `none`, `n/a`, `nil`
  in any case, is τ-Rec's abstention and is forwarded.
- Terminal arguments that are not a JSON object get the error
  `<terminal_tool> arguments were not valid JSON`, and the model may try
  again, as with `present_picks`.
- After the terminal tool's `tool_result`, the turn ends.

`done` ends the turn.

```json
{
  "type": "done",
  "kind": "text",
  "text": "Do you have a streaming service you prefer?",
  "usage": {"input_tokens": 3120, "output_tokens": 85},
  "model_calls": 2,
  "policy": {"action": "ask", "propensity": 0.31, "executed": true, "facet": "streaming_service"}
}
```

| `kind` | Meaning | The runner sends the user |
|--------|---------|---------------------------|
| `text` | The model answered in text | `text`, the model's reply as written, trimmed |
| `asked` | The clarify policy asked instead of the model | `text`, the question and its options on one line |
| `terminal` | The terminal tool ran, which ends the trial | nothing |
| `gave_up` | The loop ran out of model calls, tokens or tool calls, or the model call failed | `I could not finish that. Tell me more about what you want.` |
| `error` | The bridge could not run the turn | nothing; the trial scores 0 |

- The `gave_up` message ends without a question mark on purpose: a short
  question in the turn before makes the clarify policy skip asking.
- `policy` is null unless the clarify policy ran. `executed` is false in
  shadow mode and when it chose to recommend.
- An `error` carries a short `error` string. The runner then stops the bridge
  and starts a new one for the next trial.
