import { DurableObject } from "cloudflare:workers";

export const DEFAULT_ORIGIN_DAILY_BUDGET = 8000;

// Cloud Run runs in us-central1. Each day's counter is a new object, which
// Cloudflare would otherwise place near whoever sends the day's first miss.
const BUDGET_LOCATION_HINT = "enam";

/**
 * Counts requests forwarded to Cloud Run during one UTC day. The Worker names
 * one instance per date, so every Cloudflare location shares a single count.
 */
export class OriginBudget extends DurableObject<Env> {
  constructor(ctx: DurableObjectState, env: Env) {
    super(ctx, env);
    ctx.storage.sql.exec(
      "CREATE TABLE IF NOT EXISTS forwarded (id INTEGER PRIMARY KEY CHECK (id = 1), requests INTEGER NOT NULL)",
    );
  }

  /** Counts one forwarded request and returns true, or returns false once the budget is spent. */
  reserve(budget: number): boolean {
    const counted = this.ctx.storage.sql
      .exec(
        `INSERT INTO forwarded (id, requests) SELECT 1, 1 WHERE ?1 > 0
         ON CONFLICT (id) DO UPDATE SET requests = requests + 1 WHERE requests < ?1
         RETURNING requests`,
        budget,
      )
      .toArray();
    return counted.length > 0;
  }
}

// Set once the Durable Object refuses, so the rest of the day's misses in this
// isolate are refused without another round trip.
let spentDay: string | null = null;

/** Reserves one origin request against today's budget. Throws when the counter cannot be reached. */
export async function reserveOriginRequest(env: Env, now: number): Promise<boolean> {
  const day = new Date(now).toISOString().slice(0, 10);
  if (spentDay === day) return false;
  const counter = env.ORIGIN_BUDGET.getByName(day, { locationHint: BUDGET_LOCATION_HINT });
  const allowed = await counter.reserve(dailyBudget(env.ORIGIN_DAILY_BUDGET));
  if (!allowed) spentDay = day;
  return allowed;
}

/** Parses ORIGIN_DAILY_BUDGET. Zero is allowed and refuses every forward; anything unparseable uses the default. */
export function dailyBudget(raw: string | undefined): number {
  return raw !== undefined && /^\d+$/.test(raw.trim()) ? Number(raw.trim()) : DEFAULT_ORIGIN_DAILY_BUDGET;
}

export function secondsUntilUtcMidnight(now: number): number {
  const midnight = new Date(now);
  midnight.setUTCHours(24, 0, 0, 0);
  return Math.max(1, Math.ceil((midnight.getTime() - now) / 1000));
}
