import { afterEach, describe, expect, it, vi } from "vitest";
import { SNAPSHOT } from "@/test/fixtures";
import { formatShare, shareOf, surfaceName, weekOverWeek } from "./product-metrics";

afterEach(() => {
  vi.unstubAllEnvs();
  vi.restoreAllMocks();
  vi.resetModules();
});

async function fetchWithApi(response: Response) {
  vi.stubEnv("NEXT_PUBLIC_API_URL", "https://edge.cinematch.test");
  vi.resetModules();
  const fetchMock = vi.spyOn(globalThis, "fetch").mockResolvedValue(response);
  const { fetchProductSnapshot } = await import("./product-metrics");
  return { result: fetchProductSnapshot(), fetchMock };
}

describe("fetchProductSnapshot", () => {
  it("returns null without a configured API, as in CI", async () => {
    const fetchMock = vi.spyOn(globalThis, "fetch");
    const { fetchProductSnapshot } = await import("./product-metrics");
    await expect(fetchProductSnapshot()).resolves.toBeNull();
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it("reads the Worker's /metrics", async () => {
    const { result, fetchMock } = await fetchWithApi(Response.json(SNAPSHOT));
    await expect(result).resolves.toEqual(SNAPSHOT);
    expect(fetchMock).toHaveBeenCalledWith("https://edge.cinematch.test/metrics");
  });

  it("returns null before the first snapshot exists", async () => {
    const { result } = await fetchWithApi(Response.json({ error: "no snapshot yet" }, { status: 503 }));
    await expect(result).resolves.toBeNull();
  });

  it("throws on other failures so ISR keeps the last good page", async () => {
    const { result } = await fetchWithApi(new Response("bad gateway", { status: 502 }));
    await expect(result).rejects.toThrow("502");
  });

  it("throws on a body that is not a snapshot", async () => {
    const { result } = await fetchWithApi(Response.json({ generatedAt: "now" }));
    await expect(result).rejects.toThrow("unexpected shape");
  });

  it("renders the collecting state when a production build cannot read the snapshot", async () => {
    vi.stubEnv("NEXT_PHASE", "phase-production-build");
    const { result } = await fetchWithApi(new Response("not found", { status: 404 }));
    await expect(result).resolves.toBeNull();
  });
});

describe("formatting", () => {
  it.each([
    [0.075, "8%"],
    [0.004, "0.4%"],
    [0, "0%"],
    [null, "None yet"],
  ])("formats share %s as %s", (share, expected) => {
    expect(formatShare(share)).toBe(expected);
  });

  it("returns no share of an empty total", () => {
    expect(shareOf(3, 0)).toBeNull();
    expect(shareOf(3, 12)).toBe(0.25);
  });

  it.each([
    [24, 16, 8, "+8 (+50%) vs the week before"],
    [10, 16, -6, "−6 (−38%) vs the week before"],
    [5, 0, 5, "+5 vs the week before"],
    [7, 7, 0, "±0 (±0%) vs the week before"],
  ])("compares %i with %i", (current, previous, delta, label) => {
    expect(weekOverWeek(current, previous)).toEqual({ delta, label });
  });

  it("names known surfaces and keeps unknown ones readable", () => {
    expect(surfaceName("title:similar")).toBe("Title page, similar titles");
    expect(surfaceName("tonight")).toBe("tonight");
    expect(surfaceName("")).toBe("Other");
  });
});
