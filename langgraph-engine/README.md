# langgraph-engine

A second orchestration loop for the CineMatch assistant, built on LangGraph. Running it and the Go loop on the same tools, prompts, model and eval cases isolates one variable, the orchestration. The Go API still owns everything else: the tools, the grounding check, the caps, the text rule, the output guard, auth, quotas, the audit log and the event stream.

The engine runs beside the Go API, as a sidecar on the lab Cloud Run service or as a second process locally. Go is started with `ASSISTANT_ENGINE=langgraph`.

```
browser -> Worker -> Go /assistant   auth, quota, audit, SSE, text rule
                       |  POST /run (loopback)
                       v
                     LangGraph engine   model calls, nudges, caps
                       |  MCP tools/call, bearer run token (loopback)
                       v
                     Go tool server     the same runState as the Go loop
```

This document is the contract between the two. The Go side is `backend/assistant/remote.go` and `backend/assistant/toolserver.go`.

## POST /run

Go sends one request per assistant run and waits for one JSON reply.

```json
{
  "messages": [
    {"role": "system", "content": "<dated instructions, PromptVersion>"},
    {"role": "user", "content": "a korean revenge thriller"}
  ],
  "nudges": {
    "finish": "Call present_picks now with the refs of the titles you chose. ...",
    "search": "Use search_catalog or find_similar to find titles in the catalog before recommending. ..."
  },
  "limits": {
    "max_model_calls": 5,
    "max_tool_calls_per_turn": 4,
    "max_tool_calls_per_run": 8,
    "max_run_tokens": 24000,
    "max_ungrounded_reply": 280
  },
  "model": {"temperature": 0.3, "max_tokens": 800},
  "tools": {"url": "http://127.0.0.1:8091/", "token": "<43-character run token>"},
  "deadline_ms": 60000
}
```

- `messages` are exactly what the Go loop sends: the system prompt for today's date with the person's preference snapshot, then at most 8 recent turns. The engine sends them to the model unchanged.
- `nudges` are the texts the Go loop uses. The engine sends each at most once per run, as a user message:
  - `finish` when the model answers in text after a tool returned titles (the round check's `grounded`);
  - `search` when it answers in text before any tool ran and the text is not a short question or decline. A short question or decline is at most `max_ungrounded_reply` characters and either contains `?` or says it can only help with something to watch.
- `limits` are enforced by the engine where only the engine can see them:
  - model calls per run;
  - tool calls per model turn, which get an error result past the cap;
  - the token budget: stop before a call when the tokens used so far plus the last call's input tokens exceed `max_run_tokens`.

  The run cap of 8 tool calls is also enforced by Go, inside the tool server.
- `model` holds the sampling settings. The model name, base URL and key come from the engine's own environment (`LLM_BASE_URL`, `LLM_MODEL`, `LLM_API_KEY`), the same values the Go API uses. The key never travels in this request.
- `deadline_ms` is the engine's whole budget, counted from receipt. Go waits 2 seconds longer, then gives up and serves search results.

### Reply

```json
{"kind": "picks", "text": "", "usage": {"input_tokens": 900, "output_tokens": 60}, "model_calls": 2, "model_ms": 1500, "error_code": ""}
```

| `kind` | When | What Go does |
|---|---|---|
| `picks` | `present_picks` was accepted (the tool result said `presented`) | Returns the picks the tool server recorded. |
| `text` | The model finished with text, after any nudges | Applies the text rule. After tools, it shows the grounded titles the text names. Before tools, a short question or decline goes out and anything else gets search results. The output guard runs on all of it. |
| `gave_up` | A model-call, token or deadline cap ended the run | Shows grounded titles, or search results. |
| `error` | A model call failed. `error_code` is `rate_limited` for HTTP 429, else any short code | Shows grounded titles, or search results, with a busy or offline notice. |
| `ended` | The round check replied `end: true` | Returns the question or slate the clarify policy produced. |

- `usage` is the sum over all model calls. Go charges it to the shared daily token budget.
- `model_calls` and `model_ms` go to the done event's `timing`.
- A non-200 status, a body over 64 KB, invalid JSON or an unknown `kind` counts as an engine failure. The run is then charged its whole `max_run_tokens` share, because nothing says what the engine spent.

Picks accepted by the tool server, and a question or slate from the round check, always win, whatever `kind` says or however the engine call fails.

Go sends a W3C `traceparent` header with the request. Parent the engine's spans on it so both engines' runs read as one trace.

## Tools over MCP

- `tools.url` serves MCP over streamable HTTP in stateless mode. Send `Authorization: Bearer <tools.token>` on every request.
- The token is valid for this run only, and stops working when Go finishes the run. An unknown or expired token is refused with HTTP 401, and the engine should abort.
- Once the run has ended, through accepted picks or the round check, every tool call returns `{"error":"this run has finished"}` and adds nothing to the person's stream.
- `tools/list` returns the same seven tools and raw JSON schemas the Go loop offers the model:
  - `search_catalog`, `find_similar`, `get_taste_profile` and `get_recommendations`;
  - `get_preferences` and `update_preference`, which have their own caps (2 reads and 4 writes) outside `max_tool_calls_per_run`;
  - `present_picks`, which ends the run.

  Pass the schemas to the model as they are. Go parses arguments leniently, accepting quoted numbers and comma-separated genres, so do not validate or coerce them on the engine side.
- Each result is one text block holding the JSON the Go loop would put in its tool message. `isError` is true when the tool failed or refused the call. Send the text to the model either way, as the tool message for that call.
- `present_picks` returns `{"status":"presented"}` when at least one pick was grounded; end the run with `kind: "picks"`. Otherwise it returns an error object explaining why, and the model may try again.
- Call tools one at a time, in the order the model asked for them. Go records them in arrival order and assigns the IDs shown in the trace.

## Round check

After each model turn that asked for tools, once all of that turn's tool results are in and no `present_picks` was accepted, POST `{tools.url}round` with the same bearer token and the body `{}`. This is where the Go loop runs the clarify policy (`ASSISTANT_CLARIFY_POLICY`). Go decides once, on the first round that searched.

```json
{"end": false, "grounded": true}
```

- `end: true` means Go has ended the run, because the policy asked a question or showed a slate. Make no more model or tool calls and reply `kind: "ended"`.
- `grounded` says whether tools have returned titles so far. It picks the nudge when the model next answers in text: `finish` when true, `search` when false. It is false until the first round check.
- HTTP 401 means the token expired: abort with `kind: "error"`. On any other failure, carry on as if `end` were false and keep the last `grounded` value.

## What the engine must not do

- Retry a model call. The Go loop does not, and a retry would spend the shared budget twice.
- Call the tools after replying, or use the token after the deadline.
- Store or log message content. Prompts are never stored anywhere in CineMatch.
- Listen on anything but loopback. Go refuses to start unless both addresses are loopback (`ASSISTANT_ENGINE_URL`, `ASSISTANT_TOOLS_ADDR`).

## Running it

Create the venv once, from `langgraph-engine/`:

```sh
uv venv --python 3.13 .venv
uv pip install -r requirements.txt --python .venv/bin/python
```

The engine reads these variables:

| Variable | Default | |
|---|---|---|
| `LLM_BASE_URL`, `LLM_MODEL` | required | The model the Go API uses. |
| `LLM_API_KEY`, `LLM_REASONING_EFFORT` | empty | |
| `ENGINE_ADDR` | `127.0.0.1:8090` | Must be loopback with a numeric port, or the engine refuses to start. |
| `TRACE_EXPORTER` | `none` | `none` or `otlp`. |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | `http://127.0.0.1:4318` | Spans go to `{endpoint}/v1/traces`. |

`--env-file` reads only these keys from a dotenv file, so the repo-root `.env` it shares with the Go API never loads the other secrets into the engine. A variable already set in the environment wins.

```sh
.venv/bin/python -m cinematch_engine --env-file ../.env
```

The server answers POST /run and nothing else, and keeps no access log. Then start Go with `ASSISTANT_ENGINE=langgraph`. Its defaults, `ASSISTANT_ENGINE_URL=http://127.0.0.1:8090/run` and `ASSISTANT_TOOLS_ADDR=127.0.0.1:8091`, match the engine's.

```sh
cd ../backend && ASSISTANT_ENGINE=langgraph go run .
```

For traces, start the collector from the repo root with `docker compose -f deploy/otel/compose.yaml up -d` and set `TRACE_EXPORTER=otlp` for both processes. Go also needs `OTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:4318`, because its exporter defaults to HTTPS. The engine's `invoke_agent cinematch-langgraph` span then joins Go's trace in Jaeger, at http://localhost:16686.

## Harness bridge

`python -m cinematch_engine.harness` is the `langgraph` arm of the τ-Rec runs in `eval/taurec/`. It runs this graph over stdin and stdout as "Bridge protocol" in [`eval/taurec/README.md`](../eval/taurec/README.md) specifies, and needs neither the Go API nor its tool server. Calls the loop allows go to the runner; the bridge answers the rest itself with the same messages as `backend/cmd/taurec-bridge`. The caps, history length and nudge timing are the Go loop's, with the run's prompt, tools, terminal tool and nudge texts. A run's `limits` may replace the model call, run tool call and token caps for that turn. There is no clarify policy, so `policy` is always null.

```sh
.venv/bin/python -m cinematch_engine.harness --model qwen3:8b
```

| Flag | Default |
|---|---|
| `--base-url` | `http://localhost:11434/v1`. Must be loopback with an explicit port. |
| `--model` | `qwen3:8b` |
| `--reasoning-effort` | `none`, which turns thinking off. An empty value leaves the field out. |
| `--temperature` | `0` |
| `--max-tokens` | `800` |
| `--timeout` | `180` seconds per model call, as `taurec-bridge` waits. |

No API key is read. stdout carries protocol lines only, and logs go to stderr without message text. The bridge exits when stdin closes.
