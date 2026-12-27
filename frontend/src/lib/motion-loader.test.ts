import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

const motionImported = vi.fn();

function setReadyState(state: DocumentReadyState) {
  Object.defineProperty(document, "readyState", { configurable: true, get: () => state });
}

describe("loadMotion", () => {
  beforeEach(() => {
    vi.resetModules();
    motionImported.mockReset();
    vi.doMock("./motion", () => {
      motionImported();
      return {};
    });
  });

  afterEach(() => {
    setReadyState("complete");
    vi.doUnmock("./motion");
    vi.unstubAllGlobals();
  });

  it("waits for the load event before importing the motion chunk", async () => {
    setReadyState("loading");
    const { loadMotion } = await import("./motion-loader");
    const loaded = loadMotion();
    await new Promise((resolve) => setTimeout(resolve, 20));
    expect(motionImported).not.toHaveBeenCalled();

    setReadyState("complete");
    window.dispatchEvent(new Event("load"));
    await loaded;
    expect(motionImported).toHaveBeenCalledOnce();
  });

  it("waits for an idle callback when the browser has one", async () => {
    let onIdle: (() => void) | undefined;
    vi.stubGlobal("requestIdleCallback", (callback: () => void) => {
      onIdle = callback;
      return 1;
    });
    const { loadMotion } = await import("./motion-loader");
    const loaded = loadMotion();
    await new Promise((resolve) => setTimeout(resolve, 20));
    expect(motionImported).not.toHaveBeenCalled();

    onIdle?.();
    await loaded;
    expect(motionImported).toHaveBeenCalledOnce();
  });

  it("skips the load wait once the page has loaded, and imports once", async () => {
    const { loadMotion } = await import("./motion-loader");
    const loaded = loadMotion();
    await vi.waitFor(() => expect(motionImported).toHaveBeenCalledOnce(), { timeout: 500 });
    expect(loadMotion()).toBe(loaded);
  });

  it("tries again on the next call after a failed import", async () => {
    motionImported.mockImplementationOnce(() => {
      throw new Error("chunk failed");
    });
    const { loadMotion } = await import("./motion-loader");
    await expect(loadMotion()).rejects.toThrow();
    await expect(loadMotion()).resolves.toBeDefined();
    expect(motionImported).toHaveBeenCalledTimes(2);
  });
});
