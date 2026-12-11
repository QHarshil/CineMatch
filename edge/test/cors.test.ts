import { describe, expect, it } from "vitest";
import { applyEdgeCors, parseAllowedOrigins, preflightResponse } from "../src/cors";

const SITE = "https://cinematch.test";
const allowed = parseAllowedOrigins(`${SITE}, http://localhost:3000/`);

function preflight(headers: Record<string, string>): Response {
  return preflightResponse(
    new Request("https://api.cinematch.test/assistant", { method: "OPTIONS", headers }),
    allowed,
  );
}

describe("parseAllowedOrigins", () => {
  it("trims entries, drops trailing slashes and empty items", () => {
    expect([...parseAllowedOrigins(" https://a.test/ ,, http://localhost:3000 ")]).toEqual([
      "https://a.test",
      "http://localhost:3000",
    ]);
  });

  it("falls back to localhost like the Go backend", () => {
    expect([...parseAllowedOrigins(undefined)]).toEqual(["http://localhost:3000"]);
    expect([...parseAllowedOrigins(" , ")]).toEqual(["http://localhost:3000"]);
  });
});

describe("preflightResponse", () => {
  it("allows the site origin with the requested method and headers", () => {
    const response = preflight({
      Origin: SITE,
      "Access-Control-Request-Method": "POST",
      "Access-Control-Request-Headers": "authorization, X-Authorization, content-type, x-no-count",
    });
    expect(response.status).toBe(200);
    expect(response.headers.get("Access-Control-Allow-Origin")).toBe(SITE);
    expect(response.headers.get("Access-Control-Allow-Methods")).toBe("POST");
    expect(response.headers.get("Access-Control-Allow-Headers")).toBe(
      "authorization, X-Authorization, content-type, x-no-count",
    );
    expect(response.headers.get("Access-Control-Allow-Credentials")).toBe("true");
    expect(response.headers.get("Access-Control-Max-Age")).toBe("300");
    expect(response.headers.get("Vary")).toBe("Origin, Access-Control-Request-Method, Access-Control-Request-Headers");
  });

  it.each([
    ["an unknown origin", { Origin: "https://evil.test", "Access-Control-Request-Method": "GET" }],
    ["no origin", { "Access-Control-Request-Method": "GET" }],
    ["a method the edge never forwards", { Origin: SITE, "Access-Control-Request-Method": "DELETE" }],
    [
      "a header outside the allowlist",
      {
        Origin: SITE,
        "Access-Control-Request-Method": "GET",
        "Access-Control-Request-Headers": "x-serverless-authorization",
      },
    ],
  ])("withholds CORS headers for %s", (_case, headers) => {
    const response = preflight(headers);
    expect(response.status).toBe(200);
    expect(response.headers.get("Access-Control-Allow-Origin")).toBeNull();
    expect(response.headers.get("Access-Control-Allow-Methods")).toBeNull();
  });
});

describe("applyEdgeCors", () => {
  it("adds actual-request headers for an allowed origin, compared case-insensitively", () => {
    const headers = new Headers();
    applyEdgeCors(headers, "HTTP://LOCALHOST:3000", allowed);
    expect(headers.get("Access-Control-Allow-Origin")).toBe("HTTP://LOCALHOST:3000");
    expect(headers.get("Access-Control-Allow-Credentials")).toBe("true");
    expect(headers.get("Access-Control-Expose-Headers")).toBe("X-Request-ID");
    expect(headers.get("Vary")).toBe("Origin");
  });

  it("only sets Vary for other origins", () => {
    const headers = new Headers();
    applyEdgeCors(headers, "https://evil.test", allowed);
    expect(headers.get("Access-Control-Allow-Origin")).toBeNull();
    expect(headers.get("Vary")).toBe("Origin");
  });
});
