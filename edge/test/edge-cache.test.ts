import { afterEach, beforeAll, describe, expect, it, vi } from "vitest";
import { apiRequest, loadWorker, send, testEnv } from "./harness";
import {
  BACKEND_URL,
  MOVIE_ID,
  SITE_ORIGIN,
  createServiceAccount,
  mockUpstream,
  type ServiceAccount,
} from "./upstream";

const WORKERS_DEV = "cinematch-edge.example.workers.dev";
const CUSTOM_DOMAIN = "api.cinematch.test";

let serviceAccount: ServiceAccount;
let originCalls = 0;

beforeAll(async () => {
  serviceAccount = await createServiceAccount();
});

afterEach(() => {
  vi.restoreAllMocks();
  vi.useRealTimers();
});

const CATALOG_CACHE_CONTROL = "public, max-age=60, s-maxage=300";

/**
 * Origin that answers like the Go backend on a cacheable catalog read,
 * numbering each response so hits are visible.
 */
function goOrigin(headers: Record<string, string> = {}, status = 200) {
  return mockUpstream({
    origin: () => {
      originCalls += 1;
      return Response.json(
        { call: originCalls },
        {
          status,
          headers: {
            "Cache-Control": CATALOG_CACHE_CONTROL,
            "Access-Control-Allow-Origin": SITE_ORIGIN,
            Vary: "Origin",
            ...headers,
          },
        },
      );
    },
  });
}

// Cache API state is shared by every test in this file, so each test uses its own query.
function uniqueQuery(): string {
  return `q=${crypto.randomUUID()}`;
}

describe("edge cache", () => {
  it("serves the second identical public GET from cache", async () => {
    const upstream = goOrigin();
    const worker = await loadWorker();
    const path = `/search?${uniqueQuery()}`;

    const responses = [];
    for (let i = 0; i < 3; i++) {
      const response = await send(worker, testEnv(serviceAccount), apiRequest(path, { host: WORKERS_DEV }));
      responses.push({ cache: response.headers.get("x-edge-cache"), body: await response.json() });
    }
    expect(responses.map((response) => response.cache)).toEqual(["MISS", "HIT", "HIT"]);
    expect(new Set(responses.map((response) => JSON.stringify(response.body))).size).toBe(1);
    expect(upstream.forwarded).toHaveLength(1);
  });

  it("maps equivalent queries to one key and forwards the normalized query", async () => {
    const upstream = goOrigin();
    const worker = await loadWorker();
    const term = crypto.randomUUID();

    const first = await send(
      worker,
      testEnv(serviceAccount),
      apiRequest(`/discover?utm_source=mail&q=%20${term}%20%20noir%20&limit=5&cb=1`, { host: WORKERS_DEV }),
    );
    const second = await send(
      worker,
      testEnv(serviceAccount),
      apiRequest(`/discover?limit=5&q=${term}+noir`, { host: WORKERS_DEV }),
    );

    expect(first.headers.get("x-edge-cache")).toBe("MISS");
    expect(second.headers.get("x-edge-cache")).toBe("HIT");
    expect(upstream.forwarded.map((request) => request.url)).toEqual([
      `${BACKEND_URL}/discover?limit=5&q=${term}+noir`,
    ]);
  });

  it("shares one entry between limit=020 and limit=20 and forwards the canonical value", async () => {
    const upstream = goOrigin();
    const worker = await loadWorker();
    const offset = Math.floor(Math.random() * 1_000_000);
    const first = await send(
      worker,
      testEnv(serviceAccount),
      apiRequest(`/movies?limit=020&offset=00${offset}`, { host: WORKERS_DEV }),
    );
    const second = await send(
      worker,
      testEnv(serviceAccount),
      apiRequest(`/movies?offset=${offset}&limit=20`, { host: WORKERS_DEV }),
    );
    expect([first.headers.get("x-edge-cache"), second.headers.get("x-edge-cache")]).toEqual(["MISS", "HIT"]);
    expect(upstream.forwarded.map((request) => request.url)).toEqual([
      `${BACKEND_URL}/movies?limit=20&offset=${offset}`,
    ]);
  });

  it("forwards a non-numeric limit unchanged so Go can reject it", async () => {
    const upstream = goOrigin({}, 400);
    const worker = await loadWorker();
    await send(worker, testEnv(serviceAccount), apiRequest("/movies?limit=ten", { host: WORKERS_DEV }));
    expect(upstream.forwarded[0]?.url).toBe(`${BACKEND_URL}/movies?limit=ten`);
  });

  it.each(["Authorization", "X-Authorization"])("never caches a request carrying %s", async (header) => {
    const upstream = goOrigin();
    const worker = await loadWorker();
    const path = `/movies?limit=7&${uniqueQuery()}`;
    for (let i = 0; i < 2; i++) {
      const response = await send(
        worker,
        testEnv(serviceAccount),
        apiRequest(path, { host: CUSTOM_DOMAIN, headers: { [header]: "Bearer user" } }),
      );
      expect(response.headers.get("x-edge-cache")).toBeNull();
      await response.arrayBuffer();
    }
    expect(upstream.forwarded).toHaveLength(2);
    expect(upstream.forwarded[0]?.url).toContain("&q=");
  });

  it("does not let an authenticated response populate the cache", async () => {
    const upstream = goOrigin();
    const worker = await loadWorker();
    const path = `/search?${uniqueQuery()}`;
    await send(worker, testEnv(serviceAccount), apiRequest(path, { headers: { Authorization: "Bearer user" } }));
    const anonymous = await send(worker, testEnv(serviceAccount), apiRequest(path));
    expect(anonymous.headers.get("x-edge-cache")).toBe("MISS");
    expect(upstream.forwarded).toHaveLength(2);
  });

  it("caches only 200 responses", async () => {
    const upstream = goOrigin({}, 404);
    const worker = await loadWorker();
    const path = `/movies/${crypto.randomUUID()}`;
    for (let i = 0; i < 2; i++) {
      const response = await send(worker, testEnv(serviceAccount), apiRequest(path, { host: CUSTOM_DOMAIN }));
      expect(response.status).toBe(404);
      expect(response.headers.get("x-edge-cache")).toBe("MISS");
      await response.arrayBuffer();
    }
    expect(upstream.forwarded).toHaveLength(2);
  });

  it("does not cache a response that sets a cookie", async () => {
    const upstream = goOrigin({ "Set-Cookie": "session=abc" });
    const worker = await loadWorker();
    const path = `/search?${uniqueQuery()}`;
    await send(worker, testEnv(serviceAccount), apiRequest(path, { host: WORKERS_DEV }));
    await send(worker, testEnv(serviceAccount), apiRequest(path, { host: WORKERS_DEV }));
    expect(upstream.forwarded).toHaveLength(2);
  });

  it.each([
    ["no-store, as Go sends on fallbacks and errors", "no-store"],
    ["private", "private, s-maxage=300"],
    ["no s-maxage", "public, max-age=600"],
    ["s-maxage=0", "public, max-age=60, s-maxage=0"],
    ["no-store with s-maxage", "public, s-maxage=300, no-store"],
  ])("does not cache a 200 marked %s", async (_case, cacheControl) => {
    const upstream = goOrigin({ "Cache-Control": cacheControl });
    const put = vi.spyOn(caches.default, "put");
    const worker = await loadWorker();
    const path = `/search?${uniqueQuery()}`;
    for (let i = 0; i < 2; i++) {
      const response = await send(worker, testEnv(serviceAccount), apiRequest(path, { host: CUSTOM_DOMAIN }));
      expect(response.headers.get("x-edge-cache")).toBe("MISS");
      await response.arrayBuffer();
    }
    expect(upstream.forwarded).toHaveLength(2);
    expect(put).not.toHaveBeenCalled();
  });

  it("does not cache a 200 without Cache-Control", async () => {
    const upstream = mockUpstream({ origin: () => Response.json({ ok: true }) });
    const worker = await loadWorker();
    const path = `/movies/${MOVIE_ID}/ratings`;
    await send(worker, testEnv(serviceAccount), apiRequest(path, { host: WORKERS_DEV }));
    await send(worker, testEnv(serviceAccount), apiRequest(path, { host: WORKERS_DEV }));
    expect(upstream.forwarded).toHaveLength(2);
  });

  it("takes the TTL from the origin's s-maxage", async () => {
    vi.useFakeTimers({ toFake: ["Date"] });
    const start = Date.now();
    const upstream = goOrigin({ "Cache-Control": "public, s-maxage=10" });
    const worker = await loadWorker();
    const path = `/movies/${crypto.randomUUID()}`;

    await send(worker, testEnv(serviceAccount), apiRequest(path, { host: WORKERS_DEV }));
    vi.setSystemTime(start + 9_000);
    const fresh = await send(worker, testEnv(serviceAccount), apiRequest(path, { host: WORKERS_DEV }));
    vi.setSystemTime(start + 11_000);
    const expired = await send(worker, testEnv(serviceAccount), apiRequest(path, { host: WORKERS_DEV }));

    expect(fresh.headers.get("x-edge-cache")).toBe("HIT");
    expect(expired.headers.get("x-edge-cache")).toBe("MISS");
    expect(upstream.forwarded).toHaveLength(2);
  });

  it("rebuilds CORS on a hit for the requesting origin", async () => {
    goOrigin();
    const worker = await loadWorker();
    const path = `/search?${uniqueQuery()}`;
    await send(worker, testEnv(serviceAccount), apiRequest(path, { host: WORKERS_DEV }));

    const allowed = await send(
      worker,
      testEnv(serviceAccount),
      apiRequest(path, { host: WORKERS_DEV, headers: { Origin: "http://localhost:3000" } }),
    );
    expect(allowed.headers.get("x-edge-cache")).toBe("HIT");
    expect(allowed.headers.get("Access-Control-Allow-Origin")).toBe("http://localhost:3000");
    expect(allowed.headers.get("Vary")).toBe("Origin");

    const other = await send(
      worker,
      testEnv(serviceAccount),
      apiRequest(path, { host: WORKERS_DEV, headers: { Origin: "https://evil.test" } }),
    );
    expect(other.headers.get("Access-Control-Allow-Origin")).toBeNull();
  });

  it("skips the Cache API on workers.dev", async () => {
    goOrigin();
    const match = vi.spyOn(caches.default, "match");
    const put = vi.spyOn(caches.default, "put");
    const worker = await loadWorker();
    const path = `/search?${uniqueQuery()}`;
    await send(worker, testEnv(serviceAccount), apiRequest(path, { host: WORKERS_DEV }));
    const hit = await send(worker, testEnv(serviceAccount), apiRequest(path, { host: WORKERS_DEV }));
    expect(hit.headers.get("x-edge-cache")).toBe("HIT");
    expect(match).not.toHaveBeenCalled();
    expect(put).not.toHaveBeenCalled();
  });

  it("serves from the Cache API on a custom domain after the isolate's memory is gone", async () => {
    const upstream = goOrigin();
    const path = `/search?${uniqueQuery()}`;

    const miss = await send(await loadWorker(), testEnv(serviceAccount), apiRequest(path, { host: CUSTOM_DOMAIN }));
    const body = await miss.json();
    const hit = await send(
      await loadWorker(),
      testEnv(serviceAccount),
      apiRequest(path, { host: CUSTOM_DOMAIN, headers: { Origin: "http://localhost:3000" } }),
    );

    expect(miss.headers.get("x-edge-cache")).toBe("MISS");
    expect(hit.headers.get("x-edge-cache")).toBe("HIT");
    expect(await hit.json()).toEqual(body);
    expect(hit.headers.get("Cache-Control")).toBe(CATALOG_CACHE_CONTROL);
    expect(hit.headers.get("x-edge-origin-cache-control")).toBeNull();
    expect(hit.headers.get("Access-Control-Allow-Origin")).toBe("http://localhost:3000");
    expect(upstream.forwarded).toHaveLength(1);
  });
});
