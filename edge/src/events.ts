import { truncatedAddress } from "./clientip";
import { unverifiedClaims } from "./idtoken";

/**
 * Product events: the browser sends them in batches of up to 20, and the
 * Worker writes one when the API adds an interaction or saves a rating. Each
 * is one Analytics Engine data point. Beacons never reach Cloud Run or Supabase.
 *
 * Data point layout, which the snapshot queries in metrics.ts read:
 *   index1  visitor-day hash, or account-day hash on API rows ("" when unknown)
 *   blob1   event name        blob5  bot reason ("" for people)
 *   blob2   surface           blob6  "mobile" or "desktop"
 *   blob3   detail            blob7  "1" when signed in
 *   blob4   country           blob8  referrer host, on views only
 *   blob9   "api" when the Worker wrote it from an accepted API write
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

/** blob9 on events the Worker wrote from an accepted API write. Only these count toward the north star, since beacons can be forged. */
export const API_SOURCE = "api";

/** A rating at or above this, out of 10, counts as a discovery. A lower one means the visitor did not want the title. */
export const MIN_DISCOVERY_RATING = 7;

/** Sent by the frontend on interaction and rating writes when counting is off. */
export const NO_COUNT_HEADER = "X-No-Count";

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

/** Global Privacy Control, Do Not Track, or the visitor's opt-out. */
export function countingRefused(headers: Headers): boolean {
  return headers.get("Sec-GPC") === "1" || headers.get("DNT") === "1" || headers.get(NO_COUNT_HEADER) === "1";
}

export function deviceClass(headers: Headers): "mobile" | "desktop" {
  if (headers.get("Sec-CH-UA-Mobile") === "?1") return "mobile";
  return /Mobi|Android|iPhone|iPad/i.test(headers.get("User-Agent") ?? "") ? "mobile" : "desktop";
}

async function shortHash(input: string): Promise<string> {
  const digest = new Uint8Array(await crypto.subtle.digest("SHA-256", new TextEncoder().encode(input)));
  return [...digest.subarray(0, 8)].map((byte) => byte.toString(16).padStart(2, "0")).join("");
}

/**
 * The first 64 bits of SHA-256 over the day's salt, the site, the truncated
 * address and the user agent. The salt is random and deleted 10 minutes
 * after its day, after which nobody can link the hash to another day's or
 * recompute it from an address.
 */
export function visitorHash(salt: string, site: string, ip: string, userAgent: string): Promise<string> {
  return shortHash(`${salt}|${site}|${truncatedAddress(ip)}|${userAgent}`);
}

/** Like visitorHash, over the account ID, so one account counts once a day whatever browser or address it uses. */
export function accountHash(salt: string, accountId: string): Promise<string> {
  return shortHash(`${salt}|account|${accountId}`);
}

/**
 * The subject of the Supabase JWT, read the way Go's extractBearerToken reads
 * it: Authorization, or X-Authorization when that is empty. Call it only
 * after the backend accepted the request, which means it verified the token.
 * Two different tokens return "", so a hop that dropped Authorization could
 * not make the Worker read a token Go never checked.
 */
export function verifiedAccountId(headers: Headers): string {
  const primary = headers.get("Authorization");
  const copy = headers.get("X-Authorization");
  if (primary && copy && primary !== copy) return "";
  const header = primary || copy || "";
  if (!header.startsWith("Bearer ")) return "";
  const sub = unverifiedClaims(header.slice("Bearer ".length))?.sub;
  return typeof sub === "string" ? sub : "";
}

const INTERACTION_TYPES = new Set(["like", "dislike", "watch", "skip"]);

function parsedObject(text: string): Record<string, unknown> {
  try {
    const parsed: unknown = JSON.parse(text);
    return typeof parsed === "object" && parsed !== null ? (parsed as Record<string, unknown>) : {};
  } catch {
    return {};
  }
}

/**
 * The event for an API write the backend accepted: an interaction it added
 * (POST /interactions answers {"action":"added","type":...}) or a rating it
 * saved (PUT /ratings answers {"action":"saved"} for a score of 1 to 10).
 * Removals, cleared ratings and anything else return null.
 */
export function acceptedWriteEvent(path: string, requestBody: string, responseBody: string): ProductEvent | null {
  const reply = parsedObject(responseBody);
  if (path === "/interactions" && reply.action === "added" && typeof reply.type === "string") {
    if (!INTERACTION_TYPES.has(reply.type)) return null;
    return { name: reply.type, surface: "", detail: "", position: 0, count: 0 };
  }
  if (path === "/ratings" && reply.action === "saved") {
    const score = parsedObject(requestBody).score;
    if (typeof score !== "number" || !Number.isInteger(score) || score < 1 || score > 10) return null;
    return { name: "rate", surface: "", detail: "", position: 0, count: score };
  }
  return null;
}

export interface RequestContext {
  visitor: string;
  country: string;
  bot: string;
  device: string;
  /** API_SOURCE for events the Worker wrote itself, "" for beacons. */
  source: string;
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
        context.source,
      ],
      doubles: [event.position, event.count],
    });
  }
}
