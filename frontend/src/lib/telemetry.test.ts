import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

type Telemetry = typeof import("./telemetry");

/** Imports telemetry fresh so its queue, timer and listeners start empty. */
async function freshTelemetry(): Promise<Telemetry> {
  vi.resetModules();
  return import("./telemetry");
}

const beacons: { url: string; body: unknown; type: string }[] = [];

async function blobJson(blob: Blob): Promise<unknown> {
  return JSON.parse(await blob.text());
}

function stubBeacon(accepted = true) {
  const sendBeacon = vi.fn((url: string, data?: BodyInit | null) => {
    const blob = data as Blob;
    beacons.push({ url, body: blob, type: blob.type });
    return accepted;
  });
  Object.defineProperty(navigator, "sendBeacon", { value: sendBeacon, configurable: true });
  return sendBeacon;
}

function setPrivacySignals({ gpc, dnt }: { gpc?: boolean; dnt?: string }) {
  Object.defineProperty(navigator, "globalPrivacyControl", { value: gpc, configurable: true });
  Object.defineProperty(navigator, "doNotTrack", { value: dnt ?? null, configurable: true });
}

beforeEach(() => {
  beacons.length = 0;
  localStorage.clear();
  setPrivacySignals({});
  vi.useFakeTimers();
});

afterEach(() => {
  vi.useRealTimers();
  vi.restoreAllMocks();
});

describe("track", () => {
  it("sends queued events as one text/plain beacon after a quiet spell", async () => {
    stubBeacon();
    const { track, setTelemetrySignedIn } = await freshTelemetry();
    setTelemetrySignedIn(true);
    track({ name: "view", surface: "/" });
    track({ name: "open", surface: "home:trending", position: 2 });
    expect(beacons).toHaveLength(0);

    vi.advanceTimersByTime(15_000);
    expect(beacons).toHaveLength(1);
    expect(beacons[0]?.url).toBe("http://localhost:8080/events");
    expect(beacons[0]?.type).toBe("text/plain");
    expect(await blobJson(beacons[0]?.body as Blob)).toEqual({
      events: [
        { name: "view", surface: "/" },
        { name: "open", surface: "home:trending", position: 2 },
      ],
      signedIn: true,
      referrer: "",
    });
  });

  it("flushes when the page is hidden", async () => {
    stubBeacon();
    const { track } = await freshTelemetry();
    track({ name: "view", surface: "/browse" });
    Object.defineProperty(document, "visibilityState", { value: "hidden", configurable: true });
    document.dispatchEvent(new Event("visibilitychange"));
    expect(beacons).toHaveLength(1);
    Object.defineProperty(document, "visibilityState", { value: "visible", configurable: true });
  });

  it("sends a full batch of 20 at once", async () => {
    stubBeacon();
    const { track } = await freshTelemetry();
    for (let i = 0; i < 20; i++) track({ name: "view", surface: "/" });
    expect(beacons).toHaveLength(1);
    expect(((await blobJson(beacons[0]?.body as Blob)) as { events: unknown[] }).events).toHaveLength(20);
  });

  it("falls back to a keepalive fetch when the beacon is refused", async () => {
    stubBeacon(false);
    const fetchMock = vi.spyOn(globalThis, "fetch").mockResolvedValue(new Response(null, { status: 204 }));
    const { track, flushEvents } = await freshTelemetry();
    track({ name: "search", surface: "browse", count: 0 });
    flushEvents();
    expect(fetchMock).toHaveBeenCalledWith(
      "http://localhost:8080/events",
      expect.objectContaining({ method: "POST", keepalive: true, credentials: "omit" }),
    );
  });

  it.each([
    ["https://news.ycombinator.com/item?id=1", "news.ycombinator.com"],
    ["http://localhost:3000/browse", ""],
    ["", ""],
  ])("reports a referrer of %s as %j", async (referrer, expected) => {
    stubBeacon();
    Object.defineProperty(document, "referrer", { value: referrer, configurable: true });
    const { track, flushEvents } = await freshTelemetry();
    track({ name: "view", surface: "/" });
    flushEvents();
    expect(await blobJson(beacons[0]?.body as Blob)).toMatchObject({ referrer: expected });
    Object.defineProperty(document, "referrer", { value: "", configurable: true });
  });

  it.each([
    ["Global Privacy Control", { gpc: true }],
    ["Do Not Track", { dnt: "1" }],
  ])("sends nothing when the browser sends %s", async (_label, signals) => {
    stubBeacon();
    setPrivacySignals(signals);
    const { track, flushEvents } = await freshTelemetry();
    track({ name: "view", surface: "/" });
    flushEvents();
    expect(beacons).toHaveLength(0);
  });

  it("sends each event once", async () => {
    stubBeacon();
    const { track, flushEvents } = await freshTelemetry();
    track({ name: "view", surface: "/" });
    flushEvents();
    flushEvents();
    expect(beacons).toHaveLength(1);
  });

  it("sends the referrer with the first beacon after a page load only", async () => {
    stubBeacon();
    Object.defineProperty(document, "referrer", { value: "https://reddit.com/r/movies", configurable: true });
    const { track, flushEvents } = await freshTelemetry();
    track({ name: "view", surface: "/" });
    flushEvents();
    track({ name: "view", surface: "/browse" });
    flushEvents();
    const bodies = await Promise.all(beacons.map((beacon) => blobJson(beacon.body as Blob)));
    expect(bodies.map((body) => (body as { referrer: string }).referrer)).toEqual(["reddit.com", ""]);
    Object.defineProperty(document, "referrer", { value: "", configurable: true });
  });

  it("keeps an opt-out for the page when the browser blocks storage", async () => {
    stubBeacon();
    vi.spyOn(Storage.prototype, "getItem").mockImplementation(() => {
      throw new DOMException("blocked", "SecurityError");
    });
    vi.spyOn(Storage.prototype, "setItem").mockImplementation(() => {
      throw new DOMException("blocked", "SecurityError");
    });
    const { track, flushEvents, setCountingOptOut, countingAllowed } = await freshTelemetry();
    expect(countingAllowed()).toBe(true);
    setCountingOptOut(true);
    track({ name: "view", surface: "/" });
    flushEvents();
    expect(beacons).toHaveLength(0);
    expect(countingAllowed()).toBe(false);
  });

  it("follows an opt-out or opt-in made in another tab", async () => {
    stubBeacon();
    const { track, flushEvents, setCountingOptOut, countingAllowed, OPT_OUT_KEY } = await freshTelemetry();
    track({ name: "view", surface: "/" });
    localStorage.setItem(OPT_OUT_KEY, "1");
    flushEvents();
    expect(beacons).toHaveLength(0);

    setCountingOptOut(true);
    localStorage.removeItem(OPT_OUT_KEY);
    expect(countingAllowed()).toBe(true);
  });

  it("sends nothing after opting out and drops what was queued", async () => {
    stubBeacon();
    const { track, flushEvents, setCountingOptOut, countingAllowed } = await freshTelemetry();
    track({ name: "view", surface: "/" });
    setCountingOptOut(true);
    track({ name: "view", surface: "/product" });
    flushEvents();
    expect(beacons).toHaveLength(0);
    expect(countingAllowed()).toBe(false);

    setCountingOptOut(false);
    expect(countingAllowed()).toBe(true);
  });

  it("lets a visitor opt back in once storage works again", async () => {
    stubBeacon();
    const setItem = vi.spyOn(Storage.prototype, "setItem").mockImplementation(() => {
      throw new DOMException("blocked", "SecurityError");
    });
    const { setCountingOptOut, countingAllowed } = await freshTelemetry();
    setCountingOptOut(true);
    expect(countingAllowed()).toBe(false);

    setItem.mockRestore();
    setCountingOptOut(false);
    expect(countingAllowed()).toBe(true);
  });

  it("drops events queued before an opt-out even if counting resumes before the flush", async () => {
    stubBeacon();
    const { track, flushEvents, setCountingOptOut } = await freshTelemetry();
    track({ name: "view", surface: "/" });
    setCountingOptOut(true);
    setCountingOptOut(false);
    flushEvents();
    expect(beacons).toHaveLength(0);
  });
});

describe("API writes", () => {
  it.each([
    ["omit X-No-Count when counting is allowed", () => undefined, null],
    ["send X-No-Count when the visitor opted out", () => localStorage.setItem("cinematch:no-count", "1"), "1"],
    ["send X-No-Count when the browser sends Global Privacy Control", () => setPrivacySignals({ gpc: true }), "1"],
  ])("likes and ratings %s", async (_label, arrange, expected) => {
    arrange();
    const fetchSpy = vi.spyOn(globalThis, "fetch").mockImplementation(async () => Response.json({ action: "added" }));
    vi.resetModules();
    const { submitRating, toggleInteraction } = await import("./api");

    await toggleInteraction("token", "movie", "like");
    await submitRating("token", "movie", 8);

    const sent = fetchSpy.mock.calls.map(([, init]) => new Headers(init?.headers));
    expect(sent.map((headers) => headers.get("X-No-Count"))).toEqual([expected, expected]);
    expect(sent.map((headers) => headers.get("Authorization"))).toEqual(["Bearer token", "Bearer token"]);
  });
});

describe("routeTemplate", () => {
  it.each([
    ["/movie/3F2B8C1E-9A4D-4E6F-8B7A-1C2D3E4F5A6B", "/movie/[id]"],
    ["/movie/3f2b8c1e-9a4d-4e6f-8b7a-1c2d3e4f5a6b/reviews", "/movie/[id]/reviews"],
    ["/how-it-works", "/how-it-works"],
    ["/", "/"],
    [`/${"a".repeat(60)}`, `/${"a".repeat(47)}`],
  ])("maps %s to %s", async (path, expected) => {
    const { routeTemplate } = await freshTelemetry();
    expect(routeTemplate(path)).toBe(expected);
  });
});
