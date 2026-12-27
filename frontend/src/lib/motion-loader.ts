"use client";

import { useEffect, useState } from "react";

export type Motion = typeof import("./motion");

let motionLoad: Promise<Motion> | undefined;

/**
 * Imports GSAP and Lenis after the load event, once the main thread is idle,
 * so the page's own scripts and images download first.
 */
export function loadMotion(): Promise<Motion> {
  motionLoad ??= new Promise<void>((resolve) => {
    const whenIdle = () => {
      if ("requestIdleCallback" in window) requestIdleCallback(() => resolve());
      else setTimeout(resolve, 1);
    };
    if (document.readyState === "complete") whenIdle();
    else window.addEventListener("load", whenIdle, { once: true });
  })
    .then(() => import("./motion"))
    .catch((error: unknown) => {
      // Offline, or a deploy replaced the chunk. The next call tries again.
      motionLoad = undefined;
      throw error;
    });
  return motionLoad;
}

/** The motion module once loaded, null until then and during SSR. */
export function useMotion(): Motion | null {
  const [motion, setMotion] = useState<Motion | null>(null);
  useEffect(() => {
    let live = true;
    loadMotion().then(
      (loaded) => {
        if (live) setMotion(loaded);
      },
      // The markup is already final, so the page reads the same without motion.
      () => {},
    );
    return () => {
      live = false;
    };
  }, []);
  return motion;
}
