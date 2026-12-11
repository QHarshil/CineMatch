import { afterEach, beforeAll, describe, expect, it, vi } from "vitest";
import { apiRequest, chunkedBody, loadWorker, send, startOfRateWindow, testEnv, unreadableBody } from "./harness";
import {
  BACKEND_URL,
  MOVIE_ID,
  SITE_ORIGIN,
  createServiceAccount,
  mockUpstream,
  type ServiceAccount,
} from "./upstream";

let serviceAccount: ServiceAccount;

beforeAll(async () => {
  serviceAccount = await createServiceAccount();
});

afterEach(() => {
  vi.restoreAllMocks();
  vi.useRealTimers();
});

async function expectEdgeError(response: Response, status: number, message: string): Promise<void> {
  expect(response.status).toBe(status);
  expect(response.headers.get("Content-Type")).toBe("application/json");
  expect(await response.json()).toEqual({ error: message });
}

describe("path allowlist", () => {
  it.each([
    "/",
    "/admin",
    "/movies/",
    "/lab",
    "/lab/assistant",
    "/lab/health",
    "/movies/1234",
    `/movies/${MOVIE_ID}x`,
    "/movies/not-a-uuid/ratings",
    "/movies/zzz",
    `/movies/${MOVIE_ID}/cast`,
    `/movies/${MOVIE_ID}/ratings`,
  ])("answers %s with 404 at the edge", async (path) => {
    const upstream = mockUpstream();
    const worker = await loadWorker();
    const response = await send(
      worker,
      testEnv(serviceAccount),
      apiRequest(path, { headers: { Origin: SITE_ORIGIN } }),
    );
    await expectEdgeError(response, 404, "not found");
    expect(response.headers.get("Access-Control-Allow-Origin")).toBe(SITE_ORIGIN);
    expect(upstream.forwarded).toHaveLength(0);
    expect(upstream.assertions).toHaveLength(0);
  });

  it.each([
    ["DELETE", "/movies", "GET, OPTIONS"],
    ["PATCH", "/ratings", "PUT, OPTIONS"],
    ["HEAD", "/health", "GET, OPTIONS"],
    ["POST", "/movies", "GET, OPTIONS"],
    ["GET", "/assistant", "POST, OPTIONS"],
    ["PUT", "/interactions", "GET, POST, OPTIONS"],
  ])("answers %s %s with 405", async (method, path, allow) => {
    const upstream = mockUpstream();
    const worker = await loadWorker();
    const response = await send(
      worker,
      testEnv(serviceAccount),
      apiRequest(path, { method, headers: { Origin: SITE_ORIGIN } }),
    );
    expect(response.status).toBe(405);
    expect(response.headers.get("Allow")).toBe(allow);
    expect(response.headers.get("Access-Control-Allow-Origin")).toBe(SITE_ORIGIN);
    if (method !== "HEAD") expect(await response.json()).toEqual({ error: "method not allowed" });
    expect(upstream.forwarded).toHaveLength(0);
  });

  it("forwards a valid movie UUID with the query intact", async () => {
    const upstream = mockUpstream();
    const worker = await loadWorker();
    const response = await send(
      worker,
      testEnv(serviceAccount),
      apiRequest(`/movies/${MOVIE_ID.toUpperCase()}?x=1`, { headers: { Authorization: "Bearer user" } }),
    );
    expect(response.status).toBe(200);
    expect(upstream.forwarded[0]?.url).toBe(`${BACKEND_URL}/movies/${MOVIE_ID}?x=1`);
  });

  it("forwards uncached routes with the query intact and the backend as token audience", async () => {
    const upstream = mockUpstream();
    const worker = await loadWorker();
    await send(worker, testEnv(serviceAccount), apiRequest("/assistant/usage?day=1"));
    expect(upstream.forwarded.map((request) => request.url)).toEqual([`${BACKEND_URL}/assistant/usage?day=1`]);
    expect(upstream.assertions.map((assertion) => assertion.payload.target_audience)).toEqual([BACKEND_URL]);
  });
});

describe("CORS", () => {
  it("answers preflight at the edge without contacting the origin", async () => {
    const upstream = mockUpstream();
    const worker = await loadWorker();
    const response = await send(
      worker,
      testEnv(serviceAccount),
      apiRequest("/assistant", {
        method: "OPTIONS",
        headers: {
          Origin: SITE_ORIGIN,
          "Access-Control-Request-Method": "POST",
          "Access-Control-Request-Headers": "authorization, x-authorization, content-type",
        },
      }),
    );
    expect(response.status).toBe(200);
    expect(response.headers.get("Access-Control-Allow-Origin")).toBe(SITE_ORIGIN);
    expect(response.headers.get("Access-Control-Allow-Methods")).toBe("POST");
    expect(response.headers.get("Access-Control-Allow-Headers")).toBe("authorization, x-authorization, content-type");
    expect(response.headers.get("Access-Control-Max-Age")).toBe("300");
    expect(vi.mocked(globalThis.fetch)).not.toHaveBeenCalled();
    expect(upstream.forwarded).toHaveLength(0);
  });

  it("does not count preflights against the rate limit", async () => {
    mockUpstream();
    const worker = await loadWorker();
    const environment = testEnv(serviceAccount);
    const ip = `10.250.0.${Math.floor(Math.random() * 250)}`;
    await startOfRateWindow();
    for (let i = 0; i < 8; i++) {
      const response = await send(
        worker,
        environment,
        apiRequest("/assistant", {
          method: "OPTIONS",
          headers: { Origin: SITE_ORIGIN, "Access-Control-Request-Method": "POST", "CF-Connecting-IP": ip },
        }),
      );
      expect(response.status).toBe(200);
    }
    const post = await send(
      worker,
      environment,
      apiRequest("/assistant", { method: "POST", body: "{}", headers: { "CF-Connecting-IP": ip } }),
    );
    expect(post.status).toBe(200);
  }, 20_000);

  it("omits CORS headers on edge errors for origins outside ALLOWED_ORIGINS", async () => {
    mockUpstream();
    const worker = await loadWorker();
    const response = await send(
      worker,
      testEnv(serviceAccount),
      apiRequest("/admin", { headers: { Origin: "https://evil.test" } }),
    );
    expect(response.status).toBe(404);
    expect(response.headers.get("Access-Control-Allow-Origin")).toBeNull();
    expect(response.headers.get("Vary")).toBe("Origin");
  });

  it("passes origin responses through unchanged", async () => {
    mockUpstream({
      origin: () =>
        new Response('{"saved":true}', {
          status: 201,
          headers: {
            "Content-Type": "application/json",
            "Access-Control-Allow-Origin": SITE_ORIGIN,
            "X-Request-ID": "req-1",
          },
        }),
    });
    const worker = await loadWorker();
    const response = await send(
      worker,
      testEnv(serviceAccount),
      apiRequest("/interactions", {
        method: "POST",
        headers: { Origin: SITE_ORIGIN, Authorization: "Bearer user" },
        body: "{}",
      }),
    );
    expect(response.status).toBe(201);
    expect([...response.headers]).toEqual([
      ["access-control-allow-origin", SITE_ORIGIN],
      ["content-type", "application/json"],
      ["x-request-id", "req-1"],
    ]);
    expect(await response.text()).toBe('{"saved":true}');
  });
});

describe("rate limits", () => {
  const tiers: [string, number, (i: number) => [string, RequestInit]][] = [
    ["assistant", 6, () => ["/assistant", { method: "POST", body: "{}" }]],
    ["recommend", 10, () => ["/recommend", { headers: { Authorization: "Bearer user" } }]],
    [
      "write",
      20,
      (i) => (i % 2 ? ["/ratings", { method: "PUT", body: "{}" }] : ["/interactions", { method: "POST", body: "{}" }]),
    ],
    ["search", 30, (i) => [i % 2 ? "/discover?q=heat" : "/search?q=heat", {}]],
    ["default", 60, () => ["/health", {}]],
  ];

  it.each(tiers)(
    "returns 429 past %i requests a minute in the %s tier",
    async (_tier, limit, request) => {
      mockUpstream();
      const worker = await loadWorker();
      const environment = testEnv(serviceAccount);
      const ip = `10.251.${limit}.${Math.floor(Math.random() * 250)}`;
      const sendNth = (i: number) => {
        const [path, init] = request(i);
        const headers = new Headers(init.headers);
        headers.set("CF-Connecting-IP", ip);
        headers.set("Origin", SITE_ORIGIN);
        return send(worker, environment, apiRequest(path, { ...init, headers }));
      };

      await startOfRateWindow();
      for (let i = 0; i < limit; i++) {
        const response = await sendNth(i);
        expect(response.status, `request ${i + 1}`).toBe(200);
        await response.arrayBuffer();
      }
      const limited = await sendNth(limit);
      await expectEdgeError(limited, 429, "rate limit exceeded");
      expect(limited.headers.get("Retry-After")).toBe("60");
      expect(limited.headers.get("Access-Control-Allow-Origin")).toBe(SITE_ORIGIN);
      expect(limited.headers.get("Access-Control-Allow-Credentials")).toBe("true");
    },
    20_000,
  );

  it("keys the limit by client IP", async () => {
    mockUpstream();
    const worker = await loadWorker();
    const environment = testEnv(serviceAccount);
    const ip = `10.252.0.${Math.floor(Math.random() * 250)}`;
    await startOfRateWindow();
    for (let i = 0; i < 6; i++) {
      const response = await send(
        worker,
        environment,
        apiRequest("/assistant", { method: "POST", body: "{}", headers: { "CF-Connecting-IP": ip } }),
      );
      await response.arrayBuffer();
    }
    const sameIp = await send(
      worker,
      environment,
      apiRequest("/assistant", { method: "POST", body: "{}", headers: { "CF-Connecting-IP": ip } }),
    );
    const otherIp = await send(worker, environment, apiRequest("/assistant", { method: "POST", body: "{}" }));
    const otherTier = await send(worker, environment, apiRequest("/health", { headers: { "CF-Connecting-IP": ip } }));
    expect(sameIp.status).toBe(429);
    expect(otherIp.status).toBe(200);
    expect(otherTier.status).toBe(200);
  }, 20_000);
});

describe("IPv6 rate limiting", () => {
  it("shares the assistant bucket across 12 addresses in one /64", async () => {
    mockUpstream();
    const worker = await loadWorker();
    const environment = testEnv(serviceAccount);
    const network = `2001:db8:${Math.floor(Math.random() * 0xffff).toString(16)}:7`;
    const postFrom = (ip: string) =>
      send(
        worker,
        environment,
        apiRequest("/assistant", { method: "POST", body: "{}", headers: { "CF-Connecting-IP": ip } }),
      );

    await startOfRateWindow();
    const statuses: number[] = [];
    for (let host = 1; host <= 12; host++) {
      const response = await postFrom(`${network}:${host.toString(16)}::${host}`);
      statuses.push(response.status);
      await response.arrayBuffer();
    }
    expect(statuses).toEqual([200, 200, 200, 200, 200, 200, 429, 429, 429, 429, 429, 429]);

    const otherNetwork = await postFrom(`${network.slice(0, -1)}8::1`);
    expect(otherNetwork.status).toBe(200);
  }, 20_000);
});

describe("request body cap", () => {
  it("rejects a declared Content-Length over 10 KB without reading the body", async () => {
    const upstream = mockUpstream();
    const worker = await loadWorker();
    const response = await send(
      worker,
      testEnv(serviceAccount),
      apiRequest("/assistant", {
        method: "POST",
        headers: { "Content-Length": String(10 * 1024 + 1), Origin: SITE_ORIGIN },
        body: unreadableBody(),
      }),
    );
    await expectEdgeError(response, 413, "request body too large");
    expect(response.headers.get("Access-Control-Allow-Origin")).toBe(SITE_ORIGIN);
    expect(upstream.forwarded).toHaveLength(0);
  });

  it("rejects a streamed body once it passes 10 KB", async () => {
    const upstream = mockUpstream();
    const worker = await loadWorker();
    const response = await send(
      worker,
      testEnv(serviceAccount),
      apiRequest("/interactions", {
        method: "POST",
        headers: { Authorization: "Bearer user" },
        body: chunkedBody([4096, 4096, 4096, 4096]),
      }),
    );
    await expectEdgeError(response, 413, "request body too large");
    expect(upstream.forwarded).toHaveLength(0);
    expect(upstream.assertions).toHaveLength(0);
  });

  it("forwards a streamed body of exactly 10 KB intact", async () => {
    const upstream = mockUpstream();
    const worker = await loadWorker();
    const response = await send(
      worker,
      testEnv(serviceAccount),
      apiRequest("/ratings", { method: "PUT", body: chunkedBody([4096, 4096, 2048]) }),
    );
    expect(response.status).toBe(200);
    const forwarded = upstream.forwarded[0]?.body ?? new Uint8Array();
    expect(forwarded.byteLength).toBe(10 * 1024);
    expect([forwarded[0], forwarded[4096], forwarded[10 * 1024 - 1]]).toEqual([97, 98, 99]);
  });
});

describe("origin request headers", () => {
  it("overwrites a client X-Client-IP with CF-Connecting-IP", async () => {
    const upstream = mockUpstream();
    const worker = await loadWorker();
    await send(
      worker,
      testEnv(serviceAccount),
      apiRequest("/health", { headers: { "CF-Connecting-IP": "203.0.113.7", "X-Client-IP": "1.2.3.4" } }),
    );
    expect(upstream.forwarded[0]?.headers.get("X-Client-IP")).toBe("203.0.113.7");
  });

  it("drops a client X-Client-IP when CF-Connecting-IP is absent", async () => {
    const upstream = mockUpstream();
    const worker = await loadWorker();
    const request = new Request("https://api.cinematch.test/health", { headers: { "X-Client-IP": "1.2.3.4" } });
    await send(worker, testEnv(serviceAccount), request);
    expect(upstream.forwarded[0]?.headers.has("X-Client-IP")).toBe(false);
  });

  it("does not forward the client's Host header", async () => {
    const upstream = mockUpstream();
    const worker = await loadWorker();
    await send(worker, testEnv(serviceAccount), apiRequest("/health", { headers: { Host: "api.cinematch.test" } }));
    expect(upstream.forwarded[0]?.headers.has("Host")).toBe(false);
    expect(upstream.forwarded[0]?.url).toBe(`${BACKEND_URL}/health`);
  });

  it("replaces a client X-Serverless-Authorization and leaves the Supabase JWT untouched", async () => {
    const upstream = mockUpstream();
    const worker = await loadWorker();
    await send(
      worker,
      testEnv(serviceAccount),
      apiRequest("/recommend", {
        headers: {
          Authorization: "Bearer supabase-user-jwt",
          "X-Authorization": "Bearer supabase-user-jwt",
          "X-Serverless-Authorization": "Bearer forged",
        },
      }),
    );
    const headers = upstream.forwarded[0]?.headers;
    expect(headers?.get("X-Serverless-Authorization")).toBe(`Bearer ${upstream.issuedTokens[0]}`);
    expect(headers?.get("Authorization")).toBe("Bearer supabase-user-jwt");
    expect(headers?.get("X-Authorization")).toBe("Bearer supabase-user-jwt");
  });

  it("reuses one ID token across requests in an isolate", async () => {
    const upstream = mockUpstream();
    const worker = await loadWorker();
    for (let i = 0; i < 3; i++) await send(worker, testEnv(serviceAccount), apiRequest("/health"));
    expect(upstream.assertions).toHaveLength(1);
    const tokens = upstream.forwarded.map((request) => request.headers.get("X-Serverless-Authorization"));
    expect(new Set(tokens)).toEqual(new Set([`Bearer ${upstream.issuedTokens[0]}`]));
  });

  it("refreshes the ID token five minutes before it expires", async () => {
    vi.useFakeTimers({ toFake: ["Date"] });
    const start = new Date("2026-12-01T12:00:00Z").getTime();
    vi.setSystemTime(start);
    const upstream = mockUpstream({ tokenLifetimeSeconds: 3600 });
    const worker = await loadWorker();

    await send(worker, testEnv(serviceAccount), apiRequest("/health"));
    vi.setSystemTime(start + 54 * 60_000);
    await send(worker, testEnv(serviceAccount), apiRequest("/health"));
    vi.setSystemTime(start + 56 * 60_000);
    await send(worker, testEnv(serviceAccount), apiRequest("/health"));

    expect(upstream.assertions).toHaveLength(2);
    expect(upstream.forwarded.map((request) => request.headers.get("X-Serverless-Authorization"))).toEqual([
      `Bearer ${upstream.issuedTokens[0]}`,
      `Bearer ${upstream.issuedTokens[0]}`,
      `Bearer ${upstream.issuedTokens[1]}`,
    ]);
  });
});

describe("streaming", () => {
  it("streams the assistant's SSE body chunk by chunk", async () => {
    const encoder = new TextEncoder();
    const events = new TransformStream<Uint8Array, Uint8Array>();
    const writer = events.writable.getWriter();
    mockUpstream({
      origin: () => new Response(events.readable, { headers: { "Content-Type": "text/event-stream" } }),
    });
    const worker = await loadWorker();
    const response = await send(
      worker,
      testEnv(serviceAccount),
      apiRequest("/assistant", { method: "POST", headers: { Authorization: "Bearer user" }, body: '{"turns":[]}' }),
    );
    expect(response.headers.get("Content-Type")).toBe("text/event-stream");

    const reader = response.body?.getReader();
    const decoder = new TextDecoder();
    const nextChunk = async () => {
      const timeout = new Promise<never>((_, reject) =>
        setTimeout(() => reject(new Error("chunk was buffered")), 1000),
      );
      const chunk = await Promise.race([reader?.read(), timeout]);
      return chunk?.done ? null : decoder.decode(chunk?.value);
    };

    void writer.write(encoder.encode("event: status\ndata: thinking\n\n"));
    expect(await nextChunk()).toBe("event: status\ndata: thinking\n\n");
    void writer.write(encoder.encode("event: done\ndata: {}\n\n"));
    expect(await nextChunk()).toBe("event: done\ndata: {}\n\n");
    void writer.close();
    expect(await nextChunk()).toBeNull();
  });
});

describe("origin failure", () => {
  it("returns 502 when Cloud Run is unreachable", async () => {
    mockUpstream({
      origin: () => {
        throw new TypeError("Network connection lost.");
      },
    });
    vi.spyOn(console, "error").mockImplementation(() => {});
    const worker = await loadWorker();
    const response = await send(
      worker,
      testEnv(serviceAccount),
      apiRequest("/recommend", { headers: { Origin: SITE_ORIGIN, Authorization: "Bearer user" } }),
    );
    await expectEdgeError(response, 502, "service unavailable");
    expect(response.headers.get("Access-Control-Allow-Origin")).toBe(SITE_ORIGIN);
  });

  it("returns 502 when the token exchange fails, logging no secrets or bodies", async () => {
    const upstream = mockUpstream({ token: () => new Response('{"error":"invalid_grant"}', { status: 400 }) });
    const logged = vi.spyOn(console, "error").mockImplementation(() => {});
    const worker = await loadWorker();
    const body = '{"prompt":"private question"}';
    const response = await send(
      worker,
      testEnv(serviceAccount),
      apiRequest("/assistant", { method: "POST", headers: { Authorization: "Bearer user-jwt" }, body }),
    );
    await expectEdgeError(response, 502, "service unavailable");
    expect(upstream.forwarded).toHaveLength(0);

    const output = JSON.stringify(logged.mock.calls);
    expect(output).toContain("token endpoint returned 400");
    for (const secret of ["private question", "user-jwt", "PRIVATE KEY", "invalid_grant"]) {
      expect(output).not.toContain(secret);
    }
  });
});
