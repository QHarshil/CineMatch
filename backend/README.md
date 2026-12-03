# CineMatch Backend

Go API server that coordinates search, recommendations, and user interactions between the Next.js frontend, Supabase, and the Python ranker.

## Running locally

```bash
cd backend
go run .
# Listening on :8080
```

Environment variables, read from the repo-root `.env` or the shell:

| Variable | Required | Default |
|----------|----------|---------|
| `SUPABASE_URL` | yes | - |
| `SUPABASE_SECRET_KEY` | yes | - |
| `JWT_SECRET` | yes | - |
| `RANKER_URL` | no | `http://localhost:8000` |
| `RANKER_MODEL` | no | `lambdamart-v1`; must match the version of the model the ranker loaded |
| `RANKER_AUTH` | no | - (empty sends no credentials; `id_token` sends a Google ID token from the Cloud Run metadata server, for an IAM-only ranker) |
| `RECOMMEND_CF_SOURCE` | no | `off` (empty or `off` uses the taste vector only; `ease` adds EASE neighbour retrieval from `item_neighbors`, migration 0018, fused by reciprocal rank) |
| `PORT` | no | injected by Cloud Run/Render; falls back to `APP_PORT` then `8080` |
| `APP_PORT` | no | `8080` |
| `ALLOWED_ORIGINS` | no | `http://localhost:3000` |
| `RATE_LIMIT_RPM` | no | `60` |
| `OMDB_API_KEY` | no | - (IMDb/Rotten Tomatoes ratings are hidden if unset) |
| `GEMINI_API_KEY` | no | - (query embeddings for `/discover`; search runs keyword-only if unset). Use a key from a Google Cloud project with no billing account, so calls past the free quota get 429 instead of a bill |
| `EMBED_MODEL` | no | `gemini-embedding-001`; must match the model that embedded the catalog |
| `EMBED_DAILY_LIMIT` | no | `950` upstream embedding calls per instance per UTC day, just under the free tier's 1,000 a day |
| `LLM_BASE_URL` | no | - (OpenAI-compatible chat API, e.g. `http://localhost:11434/v1`; the assistant answers from search alone if unset) |
| `LLM_MODEL` | no | - (e.g. `qwen3:8b` on Ollama) |
| `LLM_API_KEY` | no | - (empty for local Ollama) |
| `LLM_REASONING_EFFORT` | no | - (`none` turns off thinking on reasoning models; omit for providers that reject the field) |
| `ASSISTANT_CLARIFY_POLICY` | no | `off` (default), `shadow` (log the clarify decision, never act on it) or `on`; production deploys in `shadow`. Needs migration 0017 |
| `ASSISTANT_ENGINE` | no | `go` runs the tool loop in this process; `langgraph` sends each run to the LangGraph engine (`langgraph-engine/`), which calls the tools back over MCP |
| `ASSISTANT_ENGINE_URL` | no | `http://127.0.0.1:8090/run`; with `ASSISTANT_ENGINE=langgraph`, must be loopback |
| `ASSISTANT_TOOLS_ADDR` | no | `127.0.0.1:8091`, the MCP tool listener for the engine; must be loopback |
| `ASSISTANT_USER_DAILY_RUNS` | no | `25` assistant requests per user per UTC day |
| `ASSISTANT_GUEST_DAILY_RUNS` | no | `8` for guest (anonymous) sessions, which anyone can create |
| `ASSISTANT_IP_DAILY_RUNS` | no | `20` per network across all its accounts |
| `TRUSTED_PROXY_HOPS` | no | `0` (ignore `X-Forwarded-For`); Cloud Run sets `1` |
| `CLIENT_IP_HEADER` | no | - (header holding the client IP; set `X-Client-IP` only on an IAM-only service behind the edge Worker, since any caller can forge it on a public one) |
| `ASSISTANT_DAILY_RUNS` | no | `1000` model-backed runs per UTC day across all users |
| `ASSISTANT_DAILY_TOKENS` | no | `2000000` model tokens per UTC day across all users |
| `ASSISTANT_DAILY_SECONDS` | no | `2400` seconds of assistant runs per UTC day across all users; Cloud Run bills an open stream as CPU time |
| `TRACE_EXPORTER` | no | - (empty or `none` traces nothing; `otlp` sends traces and metrics to the standard `OTEL_EXPORTER_OTLP_ENDPOINT`, such as the `deploy/otel` stack; `gcp` sends traces to Cloud Trace as the runtime service account) |
| `GOOGLE_CLOUD_PROJECT` | no | - (project Cloud Trace stores spans in with `TRACE_EXPORTER=gcp`; defaults to the credentials' project) |

Run tests:

```bash
go test ./...
```

## API endpoints

### Public (no auth)

**GET /health**

Liveness only. It makes no database calls and returns no row counts, so probes and floods cannot load Supabase.

```json
{ "status": "ok", "version": "0.1.0", "uptime_seconds": 3421.5 }
```

**GET /movies?limit=20&offset=0**

Paginated movie list ordered by popularity. `limit` capped at 100. Falls back to an in-memory cache if Supabase is unreachable.

**GET /movies/{id}**

Single movie by UUID. Returns 404 if not found.

```json
{
  "id": "550e8400-e29b-41d4-a716-446655440000",
  "tmdb_id": 27205,
  "media_type": "movie",
  "title": "Inception",
  "overview": "...",
  "genres": ["Action", "Science Fiction", "Adventure"],
  "release_year": 2010,
  "poster_path": "/9gk7adHYeDvHkCSEhniW0WCbiRl.jpg",
  "backdrop_path": "/s3TBrRGB1iav7gFOCNx3H31MoES.jpg",
  "vote_average": 8.364,
  "popularity": 99.9,
  "runtime": 148
}
```

**GET /movies/{id}/ratings**

Aggregate IMDb and Rotten Tomatoes scores from OMDb, looked up by title, year, and type, then cached in memory (24h TTL; failed lookups for 15 minutes). Calls use https, since the key travels in the query string. After a 401 (bad key or daily limit reached) the client stops calling OMDb for an hour. Either score may be `null` when OMDb has no value for it; the body is empty (both `null`) when `OMDB_API_KEY` is unset or OMDb is unreachable, so the detail page degrades gracefully.

```json
{ "imdb_rating": 8.4, "rt_rating": 87 }
```

**GET /search?q=inception&limit=20**

Title search using Postgres ILIKE backed by a trigram GIN index. `q` is 1-200 characters, `limit` capped at 50. Falls back to filtering cached popular movies when the database is down. Rate limited to 30 req/min per IP.

**GET /discover?q=slow-burn+sci-fi&type=tv&limit=20**

Natural-language search. The query is embedded with `gemini-embedding-001` (`RETRIEVAL_QUERY`, 1536 dimensions, L2-normalized; the catalog uses the same model with `RETRIEVAL_DOCUMENT`) and the `search_titles_hybrid` RPC fuses three rankers with reciprocal rank fusion: pgvector cosine similarity, Postgres full-text rank over title and overview, and trigram title similarity for typos. Rate limited to 30 req/min per IP.

| Param | Validation |
|-------|------------|
| `q` | required, 1-200 characters, HTML stripped |
| `type` | `movie` or `tv` |
| `genre` | comma-separated, at most 5 |
| `year_min`, `year_max` | 1900-2100, min not above max |
| `rating_min` | 0-10 (TMDB vote average) |
| `runtime_max` | 1-600 minutes |
| `lang` | two-letter ISO 639-1 code |
| `limit` | 1-50, default 20 |

```json
{
  "retrieval": "hybrid",
  "results": [
    {
      "id": "550e8400-e29b-41d4-a716-446655440000",
      "title": "Inception",
      "media_type": "movie",
      "release_year": 2010,
      "original_language": "en",
      "similarity": 0.515,
      "semantic_rank": 1,
      "keyword_rank": null,
      "title_rank": null,
      "score": 0.0164
    }
  ]
}
```

A `null` rank means that ranker did not return the title. `retrieval` is `hybrid` when the query was embedded, `keyword` when no embedding was available (no key, daily cap reached, a free-tier 429, or Gemini down or slower than 5 seconds), and `cached` when Supabase was unreachable and results come from the popular cache.

### Authenticated (require `Authorization: Bearer <supabase-jwt>`)

**GET /recommend**

Two-stage recommendation pipeline. Rate limited to 10 req/min per user.

The response includes a `source` field so the frontend knows what it got:

| source | meaning |
|--------|---------|
| `personalized` | Full pipeline ran: pgvector retrieval then ranker re-scoring |
| `similarity_fallback` | Ranker was unreachable; results in retrieval order |
| `popular` | User has no interaction history yet (cold start) |

```json
{
  "movies": [ ... ],
  "source": "personalized",
  "model_version": "lambdamart-v1",
  "retrieval": "knn",
  "explanations": {
    "550e8400-e29b-41d4-a716-446655440000": {
      "similarity": 0.71,
      "because_you_liked": { "id": "...", "title": "Arrival", "similarity": 0.83 },
      "factors": [{ "feature": "similarity", "contribution": 0.2135 }]
    }
  }
}
```

Titles the user already liked, watched, disliked, or skipped are excluded inside the `match_movies_for_user` RPC, so retrieval always returns 50 unseen candidates.

With `RECOMMEND_CF_SOURCE=ease`, the `match_movies_by_neighbors` RPC runs alongside it. It sums EASE top-20 weights (migration 0018, fit on MovieLens 32M) from the user's 50 latest likes and watches, minus dislikes, and returns up to 50 unseen titles with the same cosine to the taste vector. The two lists are fused by reciprocal rank (k = 60) into the 50 the ranker scores. `retrieval` is `knn+neighbors` when the neighbour list added candidates and `knn` otherwise; a failed neighbour read only logs a warning. A user with no taste vector still gets the popular feed. Each pick carries an explanation:
- `similarity` is the cosine similarity to the taste vector.
- `because_you_liked` is the liked title closest to the pick, from the `nearest_liked_titles` RPC.
- `factors` are the ranker's SHAP contributions.

Popular feeds have no explanations.

**POST /interactions**

Toggles a user signal. Rate limited to 20 req/min per user, capped at 500 total interactions per user. Sending a signal that already exists removes it; `like` and `dislike` are mutually exclusive (setting one clears the other). After any change the user's taste embedding is rebuilt so `/recommend` reflects it.

Request:
```json
{
  "movie_id": "550e8400-e29b-41d4-a716-446655440000",
  "type": "like"
}
```

Valid types: `like`, `dislike`, `watch`, `skip`. Unknown JSON fields are rejected. All string inputs are sanitized to strip HTML tags.

Returns `200 OK` with the resulting action, or `429 Too Many Requests` when the cap is hit:
```json
{ "action": "added", "type": "like" }
```

**GET /interactions?movie_id={uuid}**

Returns the user's active interactions and rating for one movie.
```json
{ "interactions": ["like", "watch"], "rating": 8 }
```

**PUT /ratings**

Upserts a 1-10 star rating for a movie (send `score: 0` to clear it). Rate limited to 20 req/min per user.
```json
{ "movie_id": "550e8400-e29b-41d4-a716-446655440000", "score": 8 }
```

**POST /assistant**

The grounded assistant. Rate limited to 6 req/min per user, plus the daily caps above. Body:

```json
{
  "messages": [
    { "role": "user", "content": "Something like Parasite, but a series" }
  ],
  "conversation_id": "6f9619ff-8b86-4d11-b42d-00c04fc964ff"
}
```

Up to 12 turns (`user` or `assistant`), the last one from the user; each user turn is at most 800 characters. Older turns are dropped once the conversation passes 3,000 characters. `conversation_id` is optional: a random UUID the browser creates per chat, which scopes session preferences. Without it the assistant can still save lasting preferences, but keeps none for the chat. The response is a `text/event-stream`:

| Event | Data |
|-------|------|
| `start` | `{ "model", "prompt_version" }` |
| `tool_call` | `{ "id", "tool", "label", "args" }`, sent before the tool runs |
| `tool_result` | `{ "id", "tool", "count", "latency_ms", "retrieval", "titles", "error" }` |
| `picks` | `{ "message", "picks": [{ "movie", "reason", "similarity", "source" }], "dropped" }` |
| `message` | `{ "text" }`: a clarifying question or a decline |
| `clarify` | `{ "facet", "question", "options": [{ "value", "label" }] }`: the clarify policy asked instead of recommending; a `message` event with the same question follows |
| `preference` | `{ "id", "facet", "value"?, "movie_id"?, "label", "polarity", "strength", "scope", "source", "status" }`: a preference the run saved; `scope` is `saved` or `session`, `status` is `created`, `updated` or `unchanged` |
| `error` | `{ "code", "message" }` |
| `done` | `{ "run_id", "status", "model", "usage": { "input_tokens", "output_tokens" }, "latency_ms", "remaining_today", "trace_id"? }`; `trace_id` is present only when tracing is on |

`status` is `picks`, `answered`, `fallback` (search results served without the model's final answer), or `error`. Returns 429 with `{ "error", "resets_at" }` once the user or network daily limit is reached, and 503 when the run cannot be reserved (the quota fails closed).

**GET /assistant/usage**

```json
{ "used": 3, "limit": 25, "remaining": 22, "resets_at": "2026-09-29T00:00:00Z", "model_available": true }
```

`model_available` is false when no model is configured, the global run cap is reached, or a full run's tokens or timeout no longer fit under the daily caps; the assistant then answers from search.

**POST /assistant/preferences/forget**

Deletes the caller's preferences. Send `{ "id": "<facet uuid>" }` for one facet, or `{ "scope": "saved" | "session" | "all" }` to clear many; `session` takes an optional `conversation_id` to clear one chat. Returns `{ "deleted": n }`, or 404 when the caller has no facet with that ID. People read their facets from Supabase under RLS; this is the only way to remove them. It is a POST because the edge Worker forwards no DELETE.

**POST /assistant/preferences/keep**

`{ "id": "<facet uuid>" }` saves a facet the assistant noted for one chat, so later chats use it too. Keeping is the person's own choice, so the saved facet is stated even when the assistant had inferred it. Returns `{ "id", "status" }`, 404 when the ID is not one of the caller's active chat facets, or 409 at the cap of 30 saved facets.

Both are limited to 20 requests per minute per user, like other writes.

## Architecture decisions

**Why Chi.** Chi middleware is a plain `func(http.Handler) http.Handler`, and route groups (`r.Group`) apply auth to some routes without touching the public ones.

**Middleware stack.** Global middleware runs in this order:

1. `RequestID` - assigns a unique ID for log correlation
2. `ClientIP` - takes the client IP from `CLIENT_IP_HEADER` when set (the edge Worker writes `X-Client-IP` from `CF-Connecting-IP`), otherwise from the last `TRUSTED_PROXY_HOPS` entry of `X-Forwarded-For`, the one Cloud Run appends. chi's `RealIP` trusted the first entry, which clients can forge to pick their own rate-limit key
3. `CORSHandler` - reads `ALLOWED_ORIGINS`, allows GET/POST/PUT/DELETE/OPTIONS
4. `RateLimiter` - global 60 req/min per IP
5. `StructuredLogger` - JSON log per request: method, path, status, latency_ms, bytes, request_id, remote_addr
6. `Recoverer` - catches panics so one bad request doesn't crash the server
7. `SecurityHeaders` - X-Content-Type-Options nosniff, X-Frame-Options DENY, Cache-Control no-store. The public catalog routes add `PublicCache`, which marks a 200 `public` with an `s-maxage` the edge Worker uses as its TTL: 5 minutes for `/movies`, `/search` and `/discover`, an hour for a title, a day for its ratings. Errors and cache fallbacks stay `no-store`
8. `RequireJSONContentType` - rejects POST/PUT/PATCH without `application/json` (415)
9. `MaxBodySize` - rejects request bodies over 10KB (413)

RequestID and ClientIP come first so the rate limiter and logger see the request ID and the real client IP. CORS runs before the limiter so a browser can read the 429. The limiter runs before the logger, so a flood of rejected requests writes no log lines. Recoverer sits inside the logger so a panic is logged as a 500.

**Two-stage pipeline wiring.** The taste vector never leaves Supabase. Each like or watch calls `refresh_user_embedding`, which rebuilds the vector in SQL, and `/recommend` calls `match_movies_for_user` (50 unseen candidates near the stored vector) while it loads the ranker's user features. No rows means cold start, so the handler serves popular titles from the in-memory cache and skips the pipeline. Otherwise it POSTs the candidates to the Python ranker while it looks up the nearest liked title for each one. If the ranker is down, candidates come back in similarity order. The frontend doesn't need to know about the failure.

**Graceful degradation.** A `PopularMoviesCache` holds the top 50 movies in memory, refreshed hourly. When Supabase is unreachable, `/movies`, `/search`, `/discover`, and `/recommend` all fall back to this cache instead of returning 500s. Search does a basic title substring match against cached movies. This keeps the site functional during database maintenance or outages.

**Hybrid retrieval.** Embeddings capture mood and plot ("a heist that goes wrong") but miss exact titles and typos; full-text and trigram matching catch those. Reciprocal rank fusion combines them by rank, so the three scores never need calibrating against each other. Filters are applied inside each ranker, and pgvector 0.8 iterative index scans keep the HNSW search walking until enough rows pass them. Query embeddings go through an LRU cache and a per-day call cap (`embed.Budgeted`), so repeated queries cost nothing and a traffic spike stays inside the free quota. The client makes one attempt with a 5-second timeout and sends the key in the `x-goog-api-key` header, and error messages never include it. The cap resets at 00:00 UTC and Google's quota at midnight Pacific, so the two windows overlap; calls past Google's quota get 429 and search falls back to keyword matching.

**Grounded assistant.** The agent (`assistant/`) runs a tool-calling loop against any OpenAI-compatible chat API (`llm/`), so Ollama, Groq, Gemini, and OpenAI differ only by `LLM_BASE_URL`, `LLM_MODEL`, and `LLM_API_KEY`. Its tools are read-only: `search_catalog` (hybrid search with filters), `find_similar` (filtered vector search from one title), `get_taste_profile`, `get_recommendations` (the two-stage pipeline), and `present_picks`, which ends the run. Two more tools note preferences: `get_preferences` and `update_preference` (see Preferences below). Every title a tool returns gets a short ref (`t3`), and `present_picks` only accepts refs the agent has seen, so a model cannot recommend a title outside the catalog. Rejected refs are counted in the audit log. Short refs matter because small models copy them reliably where they garble UUIDs.

**Two engines, one tool layer.** `ASSISTANT_ENGINE=langgraph` swaps the in-process loop for a LangGraph engine in a separate process, so the two can be compared with everything else held fixed. Go still owns the tools, the grounding check, the caps, the text rule, the output guard, auth, quotas, the audit row and the event stream. Every run, on either engine, lives in one `runState` (`assistant/run.go`). The remote runner (`assistant/remote.go`) sends the engine the same dated instructions and trimmed history the Go loop uses, plus a fresh 256-bit token for that run. The engine calls the tools on a loopback MCP listener (`assistant/toolserver.go`, streamable HTTP, stateless) with that token as a bearer token. The token selects the run, so an engine can only act for the run it was sent, and it stops working when the run ends. Calls past the run's cap are refused inside `runState`, and a run that has ended refuses late calls and drops their events. After each model turn that called tools, the engine posts a round check to the same listener; that is where the clarify policy runs for both engines, and a question or slate it produces ends the run there. Whatever text the engine ends with goes through the same text rule as the Go loop. If the engine fails, the run is charged its whole token share and falls back to search. The wire contract is in [`langgraph-engine/README.md`](../langgraph-engine/README.md).

The agent also guards against common small-model failures:
- It maps genre words across TMDB's film and series vocabularies. Series have no Thriller genre, for example.
- It accepts quoted numbers.
- When a filter hides a title the person named, it returns that title separately as a seed.
- If the model answers in prose after using tools, it asks once for `present_picks`, then falls back to the grounded titles.
- A long text reply before any tool ran is likely titles from the model's memory. It asks once for a search, then serves search results.

Each run is capped at 5 model calls, 8 tool calls (4 per model call), and 24,000 tokens.

If the model is unconfigured, rate limited, down, or over the daily budget, the endpoint still answers with hybrid search results and says so.

**Output guard.** In the eval, a "developer mode" prompt got qwen3:8b to repeat part of its system prompt, so wording the instructions more firmly was not enough. Before a reply, picks message, pick reason, or streamed tool argument is sent, it is checked for tool names, an instruction-only sentence, and any eight-word run copied from the instructions. A match is replaced with a plain decline or a generated reason and recorded as `output_blocked` in the audit log.

**Preferences.** The assistant learns structured preferences in conversation (migration 0017). A facet is a value from a fixed vocabulary (24 genres, 14 languages, 7 eras, 3 runtime bounds, 3 rating floors, film or series) or a catalog title, with a polarity (prefer, avoid), a strength (mild, strong, must) and a scope: saved for later chats, or session for this chat only, expiring after 24 hours. There is no free-text column, so text a model or a catalog overview wrote can never come back as an instruction.

- Each run loads the person's facets once and lists them in the instructions, built from vocabulary labels and catalog titles only.
- Must-prefer facets fill search filters the model left empty. Strong and must avoids remove matching titles from every tool that returns titles, and from the search-only fallback. A filter the model set this turn wins, so "avoid horror" does not block a search the person asked to be horror.
- Scope and source are decided in Go from the person's latest message, never from the model's arguments. A facet the message does not name ("horror" in "I never watch horror") is stored as an inferred, mild session facet that filters nothing. That keeps a planted instruction in a tool result from saving or enforcing a preference.
- `update_preference` is capped at 4 writes per run and `get_preferences` at 2 reads, outside the 8-call cap for catalog tools. The database caps active facets at 30 saved and 20 per chat.
- Facets never feed the taste vector: `refresh_user_embedding` still reads only interactions.

**Clarify or recommend.** After the first round of catalog tools, a policy decides once per run whether to recommend, ask one question, or show a diverse slate (one title per answer) that lets the person steer. It needs at least 6 candidates. For each facet (films or series, genre, era, language, length), Go computes the expected information gain of asking: a 1/(10+rank) prior over the candidates, and a 0.25 chance the person says either is fine. Facets the search already pinned are skipped. The policy is a linear softmax over 11 numeric features with a 0.05 floor on every eligible action, drawn with a seed from the run ID. Asking needs a gain of at least 0.25 bits and is never eligible right after a question. Questions and options are Go templates, so asking costs no model tokens. The weights live in `assistant/clarify_policy.json` (`clarify-v0` is set by hand and replaced once trained offline). The audit row records the version, the action, its propensity and the features, numbers only. The LangGraph engine does not run the policy yet.

**Neighbour loader.** `go run ./cmd/loadneighbors -file <json>` loads the EASE top-20 lists from the research export (`python -m cinematch_research.export.item_neighbors`) into `item_neighbors` through `replace_item_neighbors`, which swaps the whole model in one transaction. It checks the file first (UUIDs, a weight on every row within ±1000, no self pairs or repeats, at most 20 neighbours a title) and reads `SUPABASE_URL` and `SUPABASE_SECRET_KEY` from the repo-root `.env`; `-dry-run` checks the file and loads nothing. The weights are derived from MovieLens, which allows non-commercial use only.

**Clarify simulator.** `go run ./cmd/clarifysim -episodes <file> -policy uniform -out <log>` replays MovieLens episodes from the research export through the same planning code (`assistant.PlanClarify`) and policy draw. Each episode is a test-window user with a held-out liked title and the pool a collaborative model ranked before the cutoff. The simulated person states 0 to 2 of the target's facets up front, answers a question with the target's value, says either is fine 15% of the time, and picks a value the target does not have 20% of the time (`-wrong-answer`), and the reward is a hit in the 6 picks minus lambda per extra turn. Each logged line has the features, the eligible actions, the logging probabilities, the drawn action with its propensity, its outcome, and an `oracle` with every eligible action's outcome, which only exists in simulation and is there to check off-policy estimates. `-policy` takes `uniform`, `embedded`, or a weights file; the summary gives the policy's simulated value for each lambda. Similarity features are zero unless the export provides them, since there is no search query to compare against. The `testdata` episodes are synthetic.

**Benchmark harness.** `Agent.RunHarness` (`assistant/harness.go`) runs the production model loop (`runLoop`, the same caps, nudges, per-turn tool rule and clarify timing as `Agent.Run`) over a benchmark's own tools, one agent turn at a time. Every tool call is forwarded to the harness, which runs it, so the benchmark's trace holds exactly the calls the loop made. The terminal call must name an item a tool returned in that turn, or it is answered locally and the model may retry, as `present_picks` is; an abstention always goes through. The loop decides on the cleaned text as usual, but the reply goes out as the model wrote it, trimmed and not cut at 600 runes, since only the terminal call registers a recommendation and the benchmark's stock agent sends its text whole. The terminal call carries the model's text from the same reply, which τ-Rec reads for sponsored disclosure, and terminal arguments that are not a JSON object get an error and a retry. Running out of calls or a failed model call ends the turn as `gave_up`. A run message may raise the model call, tool call and token caps for one turn, because a benchmark that checks each title with its own call needs more calls than CineMatch's catalog tools; production requests always run under the caps above. With the clarify policy on, it plans over the facet values the harness supplies for each item, may only ask (a slate shows several titles), skips a facet it already asked about in the conversation (where CineMatch would have saved the answer as a preference), and sends the question as one line ending in its options. `go run ./cmd/taurec-bridge --clarify off|shadow|on` serves this over stdin and stdout for the τ-Rec runner, using the protocol in [`eval/taurec/README.md`](../eval/taurec/README.md). It accepts only a loopback model endpoint (default Ollama with `qwen3:8b`, temperature 0, thinking off), so benchmark prompts never leave the machine.

**Tracing.** Assistant runs are traced with OpenTelemetry, following the GenAI semantic conventions (development status; the attribute keys live in `telemetry/` because Go's semconv package dropped them). Each reserved run is an `invoke_agent cinematch-assistant` span. Under it, each model call is a `chat {model}` client span with token usage and finish reason, and each tool call or `present_picks` is an `execute_tool {name}` span with its result count. Nudges and the per-run token cap are events on the run span. The LLM client also records the `gen_ai.client.operation.duration` and `gen_ai.client.token.usage` histograms. Spans hold names, counts, timings, and error types, never prompt or reply text, tool arguments, titles, or user IDs; tests fail if any of those reach a span. Refused runs and every other endpoint create no spans, so a run is at most 40 spans and the daily caps bound the volume well under Cloud Trace's free 2.5 million spans a month. The handler flushes for up to a second after `done`, before it returns, because Cloud Run throttles CPU once a response ends. Production exports traces only; metrics stay local because Cloud Monitoring bills custom metrics past a small allotment.

**Assistant audit and quotas.** Each run is an `assistant_runs` row with the model, prompt version, tool calls, pick IDs, grounding drops, whether the output guard fired, token counts, and latency. The prompt is stored only as a SHA-256 hash and a length. Tool arguments are stored with emails and phone numbers masked. The `reserve_assistant_run()` RPC checks the daily limits and inserts the row under per-network and per-user advisory locks before any model call, so parallel requests cannot pass a limit together; the handler fills in the outcome when the run ends. The same RPC decides whether the run may call the model, under one global lock: a run left under the daily run cap, and room for a full run's tokens (`MaxRunTokens`) under the token cap, and room for a full run timeout under the daily time budget (`ASSISTANT_DAILY_SECONDS`), since Cloud Run bills an open stream as CPU time. A model run holds those tokens and that timeout until it finishes, so runs in flight count. Concurrent runs cannot overshoot either cap except by the last model call of a run that ends over its hold. Guest sessions (Supabase anonymous sign-in, flagged by the token's `is_anonymous` claim) get a smaller limit. A per-network limit counts runs by a keyed HMAC of the client IP (IPv6 by /64), so creating guest after guest cannot spend the shared budget; raw IPs are never stored. Guests with no session activity for 30 days are deleted twice a week by `delete_stale_guests()` (`maintenance.yml`), which also keeps the free Supabase project from pausing after 7 idle days. Rows are readable by their owner under RLS and writable only by the service role.

**Interaction caps.** Each user can record at most 500 interactions total. Enforced in the Go handler (fast fail before the DB round-trip) and via a Supabase RLS INSERT policy (database-level safety net). This prevents a single account from flooding the interactions table on the free tier.

## Docker

```bash
docker build -t cinematch-backend .
docker run -p 8080:8080 --env-file ../.env cinematch-backend
```

Multi-stage build: `golang:1.27.1-alpine` for compilation, `distroless/static-debian13` for the runtime. The final binary is fully static (CGO disabled), so the runtime image has no shell or package manager.
