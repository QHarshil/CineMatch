import { describe, expect, it } from "vitest";
import { rateTierFor, resolveRoute } from "../src/routes";

const MOVIE_ID = "3f2b8c1e-9a4d-4e6f-8b7a-1c2d3e4f5a6b";

describe("resolveRoute", () => {
  it.each([
    ["/health", "backend", "/health"],
    ["/movies", "backend", "/movies"],
    [`/movies/${MOVIE_ID}`, "backend", `/movies/${MOVIE_ID}`],
    [`/movies/${MOVIE_ID}/ratings`, "backend", `/movies/${MOVIE_ID}/ratings`],
    ["/search", "backend", "/search"],
    ["/discover", "backend", "/discover"],
    ["/recommend", "backend", "/recommend"],
    ["/interactions", "backend", "/interactions"],
    ["/ratings", "backend", "/ratings"],
    ["/assistant", "backend", "/assistant"],
    ["/assistant/usage", "backend", "/assistant/usage"],
    ["/lab/assistant", "lab", "/assistant"],
    [`/lab/movies/${MOVIE_ID}/ratings`, "lab", `/movies/${MOVIE_ID}/ratings`],
  ])("routes %s to the %s service as %s", (path, target, originPath) => {
    expect(resolveRoute(path)).toMatchObject({ target, originPath, publicPath: path });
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
    "/lab",
    "/lab/",
    "/lab/lab/health",
    "/labs/health",
  ])("rejects %s", (path) => {
    expect(resolveRoute(path)).toBeNull();
  });

  it("lowercases movie IDs so case variants share a cache key", () => {
    const upper = MOVIE_ID.toUpperCase();
    expect(resolveRoute(`/lab/movies/${upper}`)).toMatchObject({
      originPath: `/movies/${MOVIE_ID}`,
      publicPath: `/lab/movies/${MOVIE_ID}`,
    });
  });

  it("lists cache params sorted, so normalized keys come out sorted", () => {
    for (const path of ["/movies", "/search", "/discover", `/movies/${MOVIE_ID}`]) {
      const params = resolveRoute(path)?.cache?.params ?? [];
      expect([...params].sort(), path).toEqual(params);
    }
  });

  it("marks only the public reads as cacheable", () => {
    const cacheable = ["/movies", `/movies/${MOVIE_ID}`, `/movies/${MOVIE_ID}/ratings`, "/search", "/discover"];
    const uncached = ["/health", "/recommend", "/interactions", "/ratings", "/assistant", "/assistant/usage"];
    for (const path of cacheable) expect(resolveRoute(path)?.cache, path).toBeDefined();
    for (const path of uncached) expect(resolveRoute(path)?.cache, path).toBeUndefined();
  });
});

describe("rateTierFor", () => {
  it.each([
    ["POST", "/assistant", "assistant"],
    ["POST", "/lab/assistant", "assistant"],
    ["GET", "/recommend", "recommend"],
    ["POST", "/interactions", "write"],
    ["PUT", "/ratings", "write"],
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
    ["HEAD", "/health"],
    ["constructor", "/health"],
  ])("refuses %s %s", (method, path) => {
    const route = resolveRoute(path);
    expect(route).not.toBeNull();
    if (route) expect(rateTierFor(route, method)).toBeNull();
  });
});
