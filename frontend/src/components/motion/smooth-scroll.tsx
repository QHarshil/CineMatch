"use client";

import { useEffect, type ReactNode } from "react";
import { useMotion } from "@/lib/motion-loader";
import { useReducedMotion } from "@/hooks/use-reduced-motion";

/**
 * Lenis smooth scrolling driven by GSAP's ticker, so ScrollTrigger reads the
 * same scroll position Lenis renders. Starts once the motion chunk loads, and
 * stays off under reduced motion. Nested scroll areas opt out with
 * data-lenis-prevent.
 */
export function SmoothScroll({ children }: { children: ReactNode }) {
  const reduced = useReducedMotion();
  const motion = useMotion();

  useEffect(() => {
    if (reduced || !motion) return;
    const { gsap, Lenis, ScrollTrigger } = motion;
    const lenis = new Lenis({ autoRaf: false, lerp: 0.12, allowNestedScroll: true });
    lenis.on("scroll", () => ScrollTrigger.update());
    const tick = (seconds: number) => lenis.raf(seconds * 1000);
    gsap.ticker.add(tick);
    gsap.ticker.lagSmoothing(0);
    return () => {
      gsap.ticker.remove(tick);
      lenis.destroy();
    };
  }, [reduced, motion]);

  return <>{children}</>;
}
