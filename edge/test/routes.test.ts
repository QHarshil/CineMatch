import { describe, expect, it } from "vitest";
import { rateTierFor, resolveRoute } from "../src/routes";

const MOVIE_ID = "3f2b8c1e-9a4d-4e6f-8b7a-1c2d3e4f5a6b";

describe("resolveRoute", () => {
  it.each([
    "/health",
    "/movies",
    `/movies/${MOVIE_ID}`,
    `/movies/${MOVIE_ID}/ratings`,
    "/search",
    "/discover",
    "/recommend",
    "/interactions",
    "/ratings",
    "/assistant",
    "/assistant/usage",
    "/assistant/preferences/forget",
    "/assistant/preferences/keep",
  ])("allows %s", (path) => {
    expect(resolveRoute(path)).toMatchObject({ path });
  });

  it.each([
    "/",
    "/admin",
    "/healthz",
    "/movies/",
    "//movies",
    "/movies/123",
    `/movies/${MOVIE_ID}x`,
    `/movies/${MOVIE_ID}/cast`,
    "/movies/not-a-uuid/ratings",
    "/assistant/usage/extra",
    "/assistant/preferences",
    "/assistant/preferences/forget/extra",
    "/lab",
    "/lab/",
    "/lab/assistant",
    `/lab/movies/${MOVIE_ID}`,
    "/labs/health",
  ])("rejects %s", (path) => {
    expect(resolveRoute(path)).toBeNull();
  });

  it("lowercases movie IDs so case variants share a cache key", () => {
    const upper = MOVIE_ID.toUpperCase();
    expect(resolveRoute(`/movies/${upper}/ratings`)).toMatchObject({ path: `/movies/${MOVIE_ID}/ratings` });
  });

  it("lists cache params sorted, so normalized keys come out sorted", () => {
    for (const path of ["/movies", "/search", "/discover", `/movies/${MOVIE_ID}`]) {
      const params = resolveRoute(path)?.cache?.params ?? [];
      expect([...params].sort(), path).toEqual(params);
    }
  });

  it("marks only the public reads as cacheable", () => {
    const cacheable = ["/movies", `/movies/${MOVIE_ID}`, `/movies/${MOVIE_ID}/ratings`, "/search", "/discover"];
    const uncached = [
      "/health",
      "/recommend",
      "/interactions",
      "/ratings",
      "/assistant",
      "/assistant/usage",
      "/assistant/preferences/forget",
      "/assistant/preferences/keep",
    ];
    for (const path of cacheable) expect(resolveRoute(path)?.cache, path).toBeDefined();
    for (const path of uncached) expect(resolveRoute(path)?.cache, path).toBeUndefined();
  });
});

describe("rateTierFor", () => {
  it.each([
    ["POST", "/assistant", "assistant"],
    ["GET", "/recommend", "recommend"],
    ["POST", "/interactions", "write"],
    ["PUT", "/ratings", "write"],
    ["POST", "/assistant/preferences/forget", "write"],
    ["POST", "/assistant/preferences/keep", "write"],
    ["GET", "/search", "search"],
    ["GET", "/discover", "search"],
    ["GET", "/interactions", "default"],
    ["GET", "/assistant/usage", "default"],
    ["GET", "/movies", "default"],
    ["GET", "/health", "default"],
  ])("puts %s %s in the %s tier", (method, path, tier) => {
    const route = resolveRoute(path);
    expect(route).not.toBeNull();
    if (route) expect(rateTierFor(route, method)).toBe(tier);
  });

  it.each([
    ["DELETE", "/movies"],
    ["POST", "/movies"],
    ["GET", "/assistant"],
    ["PUT", "/interactions"],
    ["GET", "/assistant/preferences/forget"],
    ["DELETE", "/assistant/preferences/forget"],
    ["HEAD", "/health"],
    ["constructor", "/health"],
  ])("refuses %s %s", (method, path) => {
    const route = resolveRoute(path);
    expect(route).not.toBeNull();
    if (route) expect(rateTierFor(route, method)).toBeNull();
  });
});
