import { createScheduledController } from "cloudflare:test";
import { env } from "cloudflare:workers";
import { beforeAll, describe, expect, it, vi } from "vitest";
import { loadWorker, testEnv } from "./harness";
import { createServiceAccount, type ServiceAccount } from "./upstream";
import { SNAPSHOT_QUERIES } from "../src/metrics";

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
      { utc_day: `${day(-1)} 00:00:00`, visitors: "40" },
      { utc_day: `${day(-7)} 00:00:00`, visitors: "10" },
      { utc_day: `${day(-8)} 00:00:00`, visitors: "99" },
      { utc_day: `${day(0)} 00:00:00`, visitors: "5" },
    ],
  ],
  [
    "AS discoverers",
    [
      { utc_day: `${day(-1)} 00:00:00`, discoverers: "6" },
      { utc_day: `${day(-3)} 00:00:00`, discoverers: 2 },
      { utc_day: `${day(-9)} 00:00:00`, discoverers: "4" },
      { utc_day: `${day(-14)} 00:00:00`, discoverers: "1" },
      { utc_day: `${day(-15)} 00:00:00`, discoverers: "50" },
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
    expect(snapshot.generatedAt).toBe(new Date(NOW).toISOString());
  });

  it("passes each query exactly its UTC day boundaries", async () => {
    const { buildProductSnapshot } = await freshMetrics();
    const { sql, calls } = fakeSql(SNAPSHOT_ANSWERS);
    await buildProductSnapshot(sql, NOW);

    expect(calls).toHaveLength(5);
    const trend = { from: `${day(-28)}T00:00:00Z` };
    const week = { weekStart: `${day(-7)}T00:00:00Z`, todayStart: `${day(0)}T00:00:00Z` };
    for (const call of calls) {
      expect(call.params).toEqual(call.query.includes("$from") ? trend : week);
      const placeholders = new Set([...call.query.matchAll(/\$(\w+)/g)].map((match) => match[1]));
      expect(placeholders).toEqual(new Set(Object.keys(call.params ?? {})));
    }
  });

  // The Analytics SQL API's documented rules for Workers Analytics Engine datasets.
  it.each(Object.entries(SNAPSHOT_QUERIES))("%s follows the Analytics SQL API rules", (_name, query) => {
    expect(query).toContain("FROM events.analyticsEngine.cinematch_events");
    expect(query).toMatch(/WHERE timestamp >= \$(from|weekStart)/);
    expect(query).not.toMatch(/_sample_interval|sampleInterval|\b(max|min|uniq\w*)\(|FORMAT|accountTag/i);
    expect(query).not.toMatch(/count\((?!\)|DISTINCT )/);
  });

  // Analytics SQL fails with "recursion limit exceeded" when parentheses nest three deep.
  it.each(Object.entries(SNAPSHOT_QUERIES))("%s nests parentheses at most two deep", (_name, query) => {
    let depth = 0;
    let deepest = 0;
    for (const char of query.replace(/'[^']*'/g, "''")) {
      if (char === "(") deepest = Math.max(deepest, ++depth);
      if (char === ")") depth--;
    }
    expect(depth).toBe(0);
    expect(deepest).toBeLessThanOrEqual(2);
  });

  it("keeps automated traffic, today and the wrong events out of each count", () => {
    const { DAILY_VISITORS, DAILY_DISCOVERERS, WEEK_OPENERS, WEEK_HEALTH, WEEK_SURFACES } = SNAPSHOT_QUERIES;
    for (const query of [DAILY_VISITORS, DAILY_DISCOVERERS, WEEK_OPENERS]) {
      expect(query).toContain("blob5 = '' AND index1 != ''");
    }
    for (const query of [WEEK_OPENERS, WEEK_HEALTH, WEEK_SURFACES]) {
      expect(query).toContain("timestamp < $todayStart");
    }
    expect(DAILY_VISITORS).toContain("GROUP BY toStartOfInterval(timestamp, INTERVAL '1' DAY, 'UTC')");
    expect(DAILY_VISITORS).toContain("AND blob9 != 'api'");
    expect(DAILY_DISCOVERERS).toContain("GROUP BY toStartOfInterval(timestamp, INTERVAL '1' DAY, 'UTC')");
    expect(WEEK_SURFACES).toContain("GROUP BY blob2");
    expect(DAILY_DISCOVERERS).toContain("AND blob9 = 'api' AND (blob1 = 'like' OR (blob1 = 'rate' AND double2 >= 7))");
    expect(WEEK_OPENERS).toContain("blob1 = 'open'");
    expect(WEEK_HEALTH).toContain("countIf(blob1 = 'search' AND blob5 = '' AND double2 = 0) AS zero_result_searches");
    expect(WEEK_HEALTH).toContain("countIf(blob5 != '') AS automated_events");
    expect(WEEK_SURFACES).toContain("blob5 = '' AND blob1 = 'open'");
  });

  it.each([
    ["a date string", (offset: number) => `${day(offset)}T00:00:00Z`],
    ["epoch seconds", (offset: number) => (Date.UTC(2026, 11, 11) + offset * DAY_MS) / 1000],
    ["epoch milliseconds", (offset: number) => Date.UTC(2026, 11, 11) + offset * DAY_MS],
  ])("reads days returned as %s", async (_label, format) => {
    const { buildProductSnapshot } = await freshMetrics();
    const { sql } = fakeSql([["AS visitors", [{ utc_day: format(-1), visitors: "9" }]]]);
    const snapshot = await buildProductSnapshot(sql, NOW);
    expect(snapshot.days.at(-2)).toEqual({ day: day(-1), visitors: 9, discoverers: 0 });
  });

  it("fails rather than report zeros when no returned day matches the window", async () => {
    const { buildProductSnapshot } = await freshMetrics();
    const { sql } = fakeSql([["AS visitors", [{ utc_day: "Thursday", visitors: "9" }]]]);
    await expect(buildProductSnapshot(sql, NOW)).rejects.toThrow("no visitors row matched");
  });

  it("reports no rates without traffic", async () => {
    const { buildProductSnapshot } = await freshMetrics();
    const { sql } = fakeSql([["AS zero_result_searches", [{ searches: "0", all_events: "0" }]]]);
    const snapshot = await buildProductSnapshot(sql, NOW);
    expect(snapshot.search.zeroResultRate).toBeNull();
    expect(snapshot.automatedShare).toBeNull();
    expect(snapshot.week.discoveries).toBe(0);
  });
});

describe("salts", () => {
  it("writes today's and tomorrow's salts, each expiring 10 minutes after its day", async () => {
    const { ensureSalts } = await freshMetrics();
    const now = Date.UTC(2031, 0, 5, 10);
    await ensureSalts(env.PRODUCT_KV, now);

    const { keys } = await env.PRODUCT_KV.list({ prefix: "salt:2031-01-0" });
    expect(keys.map((key) => [key.name, key.expiration])).toEqual([
      ["salt:2031-01-05", Date.UTC(2031, 0, 6, 0, 10) / 1000],
      ["salt:2031-01-06", Date.UTC(2031, 0, 7, 0, 10) / 1000],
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

  it("switches to the new day's salt at midnight UTC", async () => {
    const { saltFor } = await freshMetrics();
    await env.PRODUCT_KV.put("salt:2031-09-05", "sep-5");
    await env.PRODUCT_KV.put("salt:2031-09-06", "sep-6");

    expect(await saltFor(env.PRODUCT_KV, Date.UTC(2031, 8, 5, 23))).toBe("sep-5");
    expect(await saltFor(env.PRODUCT_KV, Date.UTC(2031, 8, 6, 1))).toBe("sep-6");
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
    const { sql } = fakeSql([["AS opened", [{ opened: "3" }]]]);
    const worker = await loadWorker();
    const scheduledTime = Date.UTC(2031, 4, 5, 10);
    await worker.scheduled?.(
      createScheduledController({ scheduledTime, cron: "0 * * * *" }),
      testEnv(serviceAccount, { ANALYTICS_SQL: sql }),
    );

    const stored = JSON.parse((await env.PRODUCT_KV.get("snapshot")) ?? "null") as {
      generatedAt: string;
      week: { opened: number };
    };
    expect(stored.generatedAt).toBe(new Date(scheduledTime).toISOString());
    expect(stored.week.opened).toBe(3);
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
