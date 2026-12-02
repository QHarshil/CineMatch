import { env } from "cloudflare:workers";
import { afterEach, beforeAll, describe, expect, it, vi } from "vitest";
import { dailyBudget, secondsUntilUtcMidnight } from "../src/budget";
import { apiRequest, loadWorker, send, testEnv } from "./harness";
import { SITE_ORIGIN, createServiceAccount, mockUpstream, type ServiceAccount } from "./upstream";

const SPENT_MESSAGE = "daily capacity reached, try again after 00:00 UTC";

let serviceAccount: ServiceAccount;

beforeAll(async () => {
  serviceAccount = await createServiceAccount();
});

afterEach(() => {
  vi.restoreAllMocks();
  vi.useRealTimers();
});

// Durable Object state is shared by every test in this file, so each test
// runs on its own UTC day and gets a fresh counter. Days are spaced apart
// because the rollover test steps into the next one.
let dayOffset = 0;
function freshDay(time = "12:00:00"): number {
  dayOffset += 10;
  const day = new Date(Date.UTC(2031, 0, 1 + dayOffset)).toISOString().slice(0, 10);
  const at = new Date(`${day}T${time}Z`).getTime();
  vi.useFakeTimers({ toFake: ["Date"] });
  vi.setSystemTime(at);
  return at;
}

function cacheableOrigin() {
  return mockUpstream({
    origin: () => Response.json({ ok: true }, { headers: { "Cache-Control": "public, max-age=60, s-maxage=300" } }),
  });
}

describe("global origin budget", () => {
  it("forwards up to the budget, then answers 503 until 00:00 UTC", async () => {
    freshDay("22:00:00");
    const upstream = mockUpstream();
    const worker = await loadWorker();
    const environment = testEnv(serviceAccount, { ORIGIN_BUDGET: env.ORIGIN_BUDGET, ORIGIN_DAILY_BUDGET: "3" });

    for (let i = 0; i < 3; i++) {
      expect((await send(worker, environment, apiRequest("/health"))).status).toBe(200);
    }
    const spent = await send(worker, environment, apiRequest("/recommend", { headers: { Origin: SITE_ORIGIN } }));

    expect(spent.status).toBe(503);
    expect(spent.headers.get("Retry-After")).toBe("7200");
    expect(spent.headers.get("Access-Control-Allow-Origin")).toBe(SITE_ORIGIN);
    expect(spent.headers.get("Access-Control-Allow-Credentials")).toBe("true");
    expect(await spent.json()).toEqual({ error: SPENT_MESSAGE });
    expect(upstream.forwarded).toHaveLength(3);
  });

  it("counts cache misses but not hits, preflights or edge errors", async () => {
    freshDay();
    const upstream = cacheableOrigin();
    const worker = await loadWorker();
    const environment = testEnv(serviceAccount, { ORIGIN_BUDGET: env.ORIGIN_BUDGET, ORIGIN_DAILY_BUDGET: "2" });
    const host = "cinematch-edge.example.workers.dev";

    expect((await send(worker, environment, apiRequest("/search?q=heat", { host }))).headers.get("x-edge-cache")).toBe(
      "MISS",
    );
    for (let i = 0; i < 3; i++) {
      const hit = await send(worker, environment, apiRequest("/search?q=heat", { host }));
      expect(hit.headers.get("x-edge-cache")).toBe("HIT");
    }
    const preflight = { Origin: SITE_ORIGIN, "Access-Control-Request-Method": "POST" };
    for (let i = 0; i < 3; i++) {
      await send(worker, environment, apiRequest("/assistant", { method: "OPTIONS", headers: preflight }));
      await send(worker, environment, apiRequest("/admin"));
      await send(worker, environment, apiRequest("/movies", { method: "DELETE" }));
    }

    expect((await send(worker, environment, apiRequest("/health"))).status).toBe(200);
    expect((await send(worker, environment, apiRequest("/health"))).status).toBe(503);
    expect(upstream.forwarded).toHaveLength(2);
  });

  it("counts against one object shared by every isolate and location", async () => {
    const now = freshDay();
    const upstream = mockUpstream();
    const worker = await loadWorker();
    const environment = testEnv(serviceAccount, { ORIGIN_BUDGET: env.ORIGIN_BUDGET, ORIGIN_DAILY_BUDGET: "3" });

    // Two forwards made elsewhere, as another isolate or location would make them.
    const day = new Date(now).toISOString().slice(0, 10);
    expect(await env.ORIGIN_BUDGET.getByName(day).reserve(3)).toBe(true);
    expect(await env.ORIGIN_BUDGET.getByName(day).reserve(3)).toBe(true);

    expect((await send(worker, environment, apiRequest("/health"))).status).toBe(200);
    expect((await send(worker, environment, apiRequest("/health"))).status).toBe(503);
    expect(upstream.forwarded).toHaveLength(1);
  });

  it("starts a new budget at 00:00 UTC", async () => {
    const lastMinute = freshDay("23:59:30");
    mockUpstream();
    const worker = await loadWorker();
    const environment = testEnv(serviceAccount, { ORIGIN_BUDGET: env.ORIGIN_BUDGET, ORIGIN_DAILY_BUDGET: "1" });

    expect((await send(worker, environment, apiRequest("/health"))).status).toBe(200);
    const spent = await send(worker, environment, apiRequest("/health"));
    expect(spent.status).toBe(503);
    expect(spent.headers.get("Retry-After")).toBe("30");

    vi.setSystemTime(lastMinute + 31_000);
    expect((await send(worker, environment, apiRequest("/health"))).status).toBe(200);
  });

  it("stops asking the counter once this isolate has seen the day spent", async () => {
    freshDay();
    mockUpstream();
    const worker = await loadWorker();
    const namespace = env.ORIGIN_BUDGET;
    const getByName = vi.fn((name: string, options?: DurableObjectNamespaceGetDurableObjectOptions) =>
      namespace.getByName(name, options),
    );
    const environment = testEnv(serviceAccount, {
      ORIGIN_DAILY_BUDGET: "1",
      ORIGIN_BUDGET: { getByName } as unknown as Env["ORIGIN_BUDGET"],
    });

    const statuses = [];
    for (let i = 0; i < 4; i++) statuses.push((await send(worker, environment, apiRequest("/health"))).status);
    expect(statuses).toEqual([200, 503, 503, 503]);
    expect(getByName).toHaveBeenCalledTimes(2);
  });

  it("fails closed with 502 when the counter is unreachable", async () => {
    freshDay();
    const upstream = mockUpstream();
    vi.spyOn(console, "error").mockImplementation(() => {});
    const worker = await loadWorker();
    const unreachable = {
      getByName: () => ({
        reserve: () => Promise.reject(new Error("Durable Object reset")),
      }),
    };
    const environment = testEnv(serviceAccount, {
      ORIGIN_BUDGET: unreachable as unknown as Env["ORIGIN_BUDGET"],
    });

    const response = await send(worker, environment, apiRequest("/health", { headers: { Origin: SITE_ORIGIN } }));
    expect(response.status).toBe(502);
    expect(await response.json()).toEqual({ error: "service unavailable" });
    expect(response.headers.get("Access-Control-Allow-Origin")).toBe(SITE_ORIGIN);
    expect(upstream.forwarded).toHaveLength(0);
  });

  it("refuses every forward when the budget is 0", async () => {
    freshDay();
    const upstream = mockUpstream();
    const worker = await loadWorker();
    const environment = testEnv(serviceAccount, { ORIGIN_BUDGET: env.ORIGIN_BUDGET, ORIGIN_DAILY_BUDGET: "0" });
    const response = await send(worker, environment, apiRequest("/health"));
    expect(response.status).toBe(503);
    expect(upstream.forwarded).toHaveLength(0);
  });
});

describe("dailyBudget", () => {
  it.each([
    ["8000", 8000],
    [" 250 ", 250],
    ["0", 0],
    [undefined, 8000],
    ["", 8000],
    ["-5", 8000],
    ["1e3", 8000],
    ["8,000", 8000],
  ])("reads %s as %i", (raw, budget) => {
    expect(dailyBudget(raw)).toBe(budget);
  });
});

describe("secondsUntilUtcMidnight", () => {
  it.each([
    ["2031-01-01T00:00:00.000Z", 86400],
    ["2031-01-01T22:00:00.000Z", 7200],
    ["2031-01-01T23:59:59.500Z", 1],
  ])("is %i seconds after %s", (time, seconds) => {
    expect(secondsUntilUtcMidnight(new Date(time).getTime())).toBe(seconds);
  });
});
