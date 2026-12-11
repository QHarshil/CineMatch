import { API_BASE } from "./api";

/**
 * Cookie-free product events. They queue in memory and are sent as one beacon
 * when the page is hidden, after 15 seconds without an event, or at 20 events.
 * The Worker writes them to Analytics Engine; see edge/src/events.ts for the
 * accepted names and fields.
 */

export type ProductEventName =
  | "view"
  | "search"
  | "open"
  | "save"
  | "like"
  | "dislike"
  | "watch"
  | "skip"
  | "rate"
  | "dismiss"
  | "mood"
  | "taste_pick"
  | "signin_start"
  | "signin_done"
  | "assistant";

export interface ProductEvent {
  name: ProductEventName;
  /** Where it happened: a route template such as /movie/[id], or a list such as title:similar. */
  surface?: string;
  detail?: string;
  /** Zero-based position in the list the title was opened or picked from. */
  position?: number;
  count?: number;
}

export const OPT_OUT_KEY = "cinematch:no-count";

/** Set by /auth/callback on the page a magic link lands on. */
export const SIGNED_IN_HASH = "#signed-in";
// Matches MAX_EVENTS_PER_BATCH in edge/src/events.ts.
const MAX_BATCH = 20;
const QUIET_FLUSH_MS = 15_000;

let queue: ProductEvent[] = [];
let signedIn = false;
// Holds the choice only when localStorage refuses it; otherwise storage
// decides, so another tab's change applies here too.
let optedOut = false;
// document.referrer keeps the landing page's referrer through client-side
// navigation, so only the first beacon after a page load carries it.
let referrerSent = false;
let flushTimer: ReturnType<typeof setTimeout> | undefined;
let listening = false;

export function setTelemetrySignedIn(value: boolean): void {
  signedIn = value;
}

/** False when the browser sends Global Privacy Control or Do Not Track, or the visitor opted out on /product. */
export function countingAllowed(): boolean {
  if (typeof window === "undefined" || optedOut) return false;
  const nav = navigator as Navigator & { globalPrivacyControl?: boolean };
  if (nav.globalPrivacyControl === true || nav.doNotTrack === "1") return false;
  try {
    return localStorage.getItem(OPT_OUT_KEY) !== "1";
  } catch {
    return true;
  }
}

export function setCountingOptOut(optOut: boolean): void {
  optedOut = false;
  try {
    if (optOut) localStorage.setItem(OPT_OUT_KEY, "1");
    else localStorage.removeItem(OPT_OUT_KEY);
  } catch {
    // Without storage the choice lasts until the page is reloaded.
    optedOut = optOut;
  }
  if (optOut) queue = [];
}

export function track(event: ProductEvent): void {
  if (!countingAllowed()) return;
  queue.push(event);
  listenForPageHide();
  if (queue.length >= MAX_BATCH) {
    flushEvents();
    return;
  }
  clearTimeout(flushTimer);
  flushTimer = setTimeout(flushEvents, QUIET_FLUSH_MS);
}

function listenForPageHide(): void {
  if (listening) return;
  listening = true;
  document.addEventListener("visibilitychange", () => {
    if (document.visibilityState === "hidden") flushEvents();
  });
  window.addEventListener("pagehide", flushEvents);
}

/** The referring site's host, or "" for direct visits and links within CineMatch. */
function externalReferrer(): string {
  try {
    const host = new URL(document.referrer).host;
    return host === window.location.host ? "" : host;
  } catch {
    return "";
  }
}

/** Sends everything queued. text/plain keeps the beacon a simple request, so no preflight is needed. */
export function flushEvents(): void {
  clearTimeout(flushTimer);
  // Another tab may have opted out since these were queued.
  if (!countingAllowed()) queue = [];
  if (queue.length === 0) return;
  // track() flushes at MAX_BATCH, so the queue always fits one request.
  const body = JSON.stringify({ events: queue, signedIn, referrer: referrerSent ? "" : externalReferrer() });
  queue = [];
  referrerSent = true;
  const url = `${API_BASE}/events`;
  const sent =
    typeof navigator.sendBeacon === "function" && navigator.sendBeacon(url, new Blob([body], { type: "text/plain" }));
  if (!sent) {
    fetch(url, {
      method: "POST",
      body,
      keepalive: true,
      credentials: "omit",
      headers: { "Content-Type": "text/plain" },
    }).catch(() => undefined);
  }
}

/** /movie/<uuid> becomes /movie/[id], so views group by page type. */
export function routeTemplate(pathname: string): string {
  return pathname
    .toLowerCase()
    .replace(/\/[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}(?=\/|$)/g, "/[id]")
    .slice(0, 48);
}
