// Same policy as backend/middleware/cors.go, minus DELETE, which the edge never forwards.
const ALLOWED_METHODS = new Set(["GET", "POST", "PUT"]);
const ALLOWED_HEADERS = new Set([
  "accept",
  "authorization",
  "x-authorization",
  "content-type",
  "x-request-id",
  "x-no-count",
]);
const EXPOSED_HEADERS = "X-Request-ID";
const PREFLIGHT_MAX_AGE_SECONDS = "300";
const DEFAULT_ORIGIN = "http://localhost:3000";

/** Parses ALLOWED_ORIGINS the way ParseOrigins does: comma separated, trailing slashes dropped, localhost when empty. */
export function parseAllowedOrigins(raw: string | undefined): ReadonlySet<string> {
  const origins = new Set<string>();
  for (const part of (raw ?? "").split(",")) {
    const origin = part.trim().replace(/\/+$/, "").toLowerCase();
    if (origin) origins.add(origin);
  }
  return origins.size > 0 ? origins : new Set([DEFAULT_ORIGIN]);
}

function isAllowedOrigin(origin: string | null, allowed: ReadonlySet<string>): origin is string {
  return origin !== null && allowed.has(origin.toLowerCase());
}

/** Adds the actual-request CORS headers chi/cors would set, for responses the edge generates or replays from cache. */
export function applyEdgeCors(headers: Headers, origin: string | null, allowed: ReadonlySet<string>): void {
  headers.append("Vary", "Origin");
  if (!isAllowedOrigin(origin, allowed)) return;
  headers.set("Access-Control-Allow-Origin", origin);
  headers.set("Access-Control-Expose-Headers", EXPOSED_HEADERS);
  headers.set("Access-Control-Allow-Credentials", "true");
}

/**
 * Answers a preflight at the edge. Like chi/cors it always returns 200 and
 * leaves out the Allow-* headers when the origin, method or a requested
 * header is not allowed, so the browser blocks the real request.
 */
export function preflightResponse(request: Request, allowed: ReadonlySet<string>): Response {
  const headers = new Headers();
  headers.append("Vary", "Origin");
  headers.append("Vary", "Access-Control-Request-Method");
  headers.append("Vary", "Access-Control-Request-Headers");

  const origin = request.headers.get("Origin");
  const method = (request.headers.get("Access-Control-Request-Method") ?? "").toUpperCase();
  const requestedHeaders = (request.headers.get("Access-Control-Request-Headers") ?? "")
    .split(",")
    .map((name) => name.trim())
    .filter((name) => name !== "");

  const permitted =
    isAllowedOrigin(origin, allowed) &&
    ALLOWED_METHODS.has(method) &&
    requestedHeaders.every((name) => ALLOWED_HEADERS.has(name.toLowerCase()));

  if (permitted) {
    headers.set("Access-Control-Allow-Origin", origin);
    headers.set("Access-Control-Allow-Methods", method);
    if (requestedHeaders.length > 0) headers.set("Access-Control-Allow-Headers", requestedHeaders.join(", "));
    headers.set("Access-Control-Allow-Credentials", "true");
    headers.set("Access-Control-Max-Age", PREFLIGHT_MAX_AGE_SECONDS);
  }
  return new Response(null, { status: 200, headers });
}
