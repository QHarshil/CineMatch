import { DISCOVERY_EVENTS } from "./events";

/** Must match the dataset in wrangler.toml. */
export const EVENTS_DATASET = "cinematch_events";

const SNAPSHOT_KEY = "snapshot";
const SALT_PREFIX = "salt:";
const DAY_MS = 86_400_000;
const TREND_DAYS = 28;
const WEEK_DAYS = 7;
// A salt outlives its day by this much, for isolates still finishing the day.
const SALT_GRACE_SECONDS = 2 * 3600;
// How long an isolate reuses a snapshot or a missing salt before asking KV again.
const SNAPSHOT_MEMO_MS = 5 * 60_000;
const SALT_MISS_MEMO_MS = 60_000;

export function utcDay(now: number): string {
  return new Date(now).toISOString().slice(0, 10);
}

function dayStart(now: number): number {
  return Math.floor(now / DAY_MS) * DAY_MS;
}

let cachedSalt: { day: string; salt: string } | null = null;
let saltMissUntil = 0;

/** Today's salt, cached for the day. Null until the cron has written one. */
export async function saltFor(kv: KVNamespace, now: number): Promise<string | null> {
  const day = utcDay(now);
  if (cachedSalt?.day === day) return cachedSalt.salt;
  if (now < saltMissUntil) return null;
  const salt = await kv.get(SALT_PREFIX + day);
  if (salt) cachedSalt = { day, salt };
  else saltMissUntil = now + SALT_MISS_MEMO_MS;
  return salt;
}

/**
 * Writes a random salt for today, if missing, and for tomorrow, so every
 * location has tomorrow's before it starts. KV deletes each one two hours
 * after its day ends.
 */
export async function ensureSalts(kv: KVNamespace, now: number): Promise<void> {
  for (const start of [dayStart(now), dayStart(now) + DAY_MS]) {
    const key = SALT_PREFIX + utcDay(start);
    if (await kv.get(key)) continue;
    const salt = [...crypto.getRandomValues(new Uint8Array(32))].map((b) => b.toString(16).padStart(2, "0")).join("");
    await kv.put(key, salt, { expiration: (start + DAY_MS) / 1000 + SALT_GRACE_SECONDS });
  }
}

export interface DayCount {
  day: string;
  visitors: number;
  discoverers: number;
}

export interface ProductSnapshot {
  generatedAt: string;
  /** The last 28 complete UTC days, then today so far. Oldest first. */
  days: DayCount[];
  /** The last 7 complete UTC days. */
  week: {
    start: string;
    end: string;
    visitorDays: number;
    discoveries: number;
    previousDiscoveries: number;
    opened: number;
  };
  search: { searches: number; zeroResultRate: number | null };
  surfaces: { surface: string; opens: number }[];
  automatedShare: number | null;
  /** True once Analytics Engine started sampling, so counts are estimates. */
  sampled: boolean;
}

const DISCOVERY_LIST = DISCOVERY_EVENTS.map((name) => `'${name}'`).join(", ");
const PEOPLE = "blob5 = '' AND index1 != ''";

const DAILY_VISITORS = `
  SELECT toStartOfInterval(timestamp, INTERVAL '1' DAY) AS day, count(DISTINCT index1) AS visitors
  FROM ${EVENTS_DATASET}
  WHERE timestamp >= $from AND ${PEOPLE}
  GROUP BY day`;

const DAILY_DISCOVERERS = `
  SELECT toStartOfInterval(timestamp, INTERVAL '1' DAY) AS day, count(DISTINCT index1) AS discoverers
  FROM ${EVENTS_DATASET}
  WHERE timestamp >= $from AND ${PEOPLE} AND blob1 IN (${DISCOVERY_LIST})
  GROUP BY day`;

const WEEK_OPENERS = `
  SELECT count(DISTINCT index1) AS opened
  FROM ${EVENTS_DATASET}
  WHERE timestamp >= $weekStart AND timestamp < $todayStart AND ${PEOPLE} AND blob1 = 'open'`;

const WEEK_HEALTH = `
  SELECT
    sumIf(_sample_interval, blob1 = 'search' AND blob5 = '') AS searches,
    sumIf(_sample_interval, blob1 = 'search' AND blob5 = '' AND double2 = 0) AS zero_result_searches,
    sumIf(_sample_interval, blob5 != '') AS automated_events,
    sum(_sample_interval) AS all_events,
    max(_sample_interval) AS max_sample_interval
  FROM ${EVENTS_DATASET}
  WHERE timestamp >= $weekStart AND timestamp < $todayStart`;

const WEEK_SURFACES = `
  SELECT blob2 AS surface, sum(_sample_interval) AS opens
  FROM ${EVENTS_DATASET}
  WHERE timestamp >= $weekStart AND timestamp < $todayStart AND blob5 = '' AND blob1 = 'open'
  GROUP BY surface
  ORDER BY opens DESC
  LIMIT 8`;

// ClickHouse returns 64-bit integers as JSON strings.
function numberOf(value: unknown): number {
  const parsed = typeof value === "number" ? value : Number(value);
  return Number.isFinite(parsed) ? parsed : 0;
}

function byDay(rows: Record<string, unknown>[], column: string): Map<string, number> {
  return new Map(rows.map((row) => [String(row.day).slice(0, 10), numberOf(row[column])]));
}

/** Runs the snapshot queries. Daily visitor hashes never repeat, so a sum of daily counts is a count of visitor-days. */
export async function buildProductSnapshot(sql: AnalyticsSQLBinding, now: number): Promise<ProductSnapshot> {
  const today = dayStart(now);
  const from = today - TREND_DAYS * DAY_MS;
  const weekStart = today - WEEK_DAYS * DAY_MS;
  const iso = (ms: number) => new Date(ms).toISOString();
  const params = { from: iso(from), weekStart: iso(weekStart), todayStart: iso(today) };

  const run = async (query: string) => (await sql.query({ query, params })).data;
  const [visitorRows, discovererRows, openerRows, healthRows, surfaceRows] = await Promise.all([
    run(DAILY_VISITORS),
    run(DAILY_DISCOVERERS),
    run(WEEK_OPENERS),
    run(WEEK_HEALTH),
    run(WEEK_SURFACES),
  ]);

  const visitors = byDay(visitorRows, "visitors");
  const discoverers = byDay(discovererRows, "discoverers");
  const days: DayCount[] = Array.from({ length: TREND_DAYS + 1 }, (_, index) => {
    const day = utcDay(from + index * DAY_MS);
    return { day, visitors: visitors.get(day) ?? 0, discoverers: discoverers.get(day) ?? 0 };
  });
  const complete = days.slice(0, TREND_DAYS);
  const sum = (list: DayCount[], key: "visitors" | "discoverers") => list.reduce((total, d) => total + d[key], 0);
  const thisWeek = complete.slice(-WEEK_DAYS);
  const lastWeek = complete.slice(-2 * WEEK_DAYS, -WEEK_DAYS);

  const health = healthRows[0] ?? {};
  const searches = numberOf(health.searches);
  const allEvents = numberOf(health.all_events);

  return {
    generatedAt: iso(now),
    days,
    week: {
      start: utcDay(weekStart),
      end: utcDay(today - DAY_MS),
      visitorDays: sum(thisWeek, "visitors"),
      discoveries: sum(thisWeek, "discoverers"),
      previousDiscoveries: sum(lastWeek, "discoverers"),
      opened: numberOf(openerRows[0]?.opened),
    },
    search: { searches, zeroResultRate: searches > 0 ? numberOf(health.zero_result_searches) / searches : null },
    surfaces: surfaceRows.map((row) => ({ surface: String(row.surface ?? ""), opens: numberOf(row.opens) })),
    automatedShare: allEvents > 0 ? numberOf(health.automated_events) / allEvents : null,
    sampled: numberOf(health.max_sample_interval) > 1,
  };
}

/** The hourly cron: salts first, so events keep hashing if the queries fail. */
export async function refreshProductSnapshot(env: Env, now: number): Promise<void> {
  await ensureSalts(env.PRODUCT_KV, now);
  const snapshot = await buildProductSnapshot(env.ANALYTICS_SQL, now);
  await env.PRODUCT_KV.put(SNAPSHOT_KEY, JSON.stringify(snapshot));
}

let memo: { body: string; until: number } | null = null;

/** The stored snapshot as JSON text, or null before the first cron run. */
export async function readProductSnapshot(kv: KVNamespace, now: number): Promise<string | null> {
  if (memo && now < memo.until) return memo.body;
  const body = await kv.get(SNAPSHOT_KEY);
  if (body !== null) memo = { body, until: now + SNAPSHOT_MEMO_MS };
  return body;
}
