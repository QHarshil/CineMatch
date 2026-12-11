import { reserveOriginRequest, secondsUntilUtcMidnight } from "./budget";
import {
  EDGE_CACHE_HEADER,
  ResponseLru,
  cacheApiResponse,
  normalizedQuery,
  restoreOriginHeaders,
  sharedCacheTtl,
  storableHeaders,
} from "./cache";
import { rateLimitSubject } from "./clientip";
import { applyEdgeCors, parseAllowedOrigins, preflightResponse } from "./cors";
import {
  API_SOURCE,
  MAX_EVENTS_BODY_BYTES,
  acceptedWriteEvent,
  accountHash,
  botReason,
  countingRefused,
  deviceClass,
  parseEventBatch,
  verifiedAccountId,
  visitorHash,
  writeEvents,
  type RequestContext,
} from "./events";
import { fetchOriginIdToken } from "./idtoken";
import { readProductSnapshot, refreshProductSnapshot, saltFor } from "./metrics";
import { ASSISTANT_RESTRICTED_MESSAGE, KEYWORD_ONLY_HEADER, geminiRestricted } from "./region";
import { rateTierFor, resolveRoute, type CachePolicy, type RateTier, type ResolvedRoute } from "./routes";

// Matches MaxBodySize(10 * 1024) in backend/main.go.
const MAX_BODY_BYTES = 10 * 1024;

const RATE_LIMITERS = {
  assistant: "RATE_LIMIT_ASSISTANT",
  recommend: "RATE_LIMIT_RECOMMEND",
  write: "RATE_LIMIT_WRITE",
  search: "RATE_LIMIT_SEARCH",
  default: "RATE_LIMIT_DEFAULT",
  events: "RATE_LIMIT_EVENTS",
} as const satisfies Record<RateTier | "events", keyof Env>;

// Served by the Worker itself; Cloud Run has no such routes.
const EVENTS_PATH = "/events";
const METRICS_PATH = "/metrics";

// API writes whose success the Worker records as product events.
const COUNTED_WRITES = new Set(["POST /interactions", "PUT /ratings"]);

// Bounded well under the 128 MB isolate limit.
const responseLru = new ResponseLru(500, 8 * 1024 * 1024);

const BODY_TOO_LARGE = Symbol("body too large");

export { OriginBudget } from "./budget";

interface EdgeRequest {
  request: Request;
  url: URL;
  route: ResolvedRoute;
  allowedOrigins: ReadonlySet<string>;
  clientIp: string | null;
  env: Env;
  /** Search without Gemini: the visitor is in a country its free tier may not serve. */
  keywordOnly: boolean;
}

export default {
  async fetch(request, env, ctx): Promise<Response> {
    const url = new URL(request.url);
    const allowedOrigins = parseAllowedOrigins(env.ALLOWED_ORIGINS);

    if (url.pathname === EVENTS_PATH) return acceptEvents(request, env, allowedOrigins);
    if (url.pathname === METRICS_PATH) return serveProductSnapshot(request, env, allowedOrigins);

    const route = resolveRoute(url.pathname);
    if (!route) return edgeError(request, allowedOrigins, 404, "not found");
    if (request.method === "OPTIONS") return preflightResponse(request, allowedOrigins);

    const tier = rateTierFor(route, request.method);
    if (!tier) {
      const allow = [...Object.keys(route.methods), "OPTIONS"].join(", ");
      return edgeError(request, allowedOrigins, 405, "method not allowed", { Allow: allow });
    }

    const restricted = geminiRestricted(request.cf?.country);
    if (restricted && route.path === "/assistant") {
      return edgeError(request, allowedOrigins, 451, ASSISTANT_RESTRICTED_MESSAGE);
    }

    const clientIp = request.headers.get("CF-Connecting-IP");
    if (!(await withinRateLimit(env, tier, clientIp))) return rateLimited(request, allowedOrigins);

    const body = await readCappedBody(request);
    if (body === BODY_TOO_LARGE) return edgeError(request, allowedOrigins, 413, "request body too large");

    const keywordOnly = restricted && route.path === "/discover";
    const edge: EdgeRequest = { request, url, route, allowedOrigins, clientIp, env, keywordOnly };
    if (route.cache && request.method === "GET" && !carriesCredentials(request.headers)) {
      return serveCacheable(edge, route.cache, ctx);
    }
    const refusal = await spendOriginBudget(edge);
    if (refusal) return refusal;
    const upstream = await fetchOrigin(edge, route.path + url.search, body);
    if (!upstream) return edgeError(request, allowedOrigins, 502, "service unavailable");
    if (upstream.status === 200 && countsWrite(edge)) {
      ctx.waitUntil(countAcceptedWrite(edge, body, upstream.clone()));
    }
    return upstream;
  },

  async scheduled(controller, env): Promise<void> {
    await refreshProductSnapshot(env, controller.scheduledTime);
  },
} satisfies ExportedHandler<Env>;

async function withinRateLimit(env: Env, tier: keyof typeof RATE_LIMITERS, clientIp: string | null): Promise<boolean> {
  const subject = clientIp ? rateLimitSubject(clientIp) : "unknown";
  const { success } = await env[RATE_LIMITERS[tier]].limit({ key: `${tier}:${subject}` });
  return success;
}

function rateLimited(request: Request, allowedOrigins: ReadonlySet<string>): Response {
  return edgeError(request, allowedOrigins, 429, "rate limit exceeded", { "Retry-After": "60" });
}

/**
 * Writes a beacon's product events to Analytics Engine. Requests without an
 * allowed Origin get 403, and a browser that refuses counting gets nothing
 * written. Answers 204 whenever the batch is accepted, even if empty.
 */
async function acceptEvents(request: Request, env: Env, allowedOrigins: ReadonlySet<string>): Promise<Response> {
  if (request.method === "OPTIONS") return preflightResponse(request, allowedOrigins);
  if (request.method !== "POST") {
    return edgeError(request, allowedOrigins, 405, "method not allowed", { Allow: "POST, OPTIONS" });
  }
  const origin = request.headers.get("Origin");
  if (!origin || !allowedOrigins.has(origin.toLowerCase())) {
    return edgeError(request, allowedOrigins, 403, "origin not allowed");
  }
  if (countingRefused(request.headers)) return noContent(request, allowedOrigins);

  const clientIp = request.headers.get("CF-Connecting-IP");
  if (!(await withinRateLimit(env, "events", clientIp))) return rateLimited(request, allowedOrigins);

  const body = await readCappedBody(request, MAX_EVENTS_BODY_BYTES);
  if (body === BODY_TOO_LARGE) return edgeError(request, allowedOrigins, 413, "request body too large");
  const batch = parseEventBatch(body ? new TextDecoder().decode(body) : "");
  if (!batch) return edgeError(request, allowedOrigins, 400, "invalid event batch");
  if (batch.events.length === 0) return noContent(request, allowedOrigins);

  const salt = await todaysSalt(env);
  const userAgent = request.headers.get("User-Agent") ?? "";
  const visitor = salt && clientIp ? await visitorHash(salt, new URL(origin).host, clientIp, userAgent) : "";
  writeEvents(env.EVENTS, batch, eventContext(request, visitor, ""));
  return noContent(request, allowedOrigins);
}

/** Whether this is a write the Worker counts, from the site, by a browser that allows counting. */
function countsWrite({ request, route, allowedOrigins }: EdgeRequest): boolean {
  if (!COUNTED_WRITES.has(`${request.method} ${route.path}`) || countingRefused(request.headers)) return false;
  const origin = request.headers.get("Origin");
  return origin !== null && allowedOrigins.has(origin.toLowerCase());
}

/** Records an interaction or rating the backend accepted, keyed by the account so it counts once a day. */
async function countAcceptedWrite(edge: EdgeRequest, requestBody: Uint8Array | null, reply: Response): Promise<void> {
  const { request, route, env } = edge;
  try {
    const requestText = requestBody ? new TextDecoder().decode(requestBody) : "";
    const event = acceptedWriteEvent(route.path, requestText, await reply.text());
    if (!event) return;
    const accountId = verifiedAccountId(request.headers);
    const salt = accountId ? await todaysSalt(env) : null;
    const account = salt ? await accountHash(salt, accountId) : "";
    writeEvents(
      env.EVENTS,
      { events: [event], signedIn: true, referrer: "" },
      eventContext(request, account, API_SOURCE),
    );
  } catch (error) {
    console.error("api write count failed", { path: route.path, error: errorMessage(error) });
  }
}

async function todaysSalt(env: Env): Promise<string | null> {
  try {
    return await saltFor(env.PRODUCT_KV, Date.now());
  } catch (error) {
    console.error("salt read failed", { error: errorMessage(error) });
    return null;
  }
}

function eventContext(request: Request, visitor: string, source: string): RequestContext {
  const country = request.cf?.country;
  return {
    visitor,
    country: typeof country === "string" ? country : "",
    bot: botReason(request.headers, request.cf?.asn),
    device: deviceClass(request.headers),
    source,
  };
}

/** The hourly product snapshot for the /product page. 503 until the cron has run once. */
async function serveProductSnapshot(
  request: Request,
  env: Env,
  allowedOrigins: ReadonlySet<string>,
): Promise<Response> {
  if (request.method === "OPTIONS") return preflightResponse(request, allowedOrigins);
  if (request.method !== "GET") {
    return edgeError(request, allowedOrigins, 405, "method not allowed", { Allow: "GET, OPTIONS" });
  }
  if (!(await withinRateLimit(env, "default", request.headers.get("CF-Connecting-IP")))) {
    return rateLimited(request, allowedOrigins);
  }

  let body: string | null;
  try {
    body = await readProductSnapshot(env.PRODUCT_KV, Date.now());
  } catch (error) {
    console.error("product snapshot read failed", { error: errorMessage(error) });
    return edgeError(request, allowedOrigins, 502, "service unavailable");
  }
  if (body === null) {
    return edgeError(request, allowedOrigins, 503, "no snapshot yet", { "Retry-After": "3600" });
  }
  const headers = new Headers({ "Content-Type": "application/json", "Cache-Control": "public, max-age=300" });
  applyEdgeCors(headers, request.headers.get("Origin"), allowedOrigins);
  return new Response(body, { status: 200, headers });
}

function noContent(request: Request, allowedOrigins: ReadonlySet<string>): Response {
  const headers = new Headers();
  applyEdgeCors(headers, request.headers.get("Origin"), allowedOrigins);
  return new Response(null, { status: 204, headers });
}

async function serveCacheable(edge: EdgeRequest, policy: CachePolicy, ctx: ExecutionContext): Promise<Response> {
  const { request, url, route, allowedOrigins } = edge;
  const query = normalizedQuery(url.searchParams, policy.params);
  const search = query ? `?${query}` : "";
  // Keyword-only results are stored apart, so Gemini-ranked results never
  // reach a restricted visitor from the cache, and the reverse.
  const keyPrefix = edge.keywordOnly ? "/keyword-only" : "";
  const cacheKey = `${url.origin}${keyPrefix}${route.path}${search}`;
  const requestOrigin = request.headers.get("Origin");
  const now = Date.now();

  const memoryHit = responseLru.get(cacheKey, now);
  if (memoryHit) {
    return cacheHit(memoryHit.body, memoryHit.status, new Headers(memoryHit.headers), requestOrigin, allowedOrigins);
  }

  // Cloudflare documents a working Cache API only for custom domains, so
  // workers.dev relies on the in-memory LRU alone.
  const useCacheApi = !url.hostname.endsWith(".workers.dev");
  if (useCacheApi) {
    const stored = await caches.default.match(cacheKey);
    if (stored) {
      return cacheHit(stored.body, stored.status, restoreOriginHeaders(stored.headers), requestOrigin, allowedOrigins);
    }
  }

  const refusal = await spendOriginBudget(edge);
  if (refusal) return refusal;
  // Forwarding the normalized query keeps the cached body identical to what
  // the origin returns for every URL that maps to this key.
  const upstream = await fetchOrigin(edge, route.path + search, null);
  if (!upstream) return edgeError(request, allowedOrigins, 502, "service unavailable");

  const ttl = sharedCacheTtl(upstream.headers.get("Cache-Control"));
  if (upstream.status !== 200 || upstream.headers.has("Set-Cookie") || ttl === null) {
    const passthrough = new Response(upstream.body, upstream);
    passthrough.headers.set(EDGE_CACHE_HEADER, "MISS");
    return passthrough;
  }

  const body = await upstream.arrayBuffer();
  const cached = { status: 200, headers: storableHeaders(upstream.headers), body, expiresAt: now + ttl * 1000 };
  responseLru.set(cacheKey, cached);
  if (useCacheApi) {
    ctx.waitUntil(
      caches.default.put(cacheKey, cacheApiResponse(cached, ttl)).catch((error: unknown) => {
        console.error("edge cache put failed", { path: route.path, error: errorMessage(error) });
      }),
    );
  }
  const response = new Response(body, upstream);
  response.headers.set(EDGE_CACHE_HEADER, "MISS");
  return response;
}

function cacheHit(
  body: ArrayBuffer | ReadableStream | null,
  status: number,
  headers: Headers,
  requestOrigin: string | null,
  allowedOrigins: ReadonlySet<string>,
): Response {
  applyEdgeCors(headers, requestOrigin, allowedOrigins);
  headers.set(EDGE_CACHE_HEADER, "HIT");
  return new Response(body, { status, headers });
}

/**
 * Counts this forward against the global daily budget, so a few IPs cannot
 * push Cloud Run past its free tier. Returns the response to send instead
 * when the budget is spent (503) or the counter is unreachable (502).
 */
async function spendOriginBudget(edge: EdgeRequest): Promise<Response | null> {
  const { request, route, allowedOrigins, env } = edge;
  const now = Date.now();
  try {
    if (await reserveOriginRequest(env, now)) return null;
  } catch (error) {
    console.error("origin budget check failed", { path: route.path, error: errorMessage(error) });
    return edgeError(request, allowedOrigins, 502, "service unavailable");
  }
  return edgeError(request, allowedOrigins, 503, "daily capacity reached, try again after 00:00 UTC", {
    "Retry-After": String(secondsUntilUtcMidnight(now)),
  });
}

/**
 * Sends the request to Cloud Run with an ID token for the service account.
 * The client's Authorization header (the Supabase JWT) is left untouched;
 * Cloud Run checks X-Serverless-Authorization instead and strips its signature.
 * Returns null when the origin or the token endpoint cannot be reached.
 */
async function fetchOrigin(edge: EdgeRequest, pathAndQuery: string, body: Uint8Array | null): Promise<Response | null> {
  const { request, route, clientIp, env, keywordOnly } = edge;
  try {
    const origin = new URL(env.BACKEND_URL).origin;
    const token = await fetchOriginIdToken(env.GCP_SA_KEY, origin);

    const headers = new Headers(request.headers);
    // Google's front end routes on Host, so the client's value must not reach it.
    headers.delete("Host");
    headers.delete("X-Client-IP");
    if (clientIp) headers.set("X-Client-IP", clientIp);
    headers.delete(KEYWORD_ONLY_HEADER);
    if (keywordOnly) headers.set(KEYWORD_ONLY_HEADER, "1");
    headers.set("X-Serverless-Authorization", `Bearer ${token}`);

    // The body is returned unread, so text/event-stream from /assistant
    // streams through as the origin flushes it.
    return await fetch(origin + pathAndQuery, { method: request.method, headers, body, redirect: "manual" });
  } catch (error) {
    console.error("origin request failed", { path: route.path, error: errorMessage(error) });
    return null;
  }
}

/** Reads the body up to the cap, so oversized uploads are refused before the origin is contacted. */
async function readCappedBody(
  request: Request,
  maxBytes = MAX_BODY_BYTES,
): Promise<Uint8Array | null | typeof BODY_TOO_LARGE> {
  if (Number(request.headers.get("Content-Length")) > maxBytes) return BODY_TOO_LARGE;
  if (!request.body) return null;

  const reader = request.body.getReader();
  const chunks: Uint8Array[] = [];
  let received = 0;
  for (let chunk = await reader.read(); !chunk.done; chunk = await reader.read()) {
    received += chunk.value.byteLength;
    if (received > maxBytes) {
      await reader.cancel();
      return BODY_TOO_LARGE;
    }
    chunks.push(chunk.value);
  }

  const body = new Uint8Array(received);
  let offset = 0;
  for (const chunk of chunks) {
    body.set(chunk, offset);
    offset += chunk.byteLength;
  }
  return body;
}

function carriesCredentials(headers: Headers): boolean {
  return headers.has("Authorization") || headers.has("X-Authorization");
}

function edgeError(
  request: Request,
  allowedOrigins: ReadonlySet<string>,
  status: number,
  message: string,
  extraHeaders: Record<string, string> = {},
): Response {
  const headers = new Headers({ "Content-Type": "application/json", ...extraHeaders });
  applyEdgeCors(headers, request.headers.get("Origin"), allowedOrigins);
  return new Response(JSON.stringify({ error: message }), { status, headers });
}

function errorMessage(error: unknown): string {
  return error instanceof Error ? error.message : String(error);
}
