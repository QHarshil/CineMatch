export type RateTier = "assistant" | "recommend" | "write" | "search" | "default";

export type EdgeMethod = "GET" | "POST" | "PUT";

/** Cacheable route. Whether and how long to cache comes from the origin's s-maxage. */
export interface CachePolicy {
  /** Query parameters the Go handler reads, sorted. Anything else is dropped from the cache key. */
  params: readonly string[];
}

interface RouteSpec {
  /** Allowed methods and the rate-limit tier each one counts against. */
  methods: Partial<Record<EdgeMethod, RateTier>>;
  cache?: CachePolicy;
}

export interface ResolvedRoute extends RouteSpec {
  /** Path forwarded to the Go router, with movie IDs lowercased. */
  path: string;
}

const UUID_PATTERN = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;

const MOVIE_PATH = /^\/movies\/([^/]+)(\/ratings)?$/;

// Mirrors backend/main.go. Param lists come from the handlers in backend/handlers.
const FIXED_ROUTES = new Map<string, RouteSpec>([
  ["/health", { methods: { GET: "default" } }],
  ["/movies", { methods: { GET: "default" }, cache: { params: ["limit", "offset"] } }],
  ["/search", { methods: { GET: "search" }, cache: { params: ["limit", "q"] } }],
  [
    "/discover",
    {
      methods: { GET: "search" },
      cache: { params: ["genre", "lang", "limit", "q", "rating_min", "runtime_max", "type", "year_max", "year_min"] },
    },
  ],
  ["/recommend", { methods: { GET: "recommend" } }],
  ["/interactions", { methods: { GET: "default", POST: "write" } }],
  ["/ratings", { methods: { PUT: "write" } }],
  ["/assistant", { methods: { POST: "assistant" } }],
  ["/assistant/usage", { methods: { GET: "default" } }],
  ["/assistant/preferences/forget", { methods: { POST: "write" } }],
  ["/assistant/preferences/keep", { methods: { POST: "write" } }],
]);

// Covers /movies/{id} and /movies/{id}/ratings.
const MOVIE_ROUTE: RouteSpec = { methods: { GET: "default" }, cache: { params: [] } };

/** Matches a request path against the API allowlist. Returns null for anything the Go router does not serve. */
export function resolveRoute(pathname: string): ResolvedRoute | null {
  const fixed = FIXED_ROUTES.get(pathname);
  if (fixed) return { ...fixed, path: pathname };

  const movie = MOVIE_PATH.exec(pathname);
  const movieId = movie?.[1];
  if (movie && movieId && UUID_PATTERN.test(movieId)) {
    const ratings = movie[2] ?? "";
    return { ...MOVIE_ROUTE, path: `/movies/${movieId.toLowerCase()}${ratings}` };
  }
  return null;
}

/** Returns the tier for an allowed method, or null when the route does not accept it. */
export function rateTierFor(route: ResolvedRoute, method: string): RateTier | null {
  return Object.hasOwn(route.methods, method) ? (route.methods[method as EdgeMethod] ?? null) : null;
}
