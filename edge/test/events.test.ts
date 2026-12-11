import { env } from "cloudflare:workers";
import { afterEach, beforeAll, describe, expect, it, vi } from "vitest";
import { apiRequest, loadWorker, nextClientIp, send, startOfRateWindow, testEnv } from "./harness";
import { MOVIE_ID, SITE_ORIGIN, createServiceAccount, mockUpstream, type ServiceAccount } from "./upstream";
import { truncatedAddress } from "../src/clientip";
import {
  MAX_EVENTS_BODY_BYTES,
  MAX_EVENTS_PER_BATCH,
  acceptedWriteEvent,
  accountHash,
  botReason,
  countingRefused,
  deviceClass,
  parseEventBatch,
  verifiedAccountId,
  visitorHash,
} from "../src/events";
import { utcDay } from "../src/metrics";

let serviceAccount: ServiceAccount;

beforeAll(async () => {
  serviceAccount = await createServiceAccount();
});

afterEach(() => {
  vi.restoreAllMocks();
});

const HUMAN_HEADERS = {
  "User-Agent": "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 Chrome/131.0 Safari/537.36",
  "Accept-Language": "en-US,en;q=0.9",
};

describe("parseEventBatch", () => {
  it("keeps known events and normalizes their fields", () => {
    const batch = parseEventBatch(
      JSON.stringify({
        signedIn: true,
        referrer: "News.YCombinator.com",
        events: [
          { name: "open", surface: "taste", position: 3, detail: "because-seed" },
          { name: "search", surface: "header", count: 0 },
        ],
      }),
    );
    expect(batch).toEqual({
      signedIn: true,
      referrer: "news.ycombinator.com",
      events: [
        { name: "open", surface: "taste", detail: "because-seed", position: 3, count: 0 },
        { name: "search", surface: "header", detail: "", position: 0, count: 0 },
      ],
    });
  });

  it("drops unknown events and blanks fields that fail validation", () => {
    const batch = parseEventBatch(
      JSON.stringify({
        signedIn: "yes",
        referrer: "https://evil.example/<script>",
        events: [
          { name: "purchase" },
          "view",
          null,
          { name: "view", surface: "/movie/[id]", detail: "DROP TABLE", position: -1, count: 1.5 },
          { name: "save", surface: "x".repeat(49), position: 10_001 },
        ],
      }),
    );
    expect(batch).toEqual({
      signedIn: false,
      referrer: "",
      events: [
        { name: "view", surface: "/movie/[id]", detail: "", position: 0, count: 0 },
        { name: "save", surface: "", detail: "", position: 0, count: 0 },
      ],
    });
  });

  it.each([
    ["invalid JSON", "{"],
    ["a non-object", "[]"],
    ["null", "null"],
    ["no events array", JSON.stringify({ events: "view" })],
    [
      "too many events",
      JSON.stringify({ events: Array.from({ length: MAX_EVENTS_PER_BATCH + 1 }, () => ({ name: "view" })) }),
    ],
  ])("refuses %s", (_label, text) => {
    expect(parseEventBatch(text)).toBeNull();
  });

  it("accepts a full batch, which the browser sends at exactly the limit", () => {
    const full = JSON.stringify({ events: Array.from({ length: MAX_EVENTS_PER_BATCH }, () => ({ name: "view" })) });
    expect(parseEventBatch(full)?.events).toHaveLength(MAX_EVENTS_PER_BATCH);
  });
});

describe("botReason", () => {
  it.each([
    ["facebookexternalhit/1.1"],
    ["Mozilla/5.0 (compatible; Googlebot/2.1)"],
    ["Mozilla/5.0 HeadlessChrome/131.0"],
    ["Mozilla/5.0 Chrome-Lighthouse"],
    ["curl/8.4.0"],
    ["python-requests/2.32"],
    [""],
  ])("tags user agent %j", (userAgent) => {
    expect(botReason(new Headers({ ...HUMAN_HEADERS, "User-Agent": userAgent }), 7922)).toBe("ua");
  });

  it("tags Meta's network even with a browser user agent", () => {
    expect(botReason(new Headers(HUMAN_HEADERS), 32934)).toBe("asn");
  });

  it("tags a browser user agent without Accept-Language", () => {
    expect(botReason(new Headers({ "User-Agent": HUMAN_HEADERS["User-Agent"] }), 7922)).toBe("headers");
  });

  it("passes a browser on a consumer network", () => {
    expect(botReason(new Headers(HUMAN_HEADERS), 7922)).toBe("");
    expect(botReason(new Headers(HUMAN_HEADERS), undefined)).toBe("");
  });
});

describe("deviceClass", () => {
  it.each([
    [{ "Sec-CH-UA-Mobile": "?1" }, "mobile"],
    [{ "User-Agent": "Mozilla/5.0 (iPhone; CPU iPhone OS 18_0 like Mac OS X)" }, "mobile"],
    [{ "User-Agent": "Mozilla/5.0 (Linux; Android 15; Pixel 9)" }, "mobile"],
    [{ "Sec-CH-UA-Mobile": "?0", "User-Agent": HUMAN_HEADERS["User-Agent"] }, "desktop"],
    [{}, "desktop"],
  ])("reads %j as %s", (headers, expected) => {
    expect(deviceClass(new Headers(headers))).toBe(expected);
  });
});

describe("acceptedWriteEvent", () => {
  const event = (name: string, count = 0) => ({ name, surface: "", detail: "", position: 0, count });

  it.each([
    ["an added like", "/interactions", "", '{"action":"added","type":"like"}', event("like")],
    ["an added dislike", "/interactions", "", '{"action":"added","type":"dislike"}', event("dislike")],
    ["an added watch", "/interactions", "", '{"action":"added","type":"watch"}', event("watch")],
    ["an added skip", "/interactions", "", '{"action":"added","type":"skip"}', event("skip")],
    ["a removed like", "/interactions", "", '{"action":"removed","type":"like"}', null],
    ["an unknown type", "/interactions", "", '{"action":"added","type":"view"}', null],
    ["a saved rating", "/ratings", '{"movie_id":"m","score":8}', '{"action":"saved"}', event("rate", 8)],
    ["the top score", "/ratings", '{"score":10}', '{"action":"saved"}', event("rate", 10)],
    ["the lowest score", "/ratings", '{"score":1}', '{"action":"saved"}', event("rate", 1)],
    ["a cleared rating", "/ratings", '{"movie_id":"m","score":0}', '{"action":"removed"}', null],
    ["a rating reply other than saved", "/ratings", '{"score":8}', '{"action":"removed"}', null],
    ["a score above 10", "/ratings", '{"score":11}', '{"action":"saved"}', null],
    ["a fractional score", "/ratings", '{"score":7.5}', '{"action":"saved"}', null],
    ["a score sent as text", "/ratings", '{"score":"9"}', '{"action":"saved"}', null],
    ["an unreadable reply", "/interactions", "", "<html>", null],
    ["another path", "/assistant/preferences/keep", "", '{"action":"added","type":"like"}', null],
  ])("maps %s", (_label, path, requestBody, responseBody, expected) => {
    expect(acceptedWriteEvent(path, requestBody, responseBody)).toEqual(expected);
  });
});

describe("countingRefused", () => {
  it.each([
    [{ "Sec-GPC": "1" }, true],
    [{ DNT: "1" }, true],
    [{ "X-No-Count": "1" }, true],
    [{ DNT: "0", "Sec-GPC": "0" }, false],
    [{}, false],
  ])("reads %j as %s", (headers, refused) => {
    expect(countingRefused(new Headers(headers))).toBe(refused);
  });
});

/** An unsigned token shaped like a Supabase access token. */
function userToken(claims: Record<string, unknown>): string {
  const encode = (value: object) =>
    btoa(JSON.stringify(value)).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
  return `${encode({ alg: "ES256", typ: "JWT" })}.${encode(claims)}.c2lnbmF0dXJl`;
}

describe("accountHash", () => {
  it("is stable for one day's salt and differs across salts and accounts", async () => {
    const hash = await accountHash("salt-a", "alice");
    expect(hash).toMatch(/^[0-9a-f]{16}$/);
    expect(await accountHash("salt-a", "alice")).toBe(hash);
    expect(await accountHash("salt-b", "alice")).not.toBe(hash);
    expect(await accountHash("salt-a", "bob")).not.toBe(hash);
  });
});

describe("verifiedAccountId", () => {
  const alice = `Bearer ${userToken({ sub: "alice" })}`;
  const bob = `Bearer ${userToken({ sub: "bob" })}`;

  it.each([
    ["Authorization", { Authorization: alice }, "alice"],
    ["X-Authorization when Authorization is absent", { "X-Authorization": bob }, "bob"],
    ["X-Authorization when Authorization is empty", { Authorization: "", "X-Authorization": bob }, "bob"],
    ["the token when both headers carry it", { Authorization: alice, "X-Authorization": alice }, "alice"],
    ["nothing when the headers carry different tokens", { Authorization: alice, "X-Authorization": bob }, ""],
    ["nothing from a non-Bearer scheme", { Authorization: alice.replace("Bearer", "Basic") }, ""],
    ["nothing from a malformed token", { Authorization: "Bearer not-a-jwt" }, ""],
    ["nothing from a non-string subject", { Authorization: `Bearer ${userToken({ sub: 42 })}` }, ""],
  ])("reads %s", (_label, headers, expected) => {
    expect(verifiedAccountId(new Headers(headers))).toBe(expected);
  });
});

describe("truncatedAddress", () => {
  it.each([
    ["203.0.113.77", "203.0.113.0/24"],
    ["2001:db8:abcd:12:34::1", "2001:db8:abcd::/48"],
    ["::ffff:198.51.100.9", "198.51.100.0/24"],
    ["300.1.1.1", ""],
    ["not-an-ip", ""],
    ["2001:db8::zz", ""],
  ])("truncates %s to %j", (ip, expected) => {
    expect(truncatedAddress(ip)).toBe(expected);
  });
});

describe("visitorHash", () => {
  const userAgent = HUMAN_HEADERS["User-Agent"];

  it("is 16 hex characters and stable for one day's salt", async () => {
    const hash = await visitorHash("salt-a", "cinematch.test", "203.0.113.77", userAgent);
    expect(hash).toMatch(/^[0-9a-f]{16}$/);
    expect(await visitorHash("salt-a", "cinematch.test", "203.0.113.77", userAgent)).toBe(hash);
  });

  it("matches within a /24 and differs across salts, networks and browsers", async () => {
    const hash = await visitorHash("salt-a", "cinematch.test", "203.0.113.77", userAgent);
    expect(await visitorHash("salt-a", "cinematch.test", "203.0.113.4", userAgent)).toBe(hash);
    expect(await visitorHash("salt-b", "cinematch.test", "203.0.113.77", userAgent)).not.toBe(hash);
    expect(await visitorHash("salt-a", "cinematch.test", "203.0.114.77", userAgent)).not.toBe(hash);
    expect(await visitorHash("salt-a", "cinematch.test", "203.0.113.77", `${userAgent} Edg/131`)).not.toBe(hash);
  });
});

interface WrittenPoint {
  indexes: string[];
  blobs: string[];
  doubles: number[];
}

function eventsSpy(): { dataset: AnalyticsEngineDataset; points: WrittenPoint[] } {
  const points: WrittenPoint[] = [];
  const dataset = {
    writeDataPoint: (point: AnalyticsEngineDataPoint) => {
      points.push({
        indexes: (point.indexes ?? []) as string[],
        blobs: (point.blobs ?? []) as string[],
        doubles: point.doubles ?? [],
      });
    },
  } as AnalyticsEngineDataset;
  return { dataset, points };
}

function beacon(body: string, headers: Record<string, string> = {}, cf: Record<string, unknown> = {}): Request {
  const request = apiRequest("/events", {
    method: "POST",
    body,
    headers: { "Content-Type": "text/plain;charset=UTF-8", Origin: SITE_ORIGIN, ...HUMAN_HEADERS, ...headers },
  });
  return new Request(request, { cf: { country: "US", asn: 7922, ...cf } });
}

const TWO_EVENTS = JSON.stringify({
  signedIn: false,
  referrer: "news.ycombinator.com",
  events: [
    { name: "view", surface: "/" },
    { name: "open", surface: "taste", position: 2 },
  ],
});

async function withTodaysSalt(salt: string): Promise<void> {
  await env.PRODUCT_KV.put(`salt:${utcDay(Date.now())}`, salt);
}

describe("POST /events", () => {
  it("writes one data point per event and never contacts the origin", async () => {
    const upstream = mockUpstream();
    await withTodaysSalt("events-salt");
    const { dataset, points } = eventsSpy();
    const worker = await loadWorker();
    const ip = nextClientIp();

    const response = await send(
      worker,
      testEnv(serviceAccount, { EVENTS: dataset }),
      beacon(TWO_EVENTS, { "CF-Connecting-IP": ip }),
    );

    expect(response.status).toBe(204);
    expect(response.headers.get("Access-Control-Allow-Origin")).toBe(SITE_ORIGIN);
    const visitor = await visitorHash("events-salt", new URL(SITE_ORIGIN).host, ip, HUMAN_HEADERS["User-Agent"]);
    expect(points).toEqual([
      {
        indexes: [visitor],
        blobs: ["view", "/", "", "US", "", "desktop", "0", "news.ycombinator.com", ""],
        doubles: [0, 0],
      },
      { indexes: [visitor], blobs: ["open", "taste", "", "US", "", "desktop", "0", "", ""], doubles: [2, 0] },
    ]);
    expect(upstream.forwarded).toEqual([]);
    expect(upstream.issuedTokens).toEqual([]);
  });

  it("tags automated traffic and keeps it", async () => {
    mockUpstream();
    const { dataset, points } = eventsSpy();
    const worker = await loadWorker();
    await send(worker, testEnv(serviceAccount, { EVENTS: dataset }), beacon(TWO_EVENTS, {}, { asn: 32934 }));
    expect(points.map((point) => point.blobs[4])).toEqual(["asn", "asn"]);
  });

  it("writes events without a visitor hash before the first salt exists", async () => {
    mockUpstream();
    await env.PRODUCT_KV.delete(`salt:${utcDay(Date.now())}`);
    const { dataset, points } = eventsSpy();
    const worker = await loadWorker();
    const response = await send(worker, testEnv(serviceAccount, { EVENTS: dataset }), beacon(TWO_EVENTS));
    expect(response.status).toBe(204);
    expect(points.map((point) => point.indexes)).toEqual([[""], [""]]);
  });

  it("still writes events, without a visitor hash, when the salt read fails", async () => {
    mockUpstream();
    const failingKv = {
      get: async () => {
        throw new Error("KV unavailable");
      },
    } as unknown as KVNamespace;
    const { dataset, points } = eventsSpy();
    const worker = await loadWorker();
    const response = await send(
      worker,
      testEnv(serviceAccount, { EVENTS: dataset, PRODUCT_KV: failingKv }),
      beacon(TWO_EVENTS),
    );
    expect(response.status).toBe(204);
    expect(points.map((point) => point.indexes)).toEqual([[""], [""]]);
  });

  it.each([
    ["another site", { Origin: "https://evil.example" }],
    ["no Origin", { Origin: "" }],
  ])("refuses a beacon from %s with 403", async (_label, headers) => {
    mockUpstream();
    const { dataset, points } = eventsSpy();
    const worker = await loadWorker();
    const request = beacon(TWO_EVENTS, headers);
    if (!headers.Origin) request.headers.delete("Origin");
    const response = await send(worker, testEnv(serviceAccount, { EVENTS: dataset }), request);
    expect(response.status).toBe(403);
    expect(points).toEqual([]);
  });

  it.each([["Sec-GPC"], ["DNT"], ["X-No-Count"]])("writes nothing for a browser sending %s: 1", async (header) => {
    mockUpstream();
    const { dataset, points } = eventsSpy();
    const worker = await loadWorker();
    const response = await send(
      worker,
      testEnv(serviceAccount, { EVENTS: dataset }),
      beacon(TWO_EVENTS, { [header]: "1" }),
    );
    expect(response.status).toBe(204);
    expect(points).toEqual([]);
  });

  it.each([
    ["an oversized body", "x".repeat(MAX_EVENTS_BODY_BYTES + 1), 413],
    ["invalid JSON", "{", 400],
  ])("refuses %s", async (_label, body, status) => {
    mockUpstream();
    const { dataset, points } = eventsSpy();
    const worker = await loadWorker();
    const response = await send(worker, testEnv(serviceAccount, { EVENTS: dataset }), beacon(body));
    expect(response.status).toBe(status);
    expect(points).toEqual([]);
  });

  it("answers GET with 405", async () => {
    const worker = await loadWorker();
    const response = await send(
      worker,
      testEnv(serviceAccount),
      apiRequest("/events", { headers: { Origin: SITE_ORIGIN } }),
    );
    expect(response.status).toBe(405);
    expect(response.headers.get("Allow")).toBe("POST, OPTIONS");
  });

  it("returns 429 past 30 beacons a minute from one address", async () => {
    mockUpstream();
    const { dataset, points } = eventsSpy();
    const worker = await loadWorker();
    const environment = testEnv(serviceAccount, { EVENTS: dataset });
    const ip = `10.250.7.${Math.floor(Math.random() * 250)}`;
    const oneEvent = JSON.stringify({ events: [{ name: "view", surface: "/" }] });

    await startOfRateWindow();
    for (let i = 0; i < 30; i++) {
      expect((await send(worker, environment, beacon(oneEvent, { "CF-Connecting-IP": ip }))).status).toBe(204);
    }
    const limited = await send(worker, environment, beacon(oneEvent, { "CF-Connecting-IP": ip }));
    expect(limited.status).toBe(429);
    expect(points).toHaveLength(30);
  }, 20_000);
});

describe("accepted API writes", () => {
  const ACCOUNT = "4b8a2c6e-1f3d-4e5a-9b7c-0d1e2f3a4b5c";

  function write(
    path: string,
    method: string,
    body: string,
    headers: Record<string, string> = {},
    cf: Record<string, unknown> = {},
  ): Request {
    const request = apiRequest(path, {
      method,
      body,
      headers: {
        "Content-Type": "application/json",
        Authorization: `Bearer ${userToken({ sub: ACCOUNT })}`,
        Origin: SITE_ORIGIN,
        ...HUMAN_HEADERS,
        ...headers,
      },
    });
    return new Request(request, { cf: { country: "CA", asn: 7922, ...cf } });
  }

  const LIKE = JSON.stringify({ movie_id: MOVIE_ID, type: "like" });
  const ADDED = '{"action":"added","type":"like"}';

  it("records a like the backend added under the account's hash, marked api, and passes the reply through", async () => {
    mockUpstream({ origin: () => new Response(ADDED, { headers: { "Content-Type": "application/json" } }) });
    await withTodaysSalt("api-salt");
    const { dataset, points } = eventsSpy();
    const worker = await loadWorker();

    const response = await send(
      worker,
      testEnv(serviceAccount, { EVENTS: dataset }),
      write("/interactions", "POST", LIKE),
    );

    expect(response.status).toBe(200);
    expect(await response.text()).toBe(ADDED);
    const account = await accountHash("api-salt", ACCOUNT);
    expect(points).toEqual([
      { indexes: [account], blobs: ["like", "", "", "CA", "", "desktop", "1", "", "api"], doubles: [0, 0] },
    ]);
  });

  it("gives one account the same hash from any browser or address", async () => {
    mockUpstream({ origin: () => new Response(ADDED) });
    await withTodaysSalt("api-salt");
    const { dataset, points } = eventsSpy();
    const worker = await loadWorker();
    const environment = testEnv(serviceAccount, { EVENTS: dataset });
    await send(
      worker,
      environment,
      write("/interactions", "POST", LIKE, { "User-Agent": "Mozilla/5.0 Firefox/133.0" }),
    );
    await send(worker, environment, write("/interactions", "POST", LIKE, { "User-Agent": "Mozilla/5.0 Safari/18.1" }));
    const account = await accountHash("api-salt", ACCOUNT);
    expect(points.map((point) => point.indexes)).toEqual([[account], [account]]);
  });

  it("writes an empty index before the first salt exists", async () => {
    mockUpstream({ origin: () => new Response(ADDED) });
    await env.PRODUCT_KV.delete(`salt:${utcDay(Date.now())}`);
    const { dataset, points } = eventsSpy();
    const worker = await loadWorker();
    await send(worker, testEnv(serviceAccount, { EVENTS: dataset }), write("/interactions", "POST", LIKE));
    expect(points.map((point) => point.indexes)).toEqual([[""]]);
  });

  it("writes an empty index when the token has no subject", async () => {
    mockUpstream({ origin: () => new Response(ADDED) });
    await withTodaysSalt("api-salt");
    const { dataset, points } = eventsSpy();
    const worker = await loadWorker();
    await send(
      worker,
      testEnv(serviceAccount, { EVENTS: dataset }),
      write("/interactions", "POST", LIKE, { Authorization: `Bearer ${userToken({ role: "anon" })}` }),
    );
    expect(points.map((point) => point.indexes)).toEqual([[""]]);
  });

  it("tags a write from a crawler network", async () => {
    mockUpstream({ origin: () => new Response(ADDED) });
    const { dataset, points } = eventsSpy();
    const worker = await loadWorker();
    await send(
      worker,
      testEnv(serviceAccount, { EVENTS: dataset }),
      write("/interactions", "POST", LIKE, {}, { asn: 32934 }),
    );
    expect(points.map((point) => point.blobs[4])).toEqual(["asn"]);
  });

  it("still answers the write when Analytics Engine fails", async () => {
    mockUpstream({ origin: () => new Response(ADDED) });
    const failing = {
      writeDataPoint: () => {
        throw new Error("Analytics Engine unavailable");
      },
    } as AnalyticsEngineDataset;
    const worker = await loadWorker();
    const response = await send(
      worker,
      testEnv(serviceAccount, { EVENTS: failing }),
      write("/interactions", "POST", LIKE),
    );
    expect(response.status).toBe(200);
    expect(await response.text()).toBe(ADDED);
  });

  it("records a saved rating with its score", async () => {
    mockUpstream({ origin: () => Response.json({ action: "saved" }) });
    const { dataset, points } = eventsSpy();
    const worker = await loadWorker();
    await send(
      worker,
      testEnv(serviceAccount, { EVENTS: dataset }),
      write("/ratings", "PUT", JSON.stringify({ movie_id: MOVIE_ID, score: 9 })),
    );
    expect(points.map((point) => [point.blobs[0], point.blobs[8], point.doubles[1]])).toEqual([["rate", "api", 9]]);
  });

  it.each([
    ["Sec-GPC", { "Sec-GPC": "1" }],
    ["DNT", { DNT: "1" }],
    ["X-No-Count", { "X-No-Count": "1" }],
    ["another site", { Origin: "https://evil.example" }],
  ])("records nothing for %s, and still forwards the write", async (_label, headers) => {
    const upstream = mockUpstream({ origin: () => new Response(ADDED) });
    const { dataset, points } = eventsSpy();
    const worker = await loadWorker();
    const response = await send(
      worker,
      testEnv(serviceAccount, { EVENTS: dataset }),
      write("/interactions", "POST", LIKE, headers),
    );
    expect(await response.text()).toBe(ADDED);
    expect(upstream.forwarded).toHaveLength(1);
    expect(points).toEqual([]);
  });

  it("records nothing without an Origin", async () => {
    mockUpstream({ origin: () => new Response(ADDED) });
    const { dataset, points } = eventsSpy();
    const worker = await loadWorker();
    const request = write("/interactions", "POST", LIKE);
    request.headers.delete("Origin");
    await send(worker, testEnv(serviceAccount, { EVENTS: dataset }), request);
    expect(points).toEqual([]);
  });

  it.each([
    ["a failed write", "POST", 500, ADDED],
    ["a 201 reply", "POST", 201, ADDED],
    ["a read", "GET", 200, ADDED],
  ])("records nothing for %s", async (_label, method, status, reply) => {
    mockUpstream({ origin: () => new Response(reply, { status }) });
    const { dataset, points } = eventsSpy();
    const worker = await loadWorker();
    const request =
      method === "GET"
        ? new Request(
            apiRequest(`/interactions?movie_id=${MOVIE_ID}`, {
              headers: { Authorization: "Bearer user", Origin: SITE_ORIGIN, ...HUMAN_HEADERS },
            }),
          )
        : write("/interactions", method, LIKE);
    await send(worker, testEnv(serviceAccount, { EVENTS: dataset }), request);
    expect(points).toEqual([]);
  });
});

describe("GET /metrics", () => {
  it("answers 503 before the first snapshot", async () => {
    await env.PRODUCT_KV.delete("snapshot");
    const worker = await loadWorker();
    const response = await send(
      worker,
      testEnv(serviceAccount),
      apiRequest("/metrics", { headers: { Origin: SITE_ORIGIN } }),
    );
    expect(response.status).toBe(503);
    expect(await response.json()).toEqual({ error: "no snapshot yet" });
  });

  it("serves the stored snapshot with CORS and a five-minute cache", async () => {
    const upstream = mockUpstream();
    await env.PRODUCT_KV.put("snapshot", '{"generatedAt":"2026-12-11T00:00:00.000Z"}');
    const worker = await loadWorker();
    const response = await send(
      worker,
      testEnv(serviceAccount),
      apiRequest("/metrics", { headers: { Origin: SITE_ORIGIN } }),
    );
    expect(response.status).toBe(200);
    expect(response.headers.get("Cache-Control")).toBe("public, max-age=300");
    expect(response.headers.get("Access-Control-Allow-Origin")).toBe(SITE_ORIGIN);
    expect(await response.text()).toBe('{"generatedAt":"2026-12-11T00:00:00.000Z"}');
    expect(upstream.forwarded).toEqual([]);
  });

  it("answers POST with 405", async () => {
    const worker = await loadWorker();
    const response = await send(worker, testEnv(serviceAccount), apiRequest("/metrics", { method: "POST" }));
    expect(response.status).toBe(405);
  });
});
