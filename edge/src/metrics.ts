import { API_SOURCE, MIN_DISCOVERY_RATING } from "./events";

/** Must match the dataset in wrangler.toml. */
export const EVENTS_DATASET = "cinematch_events";
// The Analytics SQL API reads Analytics Engine datasets under this schema.
const EVENTS_TABLE = `events.analyticsEngine.${EVENTS_DATASET}`;

const SNAPSHOT_KEY = "snapshot";
const SALT_PREFIX = "salt:";
const DAY_MS = 86_400_000;
const TREND_DAYS = 28;
const WEEK_DAYS = 7;
// KV rejects an expiration under 60 s away, and the cron can write today's salt just before midnight.
const SALT_GRACE_SECONDS = 600;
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
 * location has tomorrow's before it starts. KV deletes each one 10 minutes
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
}

// Analytics SQL rejects parentheses nested three deep, so this has no outer pair. Only AND it into a WHERE clause.
const DISCOVERY = `blob9 = '${API_SOURCE}' AND (blob1 = 'like' OR (blob1 = 'rate' AND double2 >= ${MIN_DISCOVERY_RATING}))`;
const PEOPLE = "blob5 = '' AND index1 != ''";

// count() and countIf() are weighted for sampling by the API. count(DISTINCT) is
// not, and Analytics Engine samples only a hash with many events.
const UTC_DAY = "toStartOfInterval(timestamp, INTERVAL '1' DAY, 'UTC')";

// API rows are keyed by account, so counting them here would add a second hash per person.
const DAILY_VISITORS = `
  SELECT ${UTC_DAY} AS utc_day, count(DISTINCT index1) AS visitors
  FROM ${EVENTS_TABLE}
  WHERE timestamp >= $from AND ${PEOPLE} AND blob9 != '${API_SOURCE}'
  GROUP BY ${UTC_DAY}`;

const DAILY_DISCOVERERS = `
  SELECT ${UTC_DAY} AS utc_day, count(DISTINCT index1) AS discoverers
  FROM ${EVENTS_TABLE}
  WHERE timestamp >= $from AND ${PEOPLE} AND ${DISCOVERY}
  GROUP BY ${UTC_DAY}`;

const WEEK_OPENERS = `
  SELECT count(DISTINCT index1) AS opened
  FROM ${EVENTS_TABLE}
  WHERE timestamp >= $weekStart AND timestamp < $todayStart AND ${PEOPLE} AND blob1 = 'open'`;

const WEEK_HEALTH = `
  SELECT
    countIf(blob1 = 'search' AND blob5 = '') AS searches,
    countIf(blob1 = 'search' AND blob5 = '' AND double2 = 0) AS zero_result_searches,
    countIf(blob5 != '') AS automated_events,
    count() AS all_events
  FROM ${EVENTS_TABLE}
  WHERE timestamp >= $weekStart AND timestamp < $todayStart`;

const WEEK_SURFACES = `
  SELECT blob2 AS surface, count() AS opens
  FROM ${EVENTS_TABLE}
  WHERE timestamp >= $weekStart AND timestamp < $todayStart AND blob5 = '' AND blob1 = 'open'
  GROUP BY blob2
  ORDER BY opens DESC
  LIMIT 8`;

/** The snapshot queries, exported so tests can check them against the API's rules. */
export const SNAPSHOT_QUERIES = { DAILY_VISITORS, DAILY_DISCOVERERS, WEEK_OPENERS, WEEK_HEALTH, WEEK_SURFACES };

// Counts may arrive as numbers or as strings.
function numberOf(value: unknown): number {
  const parsed = typeof value === "number" ? value : Number(value);
  return Number.isFinite(parsed) ? parsed : 0;
}

// The docs do not fix how a DateTime is serialized, so accept a date string or epoch seconds or milliseconds.
function dayKey(value: unknown): string {
  if (typeof value === "number") return utcDay(value < 1e11 ? value * 1000 : value);
  const text = String(value);
  return /^\d{4}-\d{2}-\d{2}/.test(text) ? text.slice(0, 10) : "";
}

/** Throws when rows arrive but none fall on a day in the window, so a format change keeps the last snapshot. */
function byDay(rows: Record<string, unknown>[], column: string, window: ReadonlySet<string>): Map<string, number> {
  const counts = new Map(rows.map((row) => [dayKey(row.utc_day), numberOf(row[column])]));
  if (rows.length > 0 && ![...counts.keys()].some((day) => window.has(day))) {
    throw new Error(`no ${column} row matched a day in the window`);
  }
  return counts;
}

/** Hashes change daily, so summing daily distinct counts gives visitor-days and account-days. */
export async function buildProductSnapshot(sql: AnalyticsSQLBinding, now: number): Promise<ProductSnapshot> {
  const today = dayStart(now);
  const from = today - TREND_DAYS * DAY_MS;
  const weekStart = today - WEEK_DAYS * DAY_MS;
  // Whole seconds with a zone, the documented timestamp form.
  const iso = (ms: number) => new Date(ms).toISOString().replace(".000Z", "Z");
  const trend = { from: iso(from) };
  const week = { weekStart: iso(weekStart), todayStart: iso(today) };

  const run = async (query: string, params: Record<string, string>) => (await sql.query({ query, params })).data;
  const [visitorRows, discovererRows, openerRows, healthRows, surfaceRows] = await Promise.all([
    run(DAILY_VISITORS, trend),
    run(DAILY_DISCOVERERS, trend),
    run(WEEK_OPENERS, week),
    run(WEEK_HEALTH, week),
    run(WEEK_SURFACES, week),
  ]);

  const window = new Set(Array.from({ length: TREND_DAYS + 1 }, (_, index) => utcDay(from + index * DAY_MS)));
  const visitors = byDay(visitorRows, "visitors", window);
  const discoverers = byDay(discovererRows, "discoverers", window);
  const days: DayCount[] = [...window].map((day) => ({
    day,
    visitors: visitors.get(day) ?? 0,
    discoverers: discoverers.get(day) ?? 0,
  }));
  const complete = days.slice(0, TREND_DAYS);
  const sum = (list: DayCount[], key: "visitors" | "discoverers") => list.reduce((total, d) => total + d[key], 0);
  const thisWeek = complete.slice(-WEEK_DAYS);
  const lastWeek = complete.slice(-2 * WEEK_DAYS, -WEEK_DAYS);

  const health = healthRows[0] ?? {};
  const searches = numberOf(health.searches);
  const allEvents = numberOf(health.all_events);

  return {
    generatedAt: new Date(now).toISOString(),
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
