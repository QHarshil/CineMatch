import { API_BASE } from "./api";

/** One UTC day of edge/src/metrics.ts ProductSnapshot.days. */
export interface DayCount {
  day: string;
  visitors: number;
  discoverers: number;
}

/** The hourly snapshot the Worker serves at /metrics; built in edge/src/metrics.ts. */
export interface ProductSnapshot {
  generatedAt: string;
  days: DayCount[];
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

function isProductSnapshot(value: unknown): value is ProductSnapshot {
  if (typeof value !== "object" || value === null) return false;
  const snapshot = value as Partial<ProductSnapshot>;
  return (
    typeof snapshot.generatedAt === "string" &&
    Array.isArray(snapshot.days) &&
    Array.isArray(snapshot.surfaces) &&
    typeof snapshot.week?.discoveries === "number" &&
    typeof snapshot.search?.searches === "number"
  );
}

/**
 * The latest snapshot, or null before the first hourly run and in builds
 * with no API configured (CI). During an ISR revalidation any other failure
 * throws, so the last good page stays. A production build has no earlier
 * page, so it renders the collecting state instead of failing the deploy.
 */
export async function fetchProductSnapshot(): Promise<ProductSnapshot | null> {
  if (API_BASE.startsWith("http://localhost")) return null;
  try {
    const response = await fetch(`${API_BASE}/metrics`);
    if (response.status === 503) return null;
    if (!response.ok) throw new Error(`Product snapshot request failed: ${response.status}`);
    const body: unknown = await response.json();
    if (!isProductSnapshot(body)) throw new Error("Product snapshot has an unexpected shape");
    return body;
  } catch (error) {
    if (process.env.NEXT_PHASE === "phase-production-build") return null;
    throw error;
  }
}

/** A UTC day such as 2026-12-10 as "Dec 10". */
export function shortDay(day: string): string {
  return new Date(`${day}T00:00:00Z`).toLocaleDateString("en-US", { month: "short", day: "numeric", timeZone: "UTC" });
}

export function countOf(count: number, one: string, many: string): string {
  return `${count.toLocaleString("en-US")} ${count === 1 ? one : many}`;
}

/** Share of a total, or null when the total is zero. */
export function shareOf(part: number, total: number): number | null {
  return total > 0 ? part / total : null;
}

export function formatShare(share: number | null): string {
  if (share === null) return "None yet";
  const percent = share * 100;
  return `${percent > 0 && percent < 1 ? percent.toFixed(1) : Math.round(percent)}%`;
}

/** Signed change against the previous week, as shown under the north star. */
export function weekOverWeek(current: number, previous: number): { delta: number; label: string } {
  const delta = current - previous;
  const sign = delta > 0 ? "+" : delta < 0 ? "−" : "±";
  const percent = previous > 0 ? ` (${sign}${Math.round((Math.abs(delta) / previous) * 100)}%)` : "";
  return { delta, label: `${sign}${Math.abs(delta).toLocaleString("en-US")}${percent} vs the week before` };
}

const SURFACE_NAMES: Record<string, string> = {
  "home:trending": "Home, trending",
  "home:top-rated": "Home, top rated",
  "home:new": "Home, new releases",
  "title:similar": "Title page, similar titles",
  "title:fans": "Title page, fans also liked",
  "for-you:top-picks": "For You, top picks",
  "for-you:because": "For You, because you liked",
  "for-you:popular": "For You, popular",
  "for-you:demo": "For You, demo profiles",
  "browse:search": "Search results",
  "browse:catalog": "Browse",
  "search-bar": "Search suggestions",
  assistant: "Assistant picks",
  "home:taste-picks": "Home, taste matches",
  "home:saved": "Home, saved for later",
};

export function surfaceName(surface: string): string {
  return SURFACE_NAMES[surface] ?? (surface || "Other");
}
