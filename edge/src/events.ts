import { truncatedAddress } from "./clientip";

/**
 * Product events: the browser sends them in batches of up to 20, and the
 * Worker writes one Analytics Engine data point per event. Nothing reaches
 * Cloud Run or Supabase.
 *
 * Data point layout, which the snapshot queries in metrics.ts read:
 *   index1  visitor-day hash ("" when no salt exists yet)
 *   blob1   event name        blob5  bot reason ("" for people)
 *   blob2   surface           blob6  "mobile" or "desktop"
 *   blob3   detail            blob7  "1" when signed in
 *   blob4   country           blob8  referrer host, on views only
 *   double1 position in a list, double2 count (search results, rating score, assistant picks shown)
 */

export const EVENT_NAMES = new Set([
  "view",
  "search",
  "open",
  "save",
  "like",
  "dislike",
  "watch",
  "skip",
  "rate",
  "dismiss",
  "mood",
  "taste_pick",
  "signin_start",
  "signin_done",
  "assistant",
]);

/**
 * What counts toward the north star: a like, a save or a rating at or above
 * MIN_DISCOVERY_RATING out of 10. A low rating means the visitor did not want
 * the title. Rate events carry the score in double2.
 */
export const DISCOVERY_EVENTS = ["save", "like"] as const;
export const MIN_DISCOVERY_RATING = 7;

export const MAX_EVENTS_BODY_BYTES = 4096;
export const MAX_EVENTS_PER_BATCH = 20;

const SURFACE = /^[a-z0-9/[\]_:-]{1,48}$/;
const DETAIL = /^[a-z0-9_-]{1,32}$/;
const HOST = /^[a-z0-9.-]{1,100}$/;
const MAX_NUMBER = 10_000;

export interface ProductEvent {
  name: string;
  surface: string;
  detail: string;
  position: number;
  count: number;
}

export interface EventBatch {
  events: ProductEvent[];
  signedIn: boolean;
  referrer: string;
}

function boundedInteger(value: unknown): number {
  return typeof value === "number" && Number.isInteger(value) && value >= 0 && value <= MAX_NUMBER ? value : 0;
}

function matching(value: unknown, pattern: RegExp): string {
  return typeof value === "string" && pattern.test(value) ? value : "";
}

/**
 * Parses a beacon body. Unknown event names are dropped one by one; a body
 * that is not a batch, or holds more events than allowed, returns null.
 */
export function parseEventBatch(text: string): EventBatch | null {
  let parsed: unknown;
  try {
    parsed = JSON.parse(text);
  } catch {
    return null;
  }
  if (typeof parsed !== "object" || parsed === null) return null;
  const body = parsed as Record<string, unknown>;
  if (!Array.isArray(body.events) || body.events.length > MAX_EVENTS_PER_BATCH) return null;

  const events: ProductEvent[] = [];
  for (const raw of body.events) {
    if (typeof raw !== "object" || raw === null) continue;
    const event = raw as Record<string, unknown>;
    if (typeof event.name !== "string" || !EVENT_NAMES.has(event.name)) continue;
    events.push({
      name: event.name,
      surface: matching(event.surface, SURFACE),
      detail: matching(event.detail, DETAIL),
      position: boundedInteger(event.position),
      count: boundedInteger(event.count),
    });
  }
  return {
    events,
    signedIn: body.signedIn === true,
    referrer: matching(typeof body.referrer === "string" ? body.referrer.toLowerCase() : "", HOST),
  };
}

// Crawlers, scripts and headless browsers that announce themselves.
const BOT_USER_AGENT =
  /bot|crawl|spider|slurp|headless|lighthouse|facebookexternalhit|meta-external|python|curl|wget|go-http|axios|node-fetch|okhttp|java\//i;

// Cloud and crawler networks. Meta (32934) rendered title pages with a normal
// Chrome user agent and drained the OMDb key, so the user agent alone misses it.
const CRAWLER_ASNS = new Set([
  32934, // Meta
  15169, // Google
  396982, // Google Cloud
  8075, // Microsoft
  16509, // Amazon
  14618, // Amazon
  14061, // DigitalOcean
  24940, // Hetzner
  16276, // OVH
  63949, // Akamai Linode
  20473, // Vultr
  45102, // Alibaba
  132203, // Tencent
  55967, // Baidu
  38365, // Baidu
  13238, // Yandex
]);

/** Why a request looks automated, or "" when it looks like a person. Tagged rows are kept and filtered at query time. */
export function botReason(headers: Headers, asn: unknown): string {
  const userAgent = headers.get("User-Agent") ?? "";
  if (userAgent === "" || BOT_USER_AGENT.test(userAgent)) return "ua";
  if (typeof asn === "number" && CRAWLER_ASNS.has(asn)) return "asn";
  if (!headers.has("Accept-Language")) return "headers";
  return "";
}

export function deviceClass(headers: Headers): "mobile" | "desktop" {
  if (headers.get("Sec-CH-UA-Mobile") === "?1") return "mobile";
  return /Mobi|Android|iPhone|iPad/i.test(headers.get("User-Agent") ?? "") ? "mobile" : "desktop";
}

/**
 * The first 64 bits of SHA-256 over the day's salt, the site, the truncated
 * address and the user agent. The salt is random and deleted 10 minutes
 * after its day, after which nobody can link the hash to another day's or
 * recompute it from an address.
 */
export async function visitorHash(salt: string, site: string, ip: string, userAgent: string): Promise<string> {
  const input = new TextEncoder().encode(`${salt}|${site}|${truncatedAddress(ip)}|${userAgent}`);
  const digest = new Uint8Array(await crypto.subtle.digest("SHA-256", input));
  return [...digest.subarray(0, 8)].map((byte) => byte.toString(16).padStart(2, "0")).join("");
}

export interface RequestContext {
  visitor: string;
  country: string;
  bot: string;
  device: string;
}

export function writeEvents(dataset: AnalyticsEngineDataset, batch: EventBatch, context: RequestContext): void {
  for (const event of batch.events) {
    dataset.writeDataPoint({
      indexes: [context.visitor],
      blobs: [
        event.name,
        event.surface,
        event.detail,
        context.country,
        context.bot,
        context.device,
        batch.signedIn ? "1" : "0",
        event.name === "view" ? batch.referrer : "",
      ],
      doubles: [event.position, event.count],
    });
  }
}
