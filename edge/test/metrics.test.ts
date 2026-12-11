import { createScheduledController } from "cloudflare:test";
import { env } from "cloudflare:workers";
import { beforeAll, describe, expect, it, vi } from "vitest";
import { loadWorker, testEnv } from "./harness";
import { createServiceAccount, type ServiceAccount } from "./upstream";

type Metrics = typeof import("../src/metrics");

let serviceAccount: ServiceAccount;

beforeAll(async () => {
  serviceAccount = await createServiceAccount();
});

/** Imports metrics.ts fresh, so its per-isolate salt and snapshot memos start empty. */
async function freshMetrics(): Promise<Metrics> {
  vi.resetModules();
  return import("../src/metrics");
}

const DAY_MS = 86_400_000;
// 2026-12-11 15:30 UTC.
const NOW = Date.UTC(2026, 11, 11, 15, 30);

interface SqlCall {
  query: string;
  params: Record<string, unknown>;
}

/** Answers each snapshot query by a phrase only that query contains. */
function fakeSql(answers: [string, Record<string, unknown>[]][]): { sql: AnalyticsSQLBinding; calls: SqlCall[] } {
  const calls: SqlCall[] = [];
  const sql = {
    query: async ({ query, params }: AnalyticsSQLQuery) => {
      calls.push({ query, params: (params ?? {}) as Record<string, unknown> });
      const match = answers.find(([phrase]) => query.includes(phrase));
      return {
        data: match?.[1] ?? [],
        rows: match?.[1].length ?? 0,
        statistics: { elapsed_ms: 1, rows_read: 0, bytes_read: 0 },
      };
    },
  } as AnalyticsSQLBinding;
  return { sql, calls };
}

const day = (offset: number) => new Date(Date.UTC(2026, 11, 11) + offset * DAY_MS).toISOString().slice(0, 10);

const SNAPSHOT_ANSWERS: [string, Record<string, unknown>[]][] = [
  [
    "AS visitors",
    [
      { day: `${day(-1)} 00:00:00`, visitors: "40" },
      { day: `${day(-7)} 00:00:00`, visitors: "10" },
      { day: `${day(-8)} 00:00:00`, visitors: "99" },
      { day: `${day(0)} 00:00:00`, visitors: "5" },
    ],
  ],
  [
    "AS discoverers",
    [
      { day: `${day(-1)} 00:00:00`, discoverers: "6" },
      { day: `${day(-3)} 00:00:00`, discoverers: 2 },
      { day: `${day(-9)} 00:00:00`, discoverers: "4" },
      { day: `${day(-14)} 00:00:00`, discoverers: "1" },
      { day: `${day(-15)} 00:00:00`, discoverers: "50" },
    ],
  ],
  ["AS opened", [{ opened: "21" }]],
  [
    "AS zero_result_searches",
    [
      {
        searches: "80",
        zero_result_searches: "6",
        automated_events: "250",
        all_events: "1000",
        max_sample_interval: "1",
      },
    ],
  ],
  [
    "AS opens",
    [
      { surface: "taste", opens: "30" },
      { surface: "search", opens: "12" },
    ],
  ],
];

describe("buildProductSnapshot", () => {
  it("zero-fills 28 complete days plus today and sums complete weeks", async () => {
    const { buildProductSnapshot } = await freshMetrics();
    const { sql } = fakeSql(SNAPSHOT_ANSWERS);
    const snapshot = await buildProductSnapshot(sql, NOW);

    expect(snapshot.days).toHaveLength(29);
    expect(snapshot.days[0]).toEqual({ day: day(-28), visitors: 0, discoverers: 0 });
    expect(snapshot.days.at(-1)).toEqual({ day: day(0), visitors: 5, discoverers: 0 });
    expect(snapshot.week).toEqual({
      start: day(-7),
      end: day(-1),
      visitorDays: 50,
      discoveries: 8,
      previousDiscoveries: 5,
      opened: 21,
    });
    expect(snapshot.search).toEqual({ searches: 80, zeroResultRate: 0.075 });
    expect(snapshot.surfaces).toEqual([
      { surface: "taste", opens: 30 },
      { surface: "search", opens: 12 },
    ]);
    expect(snapshot.automatedShare).toBe(0.25);
    expect(snapshot.sampled).toBe(false);
    expect(snapshot.generatedAt).toBe(new Date(NOW).toISOString());
  });

  it("passes UTC day boundaries and reads only the events dataset", async () => {
    const { buildProductSnapshot, EVENTS_DATASET } = await freshMetrics();
    const { sql, calls } = fakeSql(SNAPSHOT_ANSWERS);
    await buildProductSnapshot(sql, NOW);

    expect(calls).toHaveLength(5);
    for (const call of calls) {
      expect(call.query).toContain(`FROM ${EVENTS_DATASET}`);
      expect(call.params).toEqual({
        from: `${day(-28)}T00:00:00.000Z`,
        weekStart: `${day(-7)}T00:00:00.000Z`,
        todayStart: `${day(0)}T00:00:00.000Z`,
      });
    }
    const discoverers = calls.find((call) => call.query.includes("AS discoverers"));
    expect(discoverers?.query).toContain("blob1 IN ('save', 'like', 'rate')");
  });

  it("reports no rates without traffic and flags sampling", async () => {
    const { buildProductSnapshot } = await freshMetrics();
    const { sql } = fakeSql([
      ["AS zero_result_searches", [{ searches: "0", all_events: "0", max_sample_interval: "4" }]],
    ]);
    const snapshot = await buildProductSnapshot(sql, NOW);
    expect(snapshot.search.zeroResultRate).toBeNull();
    expect(snapshot.automatedShare).toBeNull();
    expect(snapshot.sampled).toBe(true);
    expect(snapshot.week.discoveries).toBe(0);
  });
});

describe("salts", () => {
  it("writes today's and tomorrow's salts, each expiring two hours after its day", async () => {
    const { ensureSalts } = await freshMetrics();
    const now = Date.UTC(2031, 0, 5, 10);
    await ensureSalts(env.PRODUCT_KV, now);

    const { keys } = await env.PRODUCT_KV.list({ prefix: "salt:2031-01-0" });
    expect(keys.map((key) => [key.name, key.expiration])).toEqual([
      ["salt:2031-01-05", Date.UTC(2031, 0, 6, 2) / 1000],
      ["salt:2031-01-06", Date.UTC(2031, 0, 7, 2) / 1000],
    ]);
    const salt = await env.PRODUCT_KV.get("salt:2031-01-05");
    expect(salt).toMatch(/^[0-9a-f]{64}$/);
    expect(await env.PRODUCT_KV.get("salt:2031-01-06")).not.toBe(salt);
  });

  it("never replaces a salt that exists", async () => {
    const { ensureSalts } = await freshMetrics();
    const now = Date.UTC(2031, 1, 5, 10);
    await env.PRODUCT_KV.put("salt:2031-02-05", "kept");
    await ensureSalts(env.PRODUCT_KV, now);
    expect(await env.PRODUCT_KV.get("salt:2031-02-05")).toBe("kept");
  });

  it("reads today's salt once and caches it for the day", async () => {
    const { saltFor } = await freshMetrics();
    const now = Date.UTC(2031, 2, 5, 10);
    await env.PRODUCT_KV.put("salt:2031-03-05", "march");
    const get = vi.spyOn(env.PRODUCT_KV, "get");

    expect(await saltFor(env.PRODUCT_KV, now)).toBe("march");
    expect(await saltFor(env.PRODUCT_KV, now + 3600_000)).toBe("march");
    expect(get).toHaveBeenCalledTimes(1);
    get.mockRestore();
  });

  it("returns null for a missing salt and waits a minute before asking again", async () => {
    const { saltFor } = await freshMetrics();
    const now = Date.UTC(2031, 3, 5, 10);
    const get = vi.spyOn(env.PRODUCT_KV, "get");

    expect(await saltFor(env.PRODUCT_KV, now)).toBeNull();
    expect(await saltFor(env.PRODUCT_KV, now + 30_000)).toBeNull();
    expect(get).toHaveBeenCalledTimes(1);
    await env.PRODUCT_KV.put("salt:2031-04-05", "april");
    expect(await saltFor(env.PRODUCT_KV, now + 61_000)).toBe("april");
    get.mockRestore();
  });
});

describe("hourly cron", () => {
  it("rotates salts and stores the snapshot", async () => {
    await env.PRODUCT_KV.delete("snapshot");
    const { sql } = fakeSql(SNAPSHOT_ANSWERS);
    const worker = await loadWorker();
    const scheduledTime = Date.UTC(2031, 4, 5, 10);
    await worker.scheduled?.(
      createScheduledController({ scheduledTime, cron: "0 * * * *" }),
      testEnv(serviceAccount, { ANALYTICS_SQL: sql }),
    );

    const stored = JSON.parse((await env.PRODUCT_KV.get("snapshot")) ?? "null") as { generatedAt: string };
    expect(stored.generatedAt).toBe(new Date(scheduledTime).toISOString());
    expect(await env.PRODUCT_KV.get("salt:2031-05-05")).toMatch(/^[0-9a-f]{64}$/);
    expect(await env.PRODUCT_KV.get("salt:2031-05-06")).toMatch(/^[0-9a-f]{64}$/);
  });

  it("keeps the last snapshot and still writes salts when a query fails", async () => {
    await env.PRODUCT_KV.put("snapshot", "previous");
    const sql = {
      query: async () => {
        throw new Error("analytics unavailable");
      },
    } as unknown as AnalyticsSQLBinding;
    const worker = await loadWorker();
    const scheduledTime = Date.UTC(2031, 5, 5, 10);

    await expect(
      worker.scheduled?.(
        createScheduledController({ scheduledTime, cron: "0 * * * *" }),
        testEnv(serviceAccount, { ANALYTICS_SQL: sql }),
      ),
    ).rejects.toThrow("analytics unavailable");
    expect(await env.PRODUCT_KV.get("snapshot")).toBe("previous");
    expect(await env.PRODUCT_KV.get("salt:2031-06-05")).toMatch(/^[0-9a-f]{64}$/);
  });
});
