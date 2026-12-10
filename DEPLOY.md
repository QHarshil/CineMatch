# Deploying CineMatch

The frontend runs on Vercel. The Go API and the Python ranker run as two
containers. This guide deploys both containers to Google Cloud Run, which has a
request-based always-free tier that scales to zero, so a low-traffic portfolio
app costs nothing. A no-card Render alternative is at the end.

```
Vercel (frontend)  ->  Cloud Run: cinematch-backend (Go)  ->  Cloud Run: cinematch-ranker (Python)
                                       |
                                       +-> Supabase (Postgres + pgvector)
```

The browser reaches the backend through the edge Worker (`edge/`). Both Cloud
Run services are IAM-only, so a request that skips the Worker is rejected
before a container starts and is never billed.

## Prerequisites

- The `gcloud` CLI, authenticated against a project with billing enabled
  (the free tier still requires a billing account on file):

  ```bash
  gcloud auth login
  gcloud config set project YOUR_PROJECT_ID
  gcloud services enable run.googleapis.com cloudbuild.googleapis.com artifactregistry.googleapis.com
  ```

- Region `us-central1` is used below (Cloud Run free-tier eligible).

## 1. Deploy the ranker

From the repo root:

```bash
bash deploy/cloudrun-ranker.sh
```

Cloud Run builds `ranker/Dockerfile` from source with 512 MiB, one instance,
a 30-second timeout, and `APP_ENV=production`. The trained model ships in
`ranker/model/lambdamart-v1.txt`, so the container needs no extra config.

The ranker is IAM-only. It runs as `cinematch-ranker@`, and only
`cinematch-backend@` may invoke it (`deploy/service-accounts.sh` creates the
accounts; none has a project role). A direct request gets 403 before a
container starts. The script fails if the service still allows `allUsers`.

Copy the service URL it prints (looks like
`https://cinematch-ranker-XXXXXXXX-uc.a.run.app`). That is `RANKER_URL` below.

Verify with your own identity, since project owners may invoke it:

```bash
curl -H "Authorization: Bearer $(gcloud auth print-identity-token)" \
  https://cinematch-ranker-XXXXXXXX-uc.a.run.app/health
# {"status":"ok","service":"cinematch-ranker"}
```

## 2. Deploy the Go backend

`deploy/cloudrun-backend.sh` reads secrets from the local `.env`, passes them
to Cloud Run in a temporary file outside the uploaded source, and deploys with a
120-second request timeout so assistant streams can finish. Optional keys are included only when
set, so each feature stays off without them.

```bash
ALLOWED_ORIGINS=https://cinematch.harshilc.com bash deploy/cloudrun-backend.sh
```

| `.env` key | Effect in production |
|------------|----------------------|
| `GEMINI_API_KEY` | Query embeddings with `gemini-embedding-001` for `/discover`; keyword-only without it. Create it in a Google Cloud project with no billing account (see below) |
| `EMBED_MODEL` | Optional; defaults to `gemini-embedding-001` and must match the model that embedded the catalog |
| `DEPLOY_LLM_BASE_URL`, `DEPLOY_LLM_MODEL`, `DEPLOY_LLM_API_KEY` | The assistant model; search-only answers without them |
| `DEPLOY_LLM_REASONING_EFFORT` | Set only if the provider accepts `reasoning_effort` |
| `ASSISTANT_*_DAILY_*`, `EMBED_DAILY_LIMIT` | Budgets; match them to the provider's free tier. `EMBED_DAILY_LIMIT` defaults to 950, under Gemini's 1,000 embedding requests a day |

`LLM_*` in `.env` points at a local Ollama for development, so production reads
the separate `DEPLOY_LLM_*` keys.

The backend is IAM-only too. It runs as `cinematch-backend@`, and only the
edge Worker's account, `cinematch-edge@`, may invoke it. It reads the client
IP from the Worker's `X-Client-IP` header (`CLIENT_IP_HEADER`) and calls the
ranker with an ID token from the metadata server (`RANKER_AUTH=id_token`).

Verify:

```bash
curl -H "Authorization: Bearer $(gcloud auth print-identity-token)" \
  https://cinematch-backend-XXXXXXXX-uc.a.run.app/health
# {"status":"ok","version":"0.1.0","uptime_seconds":...}
```

`/health` is liveness only. It makes no database calls; check Supabase from
its dashboard.

### Choosing a free model provider

Ollama runs the model on the machine that hosts it, so visitors cannot reach a
laptop's Ollama, and a GPU on Cloud Run is not free. A hosted free tier with an
OpenAI-compatible endpoint works with no code changes. As of September 2026:

| Provider | `DEPLOY_LLM_BASE_URL` | Free tier | Fit |
|----------|-----------------------|-----------|-----|
| Google Gemini (Flash-Lite) | `https://generativelanguage.googleapis.com/v1beta/openai` | 15 requests/min, 1,000/day | Best daily capacity. An assistant run makes 2 to 3 model calls, so about 350 runs/day. Free-tier prompts may be used to improve Google's products. |
| Groq (gpt-oss-20b, Qwen) | `https://api.groq.com/openai/v1` | 30 requests/min, 1,000/day, 8,000 tokens/min, 200,000 tokens/day | Fastest, but runs average about 6,300 tokens, so roughly one run a minute and 30 a day. |

Set the global caps just under the provider's limits: for Gemini Flash-Lite,
`ASSISTANT_DAILY_RUNS=350`; for Groq, `ASSISTANT_DAILY_TOKENS=180000`. Past a
cap, or on a provider 429, the assistant answers from search and says so.

### Guest sessions

The assistant offers "Try it as a guest", which uses Supabase anonymous sign-in.
Enable it in the Supabase dashboard under Authentication > Sign In / Providers >
"Allow anonymous sign-ins". Migration `0009_guest_users.sql` must be applied
first so guests do not collide on `email_hash`. Guests get
`ASSISTANT_GUEST_DAILY_RUNS` (default 8). Supabase rate-limits anonymous
sign-ins per IP (30 an hour by default; lower it under Authentication > Rate
Limits), and the global caps bound total spend.

Sign-in is protected by Cloudflare Turnstile, which is free:

1. Create a Turnstile widget for the site's domain in the Cloudflare dashboard.
2. Set its site key as `NEXT_PUBLIC_TURNSTILE_SITE_KEY` in Vercel and deploy
   the frontend.
3. In Supabase, under Authentication > Bot and Abuse Protection, enable CAPTCHA
   protection with Turnstile and the widget's secret key.

Supabase checks the token only after step 3. Until then anyone with the anon
key can create guests through `/auth/v1/signup`. Doing step 3 before step 2
breaks sign-in until the frontend is live.

For magic links to return to the page that asked for sign-in, the Supabase
redirect allow list needs a wildcard entry such as
`https://cinematch.harshilc.com/**`.

### Order matters

Apply migrations in number order, each before the code that uses it. On the
current release these steps depend on each other:

- `0013` closes `movies.embedding` to the browser. A frontend built before it
  reads that column for similar titles, which then come back empty, so deploy
  the frontend right after applying it.
- `0014` and `0015` add the functions the new backend calls
  (`refresh_user_embedding`, `match_movies_for_user`, and the reservation's
  global caps). Apply both before deploying the backend. The backend that is
  live now keeps working against them.
- `0017` adds the assistant's preference tables and
  `purge_expired_session_facets`, which the maintenance workflow calls. Apply
  it before the backend that reads preferences; the live backend ignores it.
- `0020` adds `title_similarities` and its refresh. Fill it with
  `go run . --refresh-similar` in `scripts/` before applying `0021`, which
  points `similar_titles` at the table. A title page built in between gets an
  empty Similar Titles row.
- Turnstile: deploy the frontend with the site key before enabling CAPTCHA in
  Supabase (see Guest sessions).
- `0023` adds `movie_ratings`, which title pages read at build time. A
  frontend build from this release fails against a database without it, so
  apply it first. Fill it after the new backend is live, because the old one
  still calls OMDb with the same key. A run makes at most 900 of the key's
  1,000 daily requests, so the first fill of about 2,060 titles takes three
  days:

  ```bash
  cd scripts
  go run . --ratings   # once a day until it logs still_due=0
  ```

  Then rebuild the frontend so the pages show the scores, and add the key as
  the `OMDB_API_KEY` repo secret for the monthly refresh.

`0022` revokes client writes on `interactions`, `ratings` and `users`. It has
no ordering constraint, because no client writes these tables.

Moving a public deployment behind the Worker:

1. `bash deploy/service-accounts.sh`, then deploy the Worker (`edge/README.md`).
   It can call the backend while the backend is still public.
2. Point the frontend at the Worker (step 3) and redeploy it.
3. `bash deploy/cloudrun-ranker.sh`. Until step 4, recommendations fall back to
   similarity order, because the old backend sends no ID token.
4. Run `deploy/cloudrun-backend.sh` right away. Between steps 2 and 4 every
   request reaches the backend from Cloudflare's addresses, so users share
   rate-limit buckets.

### Embeddings: a Gemini key without billing

Catalog and query embeddings use `gemini-embedding-001` at 1536 dimensions.
Create the key in AI Studio inside a Google Cloud project that has no billing
account, not the Cloud Run project. On a project without billing the Gemini
API stays on the free tier (for this model, 100 requests a minute, 30,000
tokens a minute and 1,000 requests a day), and a call past it gets 429 instead
of a bill. Linking a billing account to that project moves it to the paid tier. On a
429, a timeout or any other embedding error, search runs on keyword and title
matching only.

The backend caps itself at `EMBED_DAILY_LIMIT` (950) calls per UTC day, and
cached queries are free. Google's daily count resets at midnight Pacific, so
the two windows overlap; calls past Google's quota only produce 429s. The
monthly catalog refresh draws on the same quota, about 200 texts.

### Switching embeddings from OpenAI to Gemini

Query vectors are only comparable with catalog vectors from the same model, so
the catalog moves first and the backend second. Put the new key in `.env` and
in the GitHub repository secrets as `GEMINI_API_KEY` before you start; the
monthly refresh reads it.

1. Apply `migrations/0016_embedding_model.sql` in the Supabase SQL editor. It
   adds `movies.embedding_model`, which the seeder and the re-embed write.
2. Re-embed the catalog with the new key:

   ```bash
   cd scripts
   go run . --reembed --dry-run   # rows to re-embed, run time, free-tier days
   go run . --reembed
   ```

   About 2,000 titles take two free-tier days, about 11 minutes of run time on
   each. When it stops on a 429, run it again after midnight Pacific; it skips
   finished rows. It is done when it logs `catalog re-embedded` and
   `taste vectors rebuilt`.
3. Verify every row:

   ```sql
   select embedding_model, count(*), count(*) filter (where embedding is null) as without_vector
   from public.movies
   group by 1;
   ```

   Expect one row, `gemini-embedding-001`, with `without_vector` at 0.
4. Deploy the backend with `deploy/cloudrun-backend.sh`. It reads
   `GEMINI_API_KEY` from `.env`.
5. Remove `OPENAI_API_KEY` from the GitHub secrets and from `.env`, then revoke
   it in the OpenAI dashboard. `--env-vars-file` replaces every variable on the
   service, so step 4 already removed it from Cloud Run. List the names to
   confirm without printing values:

   ```bash
   gcloud run services describe cinematch-backend --region us-central1 --format=json \
     | jq -r '.spec.template.spec.containers[0].env[].name'
   ```

Between steps 2 and 4 the deployed backend still embeds queries with
`text-embedding-3-small` while the catalog holds a mix of both models. A
re-embedded title scores close to random against an OpenAI query vector, so
the semantic ranker in `/discover` returns noise for them, and once the
re-embed finishes it returns noise for every title. Keyword and title matching
are unaffected, and reciprocal rank fusion still puts exact titles and typo
matches first. For You and similar titles compare catalog vectors with each
other, so they are mixed during step 2 and consistent once the re-embed has
rebuilt the taste vectors. Keep the window short by deploying as soon as step 3
passes.

## 3. Point the frontend at the new backend

In the Vercel project settings, set the environment variable and redeploy
(`NEXT_PUBLIC_*` values are inlined at build time, so a redeploy is required):

```bash
# from the frontend/ directory, or set it in the Vercel dashboard
vercel env add NEXT_PUBLIC_API_URL production
# value: the Worker URL, https://cinematch-edge.<account>.workers.dev
vercel --prod
```

`next.config.ts` reads `NEXT_PUBLIC_API_URL` into the CSP `connect-src`, so the
browser is allowed to call the Worker once this is set and rebuilt.

## 4. End-to-end check

1. Open your deployed frontend and run a search. Search hits the Go backend, so
   a result list confirms the backend is reachable.
2. Sign in, like a few movies, open For You. A personalized list confirms the
   full two-stage path (retrieval, then ranker) is live.

## Catalog refresh

`refresh-catalog.yml` adds new releases on the 1st of each month, and the
seeder then recomputes every title's stored similar titles. The workflow next
stores OMDb scores for up to 900 titles, unchecked titles first by popularity,
then those checked over 25 days ago.
`/movie/[id]` pages are built at deploy time and never regenerated, so a new
title's page is a 404, and changed ratings and similar titles stay as they
were, until the next production build. The workflow's rebuild step requests that build
through a Vercel deploy hook stored as the `VERCEL_DEPLOY_HOOK` repo secret.
Deploy hooks need the Vercel project connected to its Git repository. Without
the secret the step only warns, and a manual `vercel --prod` from the repo root
publishes the new pages.

`maintenance.yml` deletes stale guests twice a week, which also keeps the free
Supabase project from pausing. GitHub disables scheduled workflows in a public
repository after 60 days without activity, so re-enable it from the Actions
tab after a quiet period.

## Keeping it warm

Cloud Run scales to zero, so the first request after an idle period pays a one
to three second cold start. Because the free tier is request-based, a cheap way
to avoid that during the day is a free uptime monitor (UptimeRobot,
cron-job.org) pinging the backend's `/health` through the Worker every 10
minutes. The ranker is private, so it warms on the first recommendation. Do not set
`--min-instances 1`: a pinned warm instance is billed and would leave the free
tier.

## Supabase memory and disk IO

The free Nano instance has 431 MB of RAM for Postgres and Supabase's own
services, and Supabase's generated config gave Postgres 224 MB of
`shared_buffers` for a 60 MB database. Most of that sat in swap, and swap
reads count against the instance's disk IO budget, which is about 43 Mbps
(5.4 MB/s) at baseline with a short daily burst. On 2026-12-05 the root disk
read 2.3 MB/s while idle and 8 to 24 MB/s for minutes after a single title
page rebuild, and Supabase warned that the budget was running out.

Two changes followed. Title pages read stored neighbours and are built only at
deploy (migrations 0020 and 0021, `--refresh-similar` in `scripts/`). And
`shared_buffers` is overridden to 64 MB, which still holds the whole
database; reads past it come from the OS page cache, which the kernel can drop
without writing to swap:

```bash
supabase --experimental postgres-config get --remote=<project-ref>
supabase --experimental postgres-config update --remote=<project-ref> --config shared_buffers=64MB --yes
supabase --experimental postgres-config delete --remote=<project-ref> --config shared_buffers --yes
```

`update` and `delete` restart Postgres, which took about 10 s. The override
also applies after a compute upgrade, so delete it when moving off Nano. The
Prometheus endpoint at `/customer/v1/privileged/metrics` (basic auth
`service_role` and the secret key) shows swap (`node_vmstat_pswpin`,
`node_vmstat_pswpout`) and per-disk reads; its values refresh about once a
minute, so compare samples a few minutes apart.

Every frontend build renders all 2,060 title pages with four or five Supabase
requests each, about 8,800 in all. On 2026-12-10 UTC the ten minutes around
one such build averaged 10 MB/s of root-disk reads, twice the baseline.
`frontend/vercel.json` therefore turns off Git-triggered builds for every
branch except `main`, so pushing a feature branch builds nothing.

## Tracing

Assistant runs can be traced with OpenTelemetry. It is off by default.

- **Locally:** `docker compose -f deploy/otel/compose.yaml up -d`, then run the
  backend with `TRACE_EXPORTER=otlp`. Jaeger is at http://localhost:16686, and
  raw spans land in `deploy/otel/out/traces.jsonl`.
- **Production:** set `DEPLOY_TRACE_EXPORTER=gcp` in `.env` and rerun
  `deploy/cloudrun-backend.sh`. The script enables the Cloud Trace and
  Telemetry APIs and grants the backend's service account
  `roles/telemetry.tracesWriter` on the project. Only reserved assistant runs
  are traced, at most 40 spans each, so even 1,000 runs a day stay far under
  Cloud Trace's 2.5 million free spans a month per billing account.

## Cost protection

Cloud Run bills pay-as-you-go with no built-in hard cap, so the deploy commands
above include the guardrails that bound spend:

- `--max-instances 1` keeps the backend and the ranker to one container each.
  This is the main cost ceiling: past it, a traffic flood gets 429/503
  responses and no new containers start.
- `--min-instances 0` means no charge while idle.
- Request timeouts (30 s for the ranker, 120 s for the backend so assistant
  streams can finish) stop a single slow request from accruing minutes of CPU.
- The Worker rate-limits per IP before a request reaches Cloud Run, and the Go
  API limits again (60 req/min per IP, tighter per endpoint).

### Free-tier budget

Cloud Run's free tier is 180,000 vCPU-seconds, 360,000 GiB-seconds and 2
million requests a month. CPU runs out first: about 6,000 vCPU-seconds a day.
A request is billed for its whole duration, at least 100 ms, and an assistant
stream for as long as it is open. The caps split that day:

| Consumer | Cap | Typical cost per day at the cap |
|----------|-----|---------------------------------|
| Assistant streams | `ASSISTANT_DAILY_SECONDS=2400`, held at the 75 s run timeout per run in flight | 2,400 s at most |
| Everything else that reaches Cloud Run | `ORIGIN_DAILY_BUDGET=8000` requests at the Worker | about 2,400 s at 0.3 s per request |
| Ranker, cold starts, kill switch | none | the remaining ~1,200 s |

Edge cache hits never reach Cloud Run. Past a cap the site still serves its
static pages from Vercel; the API answers 503 until 00:00 UTC, and the
assistant answers from search. A flood can make the API unavailable for the
rest of the day, but it cannot bill.

These caps bound cost in real time. The backstop that guarantees a hard ceiling
is a budget that disables billing when breached. Run all of this against the
dedicated CineMatch project.

After enabling the APIs in step 1, run `deploy/cloudrun-killswitch.sh`. It
prints Console instructions for the budget if the CLI form is unavailable.

### 1. Enable the APIs the kill switch needs

```bash
gcloud services enable \
  cloudbilling.googleapis.com cloudfunctions.googleapis.com \
  pubsub.googleapis.com eventarc.googleapis.com run.googleapis.com \
  cloudbuild.googleapis.com artifactregistry.googleapis.com
```

### 2. What the script sets up

- A Pub/Sub topic, `cinematch-billing-alerts`, that the budget publishes to.
- A dedicated account, `cinematch-killswitch@`, holding
  `roles/billing.projectManager` on the project. Nothing else runs as it.
- The function in `deploy/billing-killswitch/`, running as that account, with
  `COST_CEILING` (default 0.01 in the billing account's currency). It detaches
  billing when the reported cost exceeds the ceiling.
- `run.invoker` on the function for that account. The trigger delivers alerts
  as it, and without the grant every alert is rejected with 403.
- A budget in the billing account's currency with thresholds at 1% and 100%,
  so the first cent of spend fires an alert.

Check it end to end without detaching billing:

```bash
gcloud pubsub topics publish cinematch-billing-alerts --message '{"costAmount":0,"budgetAmount":1}'
gcloud functions logs read cinematch-billing-killswitch --gen2 --region us-central1 --limit 5
# cost 0 within ceiling 0.01; no action
```

### Notes

- `--max-instances` is the real-time cap; the kill switch is the backstop.
  Budget data refreshes a few times a day, so the kill switch can lag by hours.
  The two together keep worst-case spend tiny.
- Disabling billing stops the whole project, which is why CineMatch should be
  its own project. Re-enabling billing is manual: relink the billing account in
  the Console when you want to bring it back.
- Test the switch without spending real money by publishing a fake breach:

  ```bash
  gcloud pubsub topics publish cinematch-billing-alerts \
    --message '{"costAmount":999,"budgetAmount":5}'
  ```

  Check the function logs, then relink billing if it disabled the project.

## No-card alternative: Render

Render needs no credit card but spins services down after 15 minutes of
inactivity, so the first request takes 30 to 60 seconds. Create two Web Services
from this repo, set the root directory to `backend/` and `ranker/`, runtime
Docker, and the same environment variables as above. Render injects `PORT`,
which both services already honor.
