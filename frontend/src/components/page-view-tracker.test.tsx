import { render } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { setTelemetrySignedIn, track } from "@/lib/telemetry";
import { PageViewTracker } from "./page-view-tracker";

vi.mock("@/lib/telemetry", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/lib/telemetry")>()),
  track: vi.fn(),
  setTelemetrySignedIn: vi.fn(),
}));

const pathname = vi.hoisted(() => ({ current: "/" }));
vi.mock("next/navigation", () => ({ usePathname: () => pathname.current }));

const auth = vi.hoisted(() => ({ user: null as { id: string } | null }));
vi.mock("@/lib/auth-context", () => ({ useAuth: () => auth }));

afterEach(() => {
  window.history.replaceState(null, "", "/");
  pathname.current = "/";
  auth.user = null;
});

describe("PageViewTracker", () => {
  it("counts a view per route, grouped by page type", () => {
    pathname.current = "/movie/3f2b8c1e-9a4d-4e6f-8b7a-1c2d3e4f5a6b";
    const { rerender } = render(<PageViewTracker />);
    expect(track).toHaveBeenCalledWith({ name: "view", surface: "/movie/[id]" });

    pathname.current = "/browse";
    rerender(<PageViewTracker />);
    expect(track).toHaveBeenLastCalledWith({ name: "view", surface: "/browse" });
    expect(track).toHaveBeenCalledTimes(2);
  });

  it("counts a finished magic-link sign-in once and removes the marker", () => {
    pathname.current = "/for-you";
    window.history.replaceState(null, "", "/for-you?tab=1#signed-in");
    render(<PageViewTracker />);

    expect(track).toHaveBeenCalledWith({ name: "signin_done", detail: "email" });
    expect(window.location.hash).toBe("");
    expect(window.location.search).toBe("?tab=1");
  });

  it("marks events as signed in once a user exists", () => {
    auth.user = { id: "user-1" };
    render(<PageViewTracker />);
    expect(setTelemetrySignedIn).toHaveBeenLastCalledWith(true);
  });
});
