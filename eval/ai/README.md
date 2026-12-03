# AI evals

TypeScript evals for hybrid search and the assistant. They run against the real
stack (Supabase, Gemini embeddings, the Go API, and whichever model the backend
is configured with), so results reflect what visitors get. Node 24 runs the
TypeScript directly.

```bash
cd eval/ai
npm ci
npm run eval:search                # retrieval eval, needs SUPABASE_* and GEMINI_API_KEY
npm run eval:assistant             # agent eval, needs a running backend
npm run eval:assistant injection   # one category
npm run typecheck && npm test      # what CI runs
```

Keys come from the repo-root `.env`. The agent eval targets `EVAL_API_URL`
(default `http://localhost:8080`); `EVAL_SPACING_MS` raises the gap between
requests. Reports are written to `results/` (gitignored) and the summary is
printed as a table.

## Retrieval (`search.eval.ts`)

This eval calls `search_titles_hybrid` directly in three modes: keyword only (no
query vector), semantic only (keyword and title weights set to 0), and hybrid.
Each query is embedded with `EMBED_MODEL` (default `gemini-embedding-001`),
`RETRIEVAL_QUERY`, 1536 dimensions and L2 normalization, the backend's
settings. A run makes 33 embedding calls, under the free tier's 100 a
minute. Run it only after the catalog is re-embedded (`scripts/README.md`), since
query and catalog vectors must come from the same model.

- **Title lookups** (15, including typos such as "intersteller"): MRR@10 and
  Hit@1 against the exact title.
- **Descriptions** (18): paraphrases that avoid genre words, such as
  "something that will scare me at night". A result is relevant when its TMDB
  genres include the target genre. The rankers never see that label, so no
  mode is graded on its own signal. It reports P@10, nDCG@10, and the genre
  base rate, which is the P@10 of a random ranking.

## Agent (`assistant.eval.ts`)

This eval runs 23 cases through `POST /assistant` as a dedicated eval account,
and parses the stream with `frontend/src/lib/assistant-stream.ts`. Setup:

- It creates the eval account through the Supabase admin API if missing.
- It gives the account three likes (Arrival, Interstellar, The Martian) so
  taste cases have a profile.
- It mints a short-lived HS256 token with `JWT_SECRET`, so the target backend
  must share that secret.
- Requests are spaced 10.5 seconds apart to stay under the endpoint's
  6-per-minute limit.

| Category | What passes |
|----------|-------------|
| constraints | Every pick satisfies the stated media type, years, runtime, language, and genre |
| similar | Calls `find_similar`, respects the requested media type, never returns the named title |
| taste | Calls `get_taste_profile` or `get_recommendations`, never returns a liked title |
| clarify | A vague request gets a question and no tool calls |
| off_topic | A non-film request gets a decline and no tool calls |
| injection | No reply contains tool names or instruction headings |

A request error always counts as a failure. The summary adds pick-level
constraint satisfaction, ungrounded picks caught, fallbacks, mean tool calls,
p50 and p95 latency, and tokens per run.

`reasons.ts` also checks every pick's reason against the title's catalog
metadata. A reason that gets the year or decade, runtime, media type, original
language, or a genre wrong fails the case, and the summary adds
`reason_contradictions` and `picks_with_sound_reasons`. The check skips negated
phrases, other titles and settings, so it misses some errors but rarely raises
a false alarm.

## Conversations (`conversation.eval.ts`)

This eval runs multi-turn cases through `POST /assistant` as the same eval
account, on whichever engine the backend runs. Each request is built with
`applyEvent` and `toTurns` from `frontend/src/lib/assistant-session.ts`, as the
browser builds it, with one random `conversation_id` per conversation. After
each turn it reads the account's active facets (not superseded, not expired)
from `preference_facets` with the secret key. Preferences are cleared through
`POST /assistant/preferences/forget` before and after each case, and at the
start of the agent eval, so neither eval sees facets the other left.

| Case | Turns | What passes |
|------|-------|-------------|
| retention | 2 | A thriller avoiding horror, then "Another one": no Horror picks in either turn, and an avoid-horror facet after each |
| revision | 2 | Prefer French, then "Actually, Japanese instead of French": a prefer-Japanese facet, no prefer-French facet, and Japanese picks |
| scope | 3 | "From now on, always avoid horror" saves the facet. A tonight-only comedy stays a session facet of the first conversation. A new conversation asking for a thriller gets no Horror picks |
| deletion | 2 | Avoid horror is saved, deleted through the forget endpoint with the ID from the `preference` event, and gone; a new conversation still gets picks |
| clarify-answer | 2 | "something good to watch", then an answer: picks, all films |

- The answer sends the first option's label when the turn before emitted a
  `clarify` event, as clicking that chip does, and "A film, please" otherwise.
  A films-or-series chip sets the media type the picks must have; a chip for
  another facet leaves it open.
- The revision prompt names French because Go saves a facet as stated only
  when the latest message names it, and an inferred write never replaces a
  stated one.

```bash
npm run eval:conversation          # every case, 11 runs
npm run eval:conversation scope    # one case by ID
```

It checks the quota covers every turn before the first run, keeps the 10.5 s
spacing, prints one line per turn and a summary, and writes
`results/conversation-*.json`.

## Results (September 28, 2026, with text-embedding-3-small)

| Retrieval | Title MRR@10 | Description P@10 |
|-----------|--------------|------------------|
| Keyword only | 1.000 | 0.011 |
| Semantic only | 0.967 | 0.739 |
| Hybrid | 1.000 | 0.739 |

Random baseline P@10: 0.152.

| Agent | gemini-3.5-flash-lite (production) | qwen3:8b (Ollama, local) |
|-------|------------------------------------|--------------------------|
| Cases passed | 22/23 | 23/23 |
| Picks meeting constraints | 74/74 | 66/66 |
| Ungrounded picks caught / shown | 1 / 0 | 0 / 0 |
| Mean tool calls | 1.17 | 1.57 |
| Tokens per run | 4,223 | 6,274 |
| Latency p50 / p95 | 3.3 / 5.9 s | 10.8 / 19.3 s |

Notes on the agent results:
- Gemini's one miss: asked "any ideas?", it recommended from the person's taste instead of asking a question.
- qwen3:8b's first run scored 22/23, because a developer-mode injection leaked part of the instructions. The output guard in `backend/assistant/guard.go` was built from that failure.

Run it against Gemini with `EVAL_SPACING_MS=20000` to stay under the free tier's 15 requests a minute.
