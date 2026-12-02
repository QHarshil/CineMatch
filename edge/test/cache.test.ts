import { describe, expect, it } from "vitest";
import {
  ResponseLru,
  cacheApiResponse,
  normalizedQuery,
  restoreOriginHeaders,
  sharedCacheTtl,
  storableHeaders,
  type CachedResponse,
} from "../src/cache";

const DISCOVER_PARAMS = ["genre", "lang", "limit", "q", "rating_min", "runtime_max", "type", "year_max", "year_min"];

function cached(bodyBytes: number, expiresAt = Number.MAX_SAFE_INTEGER): CachedResponse {
  return { status: 200, headers: [], body: new ArrayBuffer(bodyBytes), expiresAt };
}

describe("normalizedQuery", () => {
  it("keeps only the handler's params, sorted, with whitespace collapsed", () => {
    const search = new URLSearchParams("utm_source=mail&q=%20slow%20%20burn%09sci-fi%20&limit=5&type=movie&_=123");
    expect(normalizedQuery(search, DISCOVER_PARAMS)).toBe("limit=5&q=slow+burn+sci-fi&type=movie");
  });

  it("maps reordered and padded variants to one key", () => {
    const variants = ["q=heat&limit=10", "limit=10&q=heat", "limit=10&q=++heat+&cb=1", "q=heat&limit=10&limit=99"];
    const keys = new Set(variants.map((query) => normalizedQuery(new URLSearchParams(query), ["limit", "q"])));
    expect([...keys]).toEqual(["limit=10&q=heat"]);
  });

  it("uses the first value of a repeated param, as Go's Query().Get does", () => {
    expect(normalizedQuery(new URLSearchParams("q=first&q=second"), ["q"])).toBe("q=first");
  });

  it("drops empty values, which the handlers treat as absent", () => {
    expect(normalizedQuery(new URLSearchParams("q=%20%20&limit=&offset=20"), ["limit", "offset", "q"])).toBe(
      "offset=20",
    );
  });

  it.each([
    ["limit=020", "limit=20"],
    ["limit=+20", "limit=20"],
    ["offset=0000", "offset=0"],
    ["offset=-0", "offset=0"],
    ["year_min=-01990", "year_min=-1990"],
    ["runtime_max=%20090%20", "runtime_max=90"],
    ["year_max=2024&year_min=1990", "year_max=2024&year_min=1990"],
  ])("writes integer params in canonical decimal: %s", (query, normalized) => {
    expect(normalizedQuery(new URLSearchParams(query), DISCOVER_PARAMS.concat("offset").sort())).toBe(normalized);
  });

  it.each(["limit=ten", "limit=1e3", "limit=20.0", "limit=0x14", "limit=2_0", "limit=--2"])(
    "leaves the non-integer %s for Go to reject",
    (query) => {
      expect(normalizedQuery(new URLSearchParams(query), ["limit"])).toBe(new URLSearchParams(query).toString());
    },
  );

  it("does not rewrite numeric text in other params", () => {
    expect(normalizedQuery(new URLSearchParams("q=007&rating_min=07.50"), DISCOVER_PARAMS)).toBe(
      "q=007&rating_min=07.50",
    );
  });

  it("returns an empty string for routes without params", () => {
    expect(normalizedQuery(new URLSearchParams("limit=5"), [])).toBe("");
  });
});

describe("sharedCacheTtl", () => {
  it.each([
    ["public, max-age=60, s-maxage=300", 300],
    ["S-MAXAGE=45, max-age=0", 45],
    ['s-maxage="120"', 120],
  ])("caches %s for %i seconds", (cacheControl, ttl) => {
    expect(sharedCacheTtl(cacheControl)).toBe(ttl);
  });

  it.each([
    null,
    "",
    "no-store",
    "public, max-age=600",
    "s-maxage=0",
    "s-maxage=abc",
    "x-s-maxage=10",
    "public, s-maxage=300, no-store",
    "private, s-maxage=300",
    'private="Set-Cookie", s-maxage=300',
    "no-cache, s-maxage=300",
  ])("refuses to cache %s", (cacheControl) => {
    expect(sharedCacheTtl(cacheControl)).toBeNull();
  });
});

describe("storableHeaders", () => {
  it("drops CORS and Vary, which depend on the requesting origin", () => {
    const headers = new Headers({
      "Access-Control-Allow-Origin": "https://cinematch.test",
      "Access-Control-Allow-Credentials": "true",
      Vary: "Origin",
      "Content-Type": "application/json",
      "Cache-Control": "no-store",
    });
    expect(storableHeaders(headers)).toEqual([
      ["cache-control", "no-store"],
      ["content-type", "application/json"],
    ]);
  });
});

describe("ResponseLru", () => {
  it("evicts the least recently used entry past the entry limit", () => {
    const lru = new ResponseLru(2, 1024);
    lru.set("a", cached(10));
    lru.set("b", cached(10));
    expect(lru.get("a", 0)).toBeDefined();
    lru.set("c", cached(10));
    expect(lru.get("b", 0)).toBeUndefined();
    expect(lru.get("a", 0)).toBeDefined();
    expect(lru.get("c", 0)).toBeDefined();
  });

  it("evicts until the new entry fits the byte budget", () => {
    const lru = new ResponseLru(10, 100);
    lru.set("a", cached(40));
    lru.set("b", cached(40));
    lru.set("c", cached(40));
    expect(lru.get("a", 0)).toBeUndefined();
    expect(lru.get("b", 0)).toBeDefined();
    expect(lru.get("c", 0)).toBeDefined();
  });

  it("skips entries larger than the per-entry cap without evicting others", () => {
    const lru = new ResponseLru(10, 1024 * 1024);
    lru.set("small", cached(10));
    lru.set("huge", cached(300 * 1024));
    expect(lru.get("huge", 0)).toBeUndefined();
    expect(lru.get("small", 0)).toBeDefined();
  });

  it("frees the bytes of a replaced key", () => {
    const lru = new ResponseLru(10, 100);
    lru.set("a", cached(30));
    lru.set("b", cached(30));
    lru.set("a", cached(30));
    lru.set("c", cached(40));
    expect(lru.get("a", 0)).toBeDefined();
    expect(lru.get("b", 0)).toBeDefined();
    expect(lru.get("c", 0)).toBeDefined();
  });

  it("drops expired entries", () => {
    const lru = new ResponseLru(10, 1024);
    lru.set("a", cached(10, 1_000));
    expect(lru.get("a", 999)).toBeDefined();
    expect(lru.get("a", 1_000)).toBeUndefined();
    expect(lru.get("a", 0)).toBeUndefined();
  });
});

describe("Cache API round trip", () => {
  it("stores with an honored TTL and restores the origin's Cache-Control", async () => {
    const entry: CachedResponse = {
      status: 200,
      headers: [
        ["cache-control", "no-store"],
        ["content-type", "application/json"],
      ],
      body: new TextEncoder().encode('{"ok":true}').buffer as ArrayBuffer,
      expiresAt: 0,
    };
    const stored = cacheApiResponse(entry, 3600);
    expect(stored.headers.get("Cache-Control")).toBe("public, max-age=3600");

    const restored = restoreOriginHeaders(stored.headers);
    expect(restored.get("Cache-Control")).toBe("no-store");
    expect([...restored.keys()].filter((name) => name.startsWith("x-edge"))).toEqual([]);
    expect(await stored.text()).toBe('{"ok":true}');
  });

  it("removes the stored Cache-Control when the origin sent none", () => {
    const stored = cacheApiResponse({ status: 200, headers: [], body: new ArrayBuffer(0), expiresAt: 0 }, 60);
    expect(restoreOriginHeaders(stored.headers).has("Cache-Control")).toBe(false);
  });
});
