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

| Arm | Agent loop | Clarify policy | Caps |
|-----|-----------|----------------|------|
| `stock` | τ-Rec's `LiteLLMAgent` | none | none |
| `go` | `backend/cmd/taurec-bridge` | off | benchmark |
| `go-prod` | `backend/cmd/taurec-bridge` | off | production |
| `go-policy` | `backend/cmd/taurec-bridge` | on, the shipped `clarify-v0` | benchmark |
| `go-ask` | `backend/cmd/taurec-bridge` | on, `policies/ask-when-eligible.json` | benchmark |
| `langgraph` | `python -m cinematch_engine.harness` | none | benchmark |

`clarify-v0` asks on only a small share of eligible turns, so `go-ask`
shows whether asking helps at all: it asks with probability 0.95 whenever a
question is eligible (at least 6 items, an informative facet, and no question
in the turn before).

CineMatch caps each turn at 5 model calls, 8 tool calls and 24,000 tokens,
which fits its own catalog tools. τ-Rec checks availability one title per
call, and qwen3:8b makes one call per reply, so in the smoke run most turns
under those caps ran out before `recommend` and gave up. τ-Rec's own agent
has no cap. The benchmark caps, 12 model calls, 24 tool calls and 96,000
tokens a turn, keep the arms comparable on the loop itself; `go-prod` keeps
the production caps to show what they cost.

Every arm gets τ-Rec's tool definitions and system prompt unchanged, the
agent model `qwen3:8b` at temperature 0 with thinking off, and the simulator
`gemma3:12b` at τ-Rec's temperature 1.0 with a seed per task and trial.

## Bridge protocol

Every arm but `stock` runs CineMatch's loop in a bridge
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
  },
  "limits": {"model_calls": 12, "tool_calls": 24, "tokens": 96000}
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
  in `labels` is shown as it is. A facet whose question opens an earlier
  assistant turn counts as answered: it is not asked again and counts as a
  known preference. In CineMatch an answered question becomes a saved
  preference that does the same, and a bridge keeps no preferences.
- `limits` replaces CineMatch's caps for the turn: model calls, tool calls,
  and input plus output tokens. A field that is 0 or absent keeps the
  production value (5, 8, 24,000). The bounds are 50, 200 and 1,000,000; a
  value outside them gets an error `done`.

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

## Running

### Setup

```sh
cd eval/taurec
./setup.sh
```

`setup.sh` clones τ-Rec at `d3344e6` into `vendor/` (gitignored), checks the
hash, and builds `.venv` on Python 3.13 with uv. τ-Rec's `uv.lock` constrains
its dependencies, and `requirements.txt` pins litellm 1.83.0 (the version in
that lock), pytest 9.0.3 and black 26.10.1. The go arms also need Go, and the
`langgraph` arm needs `langgraph-engine/.venv` (see
[`langgraph-engine/README.md`](../../langgraph-engine/README.md)).

### Ollama

Run two servers so both models stay loaded. With one server, loading
`gemma3:12b` evicts `qwen3:8b` every turn, because Ollama's scheduler
over-predicts gemma3 at 9.6 to 12.4 GB.

```sh
OLLAMA_HOST=127.0.0.1:11434 OLLAMA_CONTEXT_LENGTH=32768 \
  OLLAMA_FLASH_ATTENTION=1 OLLAMA_KV_CACHE_TYPE=q8_0 OLLAMA_KEEP_ALIVE=60m \
  ollama serve    # agent
OLLAMA_HOST=127.0.0.1:11435 OLLAMA_CONTEXT_LENGTH=8192 \
  OLLAMA_FLASH_ATTENTION=1 OLLAMA_KV_CACHE_TYPE=q8_0 OLLAMA_KEEP_ALIVE=30m \
  ollama serve    # simulator
ollama pull qwen3:8b
ollama pull gemma3:12b
```

Both servers read the same model store, so each model is pulled once. On a
24 GB Mac the two loaded models take about 15.5 GB (`qwen3:8b` 7.7 GB at
32768, `gemma3:12b` 7.8 GB at 8192), leaving 8 to 14% of memory free.

The context lengths come from these prompt sizes, counted by each model's
own tokenizer with prefill-only calls:

| Prompt part | Tokens |
|-------------|--------|
| qwen3: τ-Rec's system prompt and six tool definitions | 1,295 |
| qwen3: the largest `search_catalog` result (20 hits) | 2,665 |
| gemma3: the largest simulator system prompt | 503 |

- A bridge sends the last 8 text turns and this turn's tool results, and
  each model call in a turn resends the turn's earlier results. 32768 fits
  about eleven full-size searches in one prompt; availability and metadata
  results are under 300 tokens each.
- Under the production caps (`go-prod`: 8 calls and 24,000 tokens a turn) a
  prompt stays under about 24,000 tokens. Under the benchmark caps (24 calls
  and 96,000 tokens, summed over the turn's model calls) a turn of one
  full-size search per model call runs out of tokens after about eight, with
  a last prompt near 21,000.
- The stock agent keeps every tool result of the trial in its history, so it
  passes 32768 after about eleven full-size searches in one trial.
- The simulator sees text only: its prompt and at most 20 exchanges, well
  under 8192.

Ollama cuts a prompt that is over the context length to fit and does not
fail the call, so a run will not report it. Ollama 0.34 logs
`n_tokens = N, truncated = M` for every request, so check the server log for
a nonzero `truncated` after each run.

### Runs

Smoke run, 3 tasks and 1 trial:

```sh
.venv/bin/python run_cinematch.py --arm go --tasks 3 --trials 1
```

Full run, 60 tasks and 4 trials per arm:

```sh
for arm in stock go go-prod go-policy go-ask langgraph; do
  .venv/bin/python run_cinematch.py --arm "$arm" --tasks all --trials 4
done
```

| Flag | Default |
|------|---------|
| `--arm` | required: `stock`, `go`, `go-prod`, `go-policy`, `go-ask` or `langgraph` |
| `--tasks` | `all`; or a count from the first task; or ids such as `task_001,task_007` |
| `--trials` | `4` per task |
| `--out` | `results/<arm>-<time>` |
| `--agent-base-url` | `http://127.0.0.1:11434`. The bridges get it with `/v1` as `--base-url`. |
| `--simulator-base-url` | `http://127.0.0.1:11435` |
| `--policy` | the clarify weights file for `go-policy` or `go-ask`; refused on the other arms |
| `--bridge-command`, `--bridge-cwd` | replace the arm's bridge command line, split as a shell would |
| `--read-timeout` | `600` seconds to wait for each bridge message |
| `--no-preflight` | skip the check that each server lists its model |

Both URLs must be http on loopback with a port. The default bridge commands:

| Arm | Command | Directory | `limits` |
|-----|---------|-----------|----------|
| `go` | `go run ./cmd/taurec-bridge --clarify off` | `backend/` | benchmark |
| `go-prod` | `go run ./cmd/taurec-bridge --clarify off` | `backend/` | none |
| `go-policy` | `go run ./cmd/taurec-bridge --clarify on` | `backend/` | benchmark |
| `go-ask` | `go run ./cmd/taurec-bridge --clarify on --policy eval/taurec/policies/ask-when-eligible.json` | `backend/` | benchmark |
| `langgraph` | `langgraph-engine/.venv/bin/python -m cinematch_engine.harness` | `langgraph-engine/` | benchmark |

Paths are passed absolute, and each command ends with `--base-url`. The
benchmark `limits` are 12 model calls, 24 tool calls and 96,000 tokens a
turn, set once as `BRIDGE_LIMITS` in `run_cinematch.py`. `go-prod`'s run
messages carry no `limits`, so its bridge keeps the production caps.

The stock arm is τ-Rec's `LiteLLMAgent` on `ollama_chat/qwen3:8b` with
`reasoning_effort="none"`. litellm 1.83.0 maps any value other than `low`,
`medium` or `high` to `think: false` for `ollama_chat`
(`OllamaChatConfig.map_openai_params`) and sends it at the top level of
`/api/chat`. `UserSimulator.respond` takes no `api_base` or seed, so the
runner's subclass copies it and adds both. It keeps the upstream temperature
1.0, since the simulator is where trials of a task differ. The seed is the
first 4 bytes of `sha256("<task>/<trial>")`, masked to 31 bits: each trial gets
its own draws, and every arm gets the same seed for the same task and trial.
The seed makes reruns mostly repeatable, not exactly. Ollama reuses cached
prompt prefixes, and a different cache state changes the prefill arithmetic
slightly, which can flip one sampled token. In the smoke runs the same trial
repeated word for word in a later run 2 times out of 3; the third diverged
inside a simulator reply. Compare arms by where a trial first diverges and
from which side: a divergence that starts in a simulator reply says nothing
about the agent.

Before litellm or τ-Rec loads, the runner drops every environment variable
whose name contains `KEY`, `TOKEN`, `SECRET`, `PASSWORD` or `CREDENTIAL`. It
sets `LITELLM_LOCAL_MODEL_COST_MAP=True`, so importing litellm fetches
nothing, and `LITELLM_MODE=PRODUCTION`, because in its default mode that
import loads the repository's `.env` and puts the keys back. It never imports
`tau_rec.cli`, which loads `.env` too. The bridges inherit the scrubbed
environment.

### Results

Each run writes to its `--out` directory:

- `manifest.json`: arm, models, URLs, bridge command, `bridge_limits` (null
  for production caps), the clarify weights' hash, τ-Rec's data hashes and
  both commits. It is written before the first trial.
- `trials.jsonl`: one line per trial with its reward, constraint and policy
  results, stop reason, tool calls, recommendation, agent and simulator
  usage, clarify decisions, the bridge's turns and latency.
- `traces/<task>_trial<n>.json`: τ-Rec's full trace and its evaluation.
- `bridge.log`: the bridge's stderr.
- `summary.json`: pass^1, pass^2 and pass^4 with 95% BCa intervals over
  tasks, from τ-Rec's `pass_at_k`, `aggregate_pass_k` and `bootstrap_ci`, plus
  the failed trials and usage totals. pass^k is null when fewer than k trials
  ran per task.

Trials run trial-major, every task's trial 0 before any trial 1, so a run cut
short still covers every task for pass^1. A trial fails on an `error` done, a
bridge crash, a bad line, a read timeout or a model call that raises. It
scores 0, counts as a trial in pass^k, and is listed under `failed_trials`.
τ-Rec's own CLI drops such trials instead. The runner then stops the bridge
and starts a new one for the next trial.

### Report

```sh
.venv/bin/python report.py results/full-20261203 --baseline go --json report.json
```

`report.py` reads every run directory under the path and prints markdown:
pass^k per arm, cost per trial, why trials fail (constraint score below 1,
policy violations by type, or errors), bridge turn kinds, clarify decisions
and the facets asked. It also prints each arm's per-task pass^1 minus the
baseline's, with τ-Rec's `bootstrap_ci` over those differences, and the trial
0 parity of `go` and `langgraph` (`--parity` picks two other arms): the
first event where the traces differ and which side produced it. A run with
no `summary.json` is scored on the trial indexes every task finished, so a
report can run while the benchmark is still going. `--json` writes the same
numbers.

## Tests

```sh
.venv/bin/python -m pytest tests
```

The tests need neither network nor Ollama. `tests/fake_bridge.py` is a
scripted bridge keyed by `run_id`, so a script survives a restart, and
`tests/fakes.py` has a toolkit with canned results and a scripted user. The
stock-arm test runs against two loopback HTTP servers that answer as Ollama's
`/api/chat` does. It checks that each model reaches its own server, the agent
at temperature 0 with `think: false` and the simulator at 1.0 with its seed. The import
test runs the runner in a subprocess with fake keys in its environment. The
report tests write small results directories of their own.
