# edge

Cloudflare Worker in front of the CineMatch Go API. Cloud Run runs with `--no-allow-unauthenticated`, so a browser can reach the API only through this Worker. It runs on the Workers Free plan, which stops serving at 100,000 requests a day (error 1027), so a flood is capped at the edge. It is also the first rate limit, so most abusive traffic never reaches Cloud Run.

## Request flow

```
browser
  |
  v
Worker (cinematch-edge)
  1. path allowlist ............... 404 for anything the Go router does not serve
  2. OPTIONS ...................... preflight answered here, same policy as cors.go
  3. method per route ............. 405 with Allow
  4. rate limit, IPv4 or IPv6 /64  429, Retry-After: 60
  5. body cap, 10 KB .............. 413, checked on Content-Length and while streaming
  6. public GET cache ............. HIT from the isolate LRU, then the Cache API
  7. global daily origin budget ... 503 until 00:00 UTC once spent
  8. Google ID token, forward ..... 502 if the token endpoint or Cloud Run is unreachable
  |
  |  X-Serverless-Authorization: Bearer <ID token for the service account>
  |  Authorization / X-Authorization: <Supabase JWT, untouched>
  |  X-Client-IP: <CF-Connecting-IP>
  v
Cloud Run: BACKEND_URL
```

`/events` and `/metrics` never reach Cloud Run. The Worker answers them with their own preflight, method check, rate limit and, for `/events`, a 4 KB body cap (see [Product events](#product-events)). Steps 1 to 6 never contact Cloud Run, so only cache misses and uncached routes reach step 7. Origin responses pass through unchanged, including the `text/event-stream` body of `POST /assistant`, which is returned unread so each event reaches the browser as Go flushes it. Every response the Worker generates itself (404, 405, 413, 429, 502, 503, cache hits) carries CORS headers for allowed origins.

## Routes

| Path | Methods | Rate tier | Edge cache |
|---|---|---|---|
| `/health` | GET | default | no |
| `/movies` | GET | default | origin s-maxage |
| `/movies/{id}` | GET | default | origin s-maxage |
| `/search` | GET | search | origin s-maxage |
| `/discover` | GET | search | origin s-maxage |
| `/recommend` | GET | recommend | no |
| `/interactions` | GET, POST | default, write | no |
| `/ratings` | PUT | write | no |
| `/assistant` | POST | assistant | no |
| `/assistant/usage` | GET | default | no |
| `/assistant/preferences/forget` | POST | write | no |
| `/assistant/preferences/keep` | POST | write | no |
| `/events` | POST | events | Worker only, never forwarded |
| `/metrics` | GET | default | Worker only, browser `max-age=300` |

`{id}` must be a UUID; it is lowercased before forwarding so case variants share a cache key. `/lab/*` returns 404 until the lab service is deployed IAM-only.

## Rate limits

One [rate limiting binding](https://developers.cloudflare.com/workers/runtime-apis/bindings/rate-limit/) per tier, since limit and period are fixed per binding. The key is `<tier>:<client>`, where the client is the `CF-Connecting-IP` address for IPv4 and its /64 for IPv6, as in Go's `ipHash`. One subscriber usually holds a whole /64, so per-address keys would let it rotate through unlimited buckets.

| Tier | Requests per 60 s | Matches |
|---|---|---|
| assistant | 6 | POST `/assistant` |
| recommend | 10 | `/recommend` |
| write | 20 | POST `/interactions`, PUT `/ratings`, POST `/assistant/preferences/forget` and `/keep` |
| search | 30 | `/search`, `/discover` |
| events | 30 | POST `/events` |
| default | 60 | everything else |

Counts are kept per Cloudflare location and are eventually consistent, so a client spread across locations can exceed a limit briefly. Each tier matches the Go limiter for the same routes, and the default tier matches Go's global `RATE_LIMIT_RPM` of 60, so a request Go would refuse is refused at the edge before Cloud Run bills for it. Preflights are answered before the rate limit and never reach Cloud Run.

## Caching

Only unauthenticated GETs to `/movies`, `/movies/{id}`, `/search` and `/discover` are cached. A request carrying `Authorization` or `X-Authorization` always goes to the origin.

- **Key.** Only the params the handler reads are kept (`limit`, `offset` for `/movies`; `q`, `limit` for `/search`; `q`, `limit`, `type`, `genre`, `year_min`, `year_max`, `runtime_max`, `rating_min`, `lang` for `/discover`), first value wins as with Go's `Query().Get`, whitespace is collapsed, empty values are dropped, integer params (`limit`, `offset`, `year_min`, `year_max`, `runtime_max`) are rewritten in canonical decimal so `limit=020` and `limit=20` share an entry, and names are sorted. A non-numeric value for an integer param passes through so Go can reject it. The normalized query is also what the origin receives, so a cached body always matches its key and cache-busting params do not reach Cloud Run.
- **What is stored.** Only what the origin marks shareable: a 200 without `Set-Cookie` whose `Cache-Control` has `s-maxage` above zero and no `no-store`, `private` or `no-cache`. The TTL is that `s-maxage`. Go sends `public, max-age=..., s-maxage=...` on cacheable catalog reads and `no-store` on fallbacks and errors, so a degraded response from the popular cache is never stored. The stored copy keeps the origin's `Cache-Control` for the browser on a hit.
- **Where.** A per-isolate LRU (500 entries, 8 MB, entries up to 256 KB) always, plus the Cache API except on `*.workers.dev`. Cloudflare documents a working Cache API only for Workers on custom domains, so on `workers.dev` the LRU is the only layer. Both are local to one location, and nothing purges them; an edited movie shows up after its TTL.
- **CORS on hits.** Stored copies drop `Access-Control-*` and `Vary`, and the Worker rebuilds them for each requesting origin.
- `x-edge-cache: HIT` or `MISS` marks every cacheable request.

## Gemini region gate

Gemini's free tier may not serve users in the European Economic Area, Switzerland or the United Kingdom. `src/region.ts` lists those countries by the code in `request.cf.country`, plus Tor and unknown addresses. For those visitors, POST `/assistant` gets a 451 with a message the assistant page shows. `/discover` reaches the backend with `X-Keyword-Only: 1`, so the query is matched by keywords and title without an embedding, and those results are cached under their own key. The Worker drops `X-Keyword-Only` from every client request.

## Origin budget

The rate limits are per IP and per Cloudflare location, so enough IPs could still send more than Cloud Run's free CPU allowance (about 6,000 vCPU-seconds a day) can serve. `ORIGIN_DAILY_BUDGET` (default 8000) caps the requests forwarded to Cloud Run per UTC day across every location and IP. Cache hits, preflights and edge errors do not count.

The count lives in a SQLite-backed Durable Object, one instance per UTC date (`getByName("2026-12-02")`), so every location shares it and it resets at midnight UTC without cleanup code. The object is created with `locationHint: "enam"`, near Cloud Run in us-central1, instead of near whoever sends the day's first miss. Each forward costs one RPC that counts and checks in a single SQL upsert; once an isolate sees the day spent it answers 503 without asking again. Past the budget the Worker returns 503 with `Retry-After` set to the seconds left until 00:00 UTC and `{"error":"daily capacity reached, try again after 00:00 UTC"}`. If the counter cannot be reached the Worker fails closed with 502. `ORIGIN_DAILY_BUDGET=0` refuses every forward.

## Origin auth

`GCP_SA_KEY` holds the JSON key of a service account with `roles/run.invoker` on the backend Cloud Run service. The Worker signs an RS256 JWT with WebCrypto (`iss` and `sub` the service-account email, `aud` `https://oauth2.googleapis.com/token`, `target_audience` the origin of `BACKEND_URL`), exchanges it with the `urn:ietf:params:oauth:grant-type:jwt-bearer` grant for an `id_token`, and caches that until 5 minutes before its `exp`. The key is imported once per isolate. Cloud Run checks `X-Serverless-Authorization` and strips its signature before the request reaches Go, which reads the Supabase JWT from `Authorization` or the `X-Authorization` copy the frontend also sends. Any client-sent `X-Serverless-Authorization` or `X-Client-IP` is replaced.

The audience must be the `run.app` URL; Cloud Run does not accept a custom domain as `aud`. Logs carry the route and an error message, never request bodies, tokens or key material.

## Product events

`POST /events` takes a batch of up to 20 events (4 KB) from the frontend's `src/lib/telemetry.ts` and writes one [Analytics Engine](https://developers.cloudflare.com/analytics/analytics-engine/) data point per event to the `cinematch_events` dataset. The data point layout is at the top of `src/events.ts`. Nothing reaches Cloud Run or Supabase.

- **Visitor.** The index is the first 64 bits of SHA-256 over a daily random salt, the site host, the IP truncated to /24 (IPv4) or /48 (IPv6), and the User-Agent. The salt is stored in KV and expires 10 minutes after its UTC day ends. After that, nobody can join hashes across days or recompute one from an address. Until the cron writes the first salt, events are written with an empty index.
- **Refused.** Origins outside `ALLOWED_ORIGINS` get 403. A beacon with `Sec-GPC: 1`, `DNT: 1` or `X-No-Count: 1` gets 204 and nothing is written.
- **API writes.** When `POST /interactions` answers 200 with `"action":"added"`, or `PUT /ratings` answers 200 with `"action":"saved"`, the Worker writes the interaction type from the reply, or `rate` with the score from the request, and sets `blob9` to `api`. The index hashes the JWT's `sub` with the same daily salt; a 200 means Go verified the token. An account counts once a day whatever browser or address it uses. If `Authorization` and `X-Authorization` carry different tokens, the index is empty. The Worker skips writes without an allowed Origin, or with `Sec-GPC: 1` or `DNT: 1` from the browser or `X-No-Count: 1` from the frontend. Only these rows count toward the north star, and visitor counts leave them out.
- **Bots.** Crawler User-Agents, crawler ASNs and requests without `Accept-Language` are written with a reason in `blob5` and left out at query time.
- **Trust.** Beacons come from browsers, so a script can forge them, each with a new User-Agent and so a new visitor. The events tier holds one address to 600 beacon data points a minute. Discoveries need a signed-in account, guests included, and each account counts once a day. Treat the numbers as a product signal.

The cron (`0 * * * *`) writes today's and tomorrow's salts, then runs five queries through the `ANALYTICS_SQL` binding and stores the result in KV as one JSON snapshot (`src/metrics.ts`). If a query fails, the previous snapshot stays. `GET /metrics` serves that snapshot, or 503 with `Retry-After: 3600` before the first run. The frontend's `/product` page renders it.

The binding speaks the [Analytics SQL API](https://developers.cloudflare.com/analytics/sql-api/) dialect, which differs from the older Analytics Engine SQL endpoint: the dataset is `events.analyticsEngine.cinematch_events`, the binding supplies the account scope, every query needs a lower `timestamp` bound, `max()` and `min()` are refused, and parentheses may nest at most two deep. `count()` and `countIf()` are weighted for sampling by the API. `count(DISTINCT index1)` is not, but Analytics Engine samples per index, so only a hash with many events in a day can lose any. `test/metrics.test.ts` checks each query against these rules. The fake binding in the tests cannot run SQL, so check the first live snapshot after a deploy that changes a query.

## Free-plan limits it relies on

From [Workers limits](https://developers.cloudflare.com/workers/platform/limits/):

- 100,000 requests a day, reset at midnight UTC. Past that the Worker returns error 1027 instead of running.
- 10 ms CPU per request. Waiting on `fetch()` does not count, and there is no duration limit while the client stays connected, so a 75 s assistant stream costs only the CPU spent proxying it.
- 50 subrequests per request, Cache API calls included. A request makes at most five: the cache lookup and store on public GETs, the budget counter, the token exchange and the origin. A counted write skips the cache and may add a KV read for the day's salt.
- 128 MB memory per isolate, which bounds the LRU.

From [Durable Objects pricing](https://developers.cloudflare.com/durable-objects/platform/pricing/), the Free plan includes SQLite-backed Durable Objects only, with 100,000 requests, 13,000 GB-s of duration, 5 million rows read and 100,000 rows written a day, and 5 GB stored in total. Past a limit, operations fail with an error; the limits reset at 00:00 UTC. The budget uses one request, one row read and at most one row written per forward, and Worker requests are capped at 100,000 a day, so it stays inside all of them.

From [Analytics Engine pricing](https://developers.cloudflare.com/analytics/analytics-engine/pricing/), the Free plan includes 100,000 data points written and 10,000 read queries a day. The cron uses 120 queries a day. One client at the events rate limit can write 600 data points a minute, so a flood can use up the day's writes; nothing is billed on the Free plan, and that day's numbers come out low. [KV](https://developers.cloudflare.com/kv/platform/pricing/) on Free allows 100,000 reads and 1,000 writes a day; the cron writes about 25 times a day, and isolates cache the salt for the day and the snapshot for 5 minutes.

## Configuration

| Name | Kind | Value |
|---|---|---|
| `BACKEND_URL` | var | `run.app` URL of the main Cloud Run service |
| `ALLOWED_ORIGINS` | var | comma-separated site origins, as in the Go backend; `http://localhost:3000` when empty |
| `ORIGIN_DAILY_BUDGET` | var | requests forwarded to Cloud Run per UTC day; `8000` |
| `GCP_SA_KEY` | secret | service-account key JSON |

`wrangler.toml` holds `.invalid` placeholders, so a deploy that omits the real values fails closed with 502. The six `namespace_id` values must be unique within the Cloudflare account.

Bindings besides the rate limiters: `EVENTS` (Analytics Engine dataset `cinematch_events`), `ANALYTICS_SQL` (queries that dataset without an API token), `PRODUCT_KV` (salts and the snapshot) and `ORIGIN_BUDGET` (Durable Object).

## Tests

```sh
npm ci
npm test            # vitest inside workerd via @cloudflare/vitest-plugin
npm run typecheck   # generates worker-configuration.d.ts, then runs tsc
```

Outbound `fetch` is mocked, so the tests need no network and no Cloudflare account. The rate-limit tests use the bindings from `wrangler.toml`, simulated by Miniflare.

## Deploy

From `edge/`, with a logged-in wrangler and gcloud. The key goes from gcloud into the secret without touching disk, and a failed `gcloud` leaves the current secret in place. Run the first two lines only to set or rotate the key, then delete the old key with `gcloud iam service-accounts keys delete`; each account holds at most 10 keys.

```sh
key=$(gcloud iam service-accounts keys create - \
  --iam-account "cinematch-edge@<project>.iam.gserviceaccount.com") \
  && printf %s "$key" | npx wrangler secret put GCP_SA_KEY
npx wrangler deploy \
  --var BACKEND_URL:https://<backend>.run.app \
  --var ALLOWED_ORIGINS:https://<site origin>
```

The first deploy applies the `v1` migration that creates the `OriginBudget` Durable Object class. Analytics Engine must be enabled once for the account in the Cloudflare dashboard, or the deploy fails with code 10089; it creates the dataset on the first write. Then point the frontend's API base URL at the Worker and redeploy Cloud Run with `--no-allow-unauthenticated`.
