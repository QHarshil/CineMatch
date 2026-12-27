import type { ReactElement } from "react";
import { act, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { loadMotion } from "@/lib/motion-loader";
import { CountUp } from "./count-up";
import { SmoothScroll } from "./smooth-scroll";
import { SplitHeading } from "./split-heading";

function matchOnly(matching: string) {
  vi.stubGlobal("matchMedia", (query: string) => ({
    matches: query === matching,
    media: query,
    onchange: null,
    addEventListener: () => {},
    removeEventListener: () => {},
    addListener: () => {},
    removeListener: () => {},
    dispatchEvent: () => false,
  }));
}

const originalMatchMedia = window.matchMedia;

afterEach(() => {
  vi.stubGlobal("matchMedia", originalMatchMedia);
  vi.restoreAllMocks();
});

describe("SmoothScroll", () => {
  it("starts Lenis on GSAP's ticker once motion loads, syncs ScrollTrigger to it, and stops it on unmount", async () => {
    const motion = await loadMotion();
    const onLenis = vi.spyOn(motion.Lenis.prototype, "on");
    const update = vi.spyOn(motion.ScrollTrigger, "update");

    const { unmount } = render(<SmoothScroll>page</SmoothScroll>);
    expect(document.documentElement).not.toHaveClass("lenis");

    await act(() => loadMotion());
    expect(document.documentElement).toHaveClass("lenis");
    const [event, onScroll] = onLenis.mock.calls[0];
    expect(event).toBe("scroll");
    update.mockClear();
    (onScroll as () => void)();
    expect(update).toHaveBeenCalledOnce();

    const lenis = onLenis.mock.contexts[0] as InstanceType<typeof motion.Lenis>;
    const raf = vi.spyOn(lenis, "raf");
    motion.gsap.ticker.tick();
    expect(raf).toHaveBeenCalled();

    unmount();
    expect(document.documentElement).not.toHaveClass("lenis");
    raf.mockClear();
    motion.gsap.ticker.tick();
    expect(raf).not.toHaveBeenCalled();
  });

  it("never starts Lenis under reduced motion", async () => {
    matchOnly("(prefers-reduced-motion: reduce)");
    render(<SmoothScroll>page</SmoothScroll>);
    await act(() => loadMotion());
    expect(document.documentElement).not.toHaveClass("lenis");
  });
});

describe.each<{ component: string; ui: ReactElement; readied: () => boolean }>([
  {
    component: "CountUp",
    ui: <CountUp value={42} suffix="%" />,
    readied: () => screen.queryByText("0%") !== null,
  },
  {
    component: "SplitHeading",
    ui: <SplitHeading text="Every number comes from an eval" />,
    readied: () => screen.getByRole("heading").children.length > 0,
  },
])("$component", ({ ui, readied }) => {
  afterEach(() => {
    Reflect.deleteProperty(document, "fonts");
  });

  it.each([
    { does: "leaves it as is", where: "on screen", top: window.innerHeight - 1, expected: false },
    { does: "readies its entrance", where: "below the fold", top: window.innerHeight, expected: true },
  ])("$does when $where as motion loads", async ({ top, expected }) => {
    matchOnly("(prefers-reduced-motion: no-preference)");
    // jsdom has no font loading; SplitHeading waits on it before splitting.
    Object.defineProperty(document, "fonts", { configurable: true, value: { ready: Promise.resolve() } });
    vi.spyOn(HTMLElement.prototype, "getBoundingClientRect").mockReturnValue(new DOMRect(0, top, 100, 20));
    render(ui);
    expect(readied()).toBe(false);

    await act(() => loadMotion());
    await act(() => document.fonts.ready);
    expect(readied()).toBe(expected);
  });
});
