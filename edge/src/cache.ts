export const EDGE_CACHE_HEADER = "x-edge-cache";

// The stored copy's Cache-Control is rewritten to max-age=<s-maxage> so the
// Cache API keeps it exactly as long as the LRU does. The origin's value,
// whose max-age is meant for browsers, is parked here and restored on a hit.
const ORIGIN_CACHE_CONTROL_HEADER = "x-edge-origin-cache-control";

const MAX_ENTRY_BYTES = 256 * 1024;

export interface CachedResponse {
  status: number;
  headers: [string, string][];
  body: ArrayBuffer;
  expiresAt: number;
}

// Params the handlers read with boundedIntParam, which uses strconv.Atoi and
// so accepts a sign and leading zeros.
const INTEGER_PARAMS = new Set(["limit", "offset", "runtime_max", "year_max", "year_min"]);

/**
 * Builds the query string for a cache key and for the origin request: only
 * the params the handler reads, first value wins (as with Go's Query().Get),
 * whitespace collapsed, empty values dropped, integers in canonical decimal.
 * Params come out in the order of the list, which routes.ts keeps sorted.
 */
export function normalizedQuery(search: URLSearchParams, params: readonly string[]): string {
  const kept: [string, string][] = [];
  for (const name of params) {
    const value = search.get(name)?.replace(/\s+/g, " ").trim();
    if (value) kept.push([name, INTEGER_PARAMS.has(name) ? canonicalInteger(value) : value]);
  }
  return new URLSearchParams(kept).toString();
}

/** Rewrites "020" or "+20" as "20". Anything Atoi would reject passes through so Go can return its 400. */
function canonicalInteger(value: string): string {
  const match = /^([+-]?)0*(\d+)$/.exec(value);
  const digits = match?.[2];
  if (!digits) return value;
  return match[1] === "-" && digits !== "0" ? `-${digits}` : digits;
}

/**
 * Seconds the edge may keep a response, or null when it must not store it.
 * Go marks cacheable catalog reads with s-maxage and fallbacks with no-store,
 * so the edge caches only on an explicit s-maxage above zero. no-cache is
 * refused too, since the edge never revalidates.
 */
export function sharedCacheTtl(cacheControl: string | null): number | null {
  let sMaxAge: number | null = null;
  for (const directive of (cacheControl ?? "").split(",")) {
    const separator = directive.indexOf("=");
    const name = (separator === -1 ? directive : directive.slice(0, separator)).trim().toLowerCase();
    if (name === "no-store" || name === "private" || name === "no-cache") return null;
    if (name === "s-maxage") {
      const value = directive
        .slice(separator + 1)
        .trim()
        .replace(/^"(.*)"$/, "$1");
      sMaxAge = /^\d+$/.test(value) ? Number(value) : null;
    }
  }
  return sMaxAge !== null && sMaxAge > 0 ? sMaxAge : null;
}

/** Origin headers worth replaying. CORS and Vary are rebuilt per request, since a key is shared across origins. */
export function storableHeaders(headers: Headers): [string, string][] {
  return [...headers].filter(([name]) => !name.startsWith("access-control-") && name !== "vary");
}

/** Per-isolate LRU so hot keys skip the origin where the Cache API does nothing, such as on workers.dev. */
export class ResponseLru {
  readonly #entries = new Map<string, CachedResponse & { size: number }>();
  readonly #maxEntries: number;
  readonly #maxBytes: number;
  #bytes = 0;

  constructor(maxEntries: number, maxBytes: number) {
    this.#maxEntries = maxEntries;
    this.#maxBytes = maxBytes;
  }

  get(key: string, now: number): CachedResponse | undefined {
    const entry = this.#entries.get(key);
    if (!entry) return undefined;
    this.#entries.delete(key);
    if (entry.expiresAt <= now) {
      this.#bytes -= entry.size;
      return undefined;
    }
    this.#entries.set(key, entry);
    return entry;
  }

  set(key: string, response: CachedResponse): void {
    const size = response.body.byteLength + response.headers.reduce((sum, [n, v]) => sum + n.length + v.length, 0);
    if (size > MAX_ENTRY_BYTES || size > this.#maxBytes) return;
    this.#remove(key);
    while (this.#entries.size >= this.#maxEntries || this.#bytes + size > this.#maxBytes) {
      const oldest = this.#entries.keys().next();
      if (oldest.done) break;
      this.#remove(oldest.value);
    }
    this.#entries.set(key, { ...response, size });
    this.#bytes += size;
  }

  #remove(key: string): void {
    const entry = this.#entries.get(key);
    if (!entry) return;
    this.#entries.delete(key);
    this.#bytes -= entry.size;
  }
}

/** Response stored in the Cache API, with a Cache-Control it will honor for ttl seconds. */
export function cacheApiResponse(cached: CachedResponse, ttlSeconds: number): Response {
  const headers = new Headers(cached.headers);
  const originCacheControl = headers.get("Cache-Control");
  if (originCacheControl !== null) headers.set(ORIGIN_CACHE_CONTROL_HEADER, originCacheControl);
  headers.set("Cache-Control", `public, max-age=${ttlSeconds}`);
  return new Response(cached.body, { status: cached.status, headers });
}

/** Undoes cacheApiResponse so a Cache API hit carries the origin's own Cache-Control. */
export function restoreOriginHeaders(stored: Headers): Headers {
  const headers = new Headers(stored);
  const originCacheControl = headers.get(ORIGIN_CACHE_CONTROL_HEADER);
  headers.delete(ORIGIN_CACHE_CONTROL_HEADER);
  if (originCacheControl === null) headers.delete("Cache-Control");
  else headers.set("Cache-Control", originCacheControl);
  return headers;
}
