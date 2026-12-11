/**
 * Whether this browser may be counted. Shared by the event beacon and the API
 * client, which marks writes with NO_COUNT_HEADER so the edge skips them.
 */

export const OPT_OUT_KEY = "cinematch:no-count";

// The edge Worker does not count a write that carries it.
export const NO_COUNT_HEADER = "X-No-Count";

// Holds the choice only when localStorage refuses it; otherwise storage
// decides, so another tab's change applies here too.
let optedOut = false;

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

export function storeCountingOptOut(optOut: boolean): void {
  optedOut = false;
  try {
    if (optOut) localStorage.setItem(OPT_OUT_KEY, "1");
    else localStorage.removeItem(OPT_OUT_KEY);
  } catch {
    // Without storage the choice lasts until the page is reloaded.
    optedOut = optOut;
  }
}

/** Headers for an API write the edge would otherwise count. */
export function countingHeaders(): Record<string, string> {
  return countingAllowed() ? {} : { [NO_COUNT_HEADER]: "1" };
}
