export type RateTier = "assistant" | "recommend" | "write" | "search" | "default";

export type EdgeMethod = "GET" | "POST" | "PUT";

export interface CachePolicy {
  /** Seconds to keep a 200 when the origin sends no s-maxage. */
  defaultTtl: number;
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
  ["/movies", { methods: { GET: "default" }, cache: { defaultTtl: 300, params: ["limit", "offset"] } }],
  ["/search", { methods: { GET: "search" }, cache: { defaultTtl: 300, params: ["limit", "q"] } }],
  [
    "/discover",
    {
      methods: { GET: "search" },
      cache: {
        defaultTtl: 300,
        params: ["genre", "lang", "limit", "q", "rating_min", "runtime_max", "type", "year_max", "year_min"],
      },
    },
  ],
  ["/recommend", { methods: { GET: "recommend" } }],
  ["/interactions", { methods: { GET: "default", POST: "write" } }],
  ["/ratings", { methods: { PUT: "write" } }],
  ["/assistant", { methods: { POST: "assistant" } }],
  ["/assistant/usage", { methods: { GET: "default" } }],
]);

const MOVIE_ROUTE: RouteSpec = { methods: { GET: "default" }, cache: { defaultTtl: 3600, params: [] } };

const MOVIE_RATINGS_ROUTE: RouteSpec = { methods: { GET: "default" }, cache: { defaultTtl: 86400, params: [] } };

/** Matches a request path against the API allowlist. Returns null for anything the Go router does not serve. */
export function resolveRoute(pathname: string): ResolvedRoute | null {
  const fixed = FIXED_ROUTES.get(pathname);
  if (fixed) return { ...fixed, path: pathname };

  const movie = MOVIE_PATH.exec(pathname);
  const movieId = movie?.[1];
  if (movie && movieId && UUID_PATTERN.test(movieId)) {
    const ratings = movie[2] ?? "";
    const spec = ratings ? MOVIE_RATINGS_ROUTE : MOVIE_ROUTE;
    return { ...spec, path: `/movies/${movieId.toLowerCase()}${ratings}` };
  }
  return null;
}

/** Returns the tier for an allowed method, or null when the route does not accept it. */
export function rateTierFor(route: ResolvedRoute, method: string): RateTier | null {
  return Object.hasOwn(route.methods, method) ? (route.methods[method as EdgeMethod] ?? null) : null;
}
