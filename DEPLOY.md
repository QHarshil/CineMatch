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
| `OPENAI_API_KEY` | Embedding search on `/discover`; keyword-only without it |
| `DEPLOY_LLM_BASE_URL`, `DEPLOY_LLM_MODEL`, `DEPLOY_LLM_API_KEY` | The assistant model; search-only answers without them |
| `DEPLOY_LLM_REASONING_EFFORT` | Set only if the provider accepts `reasoning_effort` |
| `ASSISTANT_*_DAILY_*`, `EMBED_DAILY_LIMIT` | Budgets; match them to the provider's free tier |
| `OMDB_API_KEY` | IMDb and Rotten Tomatoes ratings |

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
current release three steps depend on each other:

- `0013` closes `movies.embedding` to the browser. A frontend built before it
  reads that column for similar titles, which then come back empty, so deploy
  the frontend right after applying it.
- `0014` and `0015` add the functions the new backend calls
  (`refresh_user_embedding`, `match_movies_for_user`, and the reservation's
  global caps). Apply both before deploying the backend. The backend that is
  live now keeps working against them.
- Turnstile: deploy the frontend with the site key before enabling CAPTCHA in
  Supabase (see Guest sessions).

Moving a public deployment behind the Worker:

1. `bash deploy/service-accounts.sh`, then deploy the Worker (`edge/README.md`).
   It can call the backend while the backend is still public.
2. Point the frontend at the Worker (step 3) and redeploy it.
3. `bash deploy/cloudrun-ranker.sh`. Until step 4, recommendations fall back to
   similarity order, because the old backend sends no ID token.
4. Run `deploy/cloudrun-backend.sh` right away. Between steps 2 and 4 every
   request reaches the backend from Cloudflare's addresses, so users share
   rate-limit buckets.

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

`refresh-catalog.yml` adds new releases on the 1st of each month.
`/movie/[id]` pages are built at deploy time, so a new title's page is a 404
until the next production build. The workflow's last step requests that build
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
