"use client";

import { useEffect, useRef } from "react";
import { useMotion } from "@/lib/motion-loader";

interface CountUpProps {
  value: number;
  decimals?: number;
  prefix?: string;
  suffix?: string;
  className?: string;
}

function formatCount(n: number, decimals: number, prefix: string, suffix: string): string {
  return `${prefix}${n.toFixed(decimals)}${suffix}`;
}

/**
 * Counts from zero to a measured value when it scrolls into view. The final
 * value is in the markup, so screen readers and no-JS visitors read it as is.
 */
export function CountUp({ value, decimals = 0, prefix = "", suffix = "", className }: CountUpProps) {
  const ref = useRef<HTMLSpanElement>(null);
  const motion = useMotion();

  useEffect(() => {
    const el = ref.current;
    if (!el || !motion || motion.onScreenOrAbove(el)) return;
    const { EASE_OUT, MOTION_OK, gsap } = motion;
    const format = (n: number) => formatCount(n, decimals, prefix, suffix);
    const mm = gsap.matchMedia();
    mm.add(MOTION_OK, () => {
      const counter = { n: 0 };
      el.textContent = format(0);
      gsap.to(counter, {
        n: value,
        duration: 1.6,
        ease: EASE_OUT,
        scrollTrigger: { trigger: el, start: "top 90%", once: true },
        onUpdate: () => {
          el.textContent = format(counter.n);
        },
      });
      return () => {
        el.textContent = format(value);
      };
    });
    return () => mm.revert();
  }, [motion, value, decimals, prefix, suffix]);

  return (
    <span ref={ref} className={className}>
      {formatCount(value, decimals, prefix, suffix)}
    </span>
  );
}
