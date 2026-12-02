import { describe, expect, it } from "vitest";
import {
  ResponseLru,
  cacheApiResponse,
  cacheTtlSeconds,
  normalizedQuery,
  restoreOriginHeaders,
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

  it("returns an empty string for routes without params", () => {
    expect(normalizedQuery(new URLSearchParams("limit=5"), [])).toBe("");
  });
});

describe("cacheTtlSeconds", () => {
  it.each([
    [null, 300],
    ["no-store", 300],
    ["max-age=60", 300],
    ["public, s-maxage=600", 600],
    ["S-MAXAGE=45, max-age=0", 45],
    ['s-maxage="120"', 120],
    ["s-maxage=0", 0],
    ["x-s-maxage=10", 300],
  ])("reads %s as %i seconds", (cacheControl, ttl) => {
    expect(cacheTtlSeconds(cacheControl, 300)).toBe(ttl);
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
