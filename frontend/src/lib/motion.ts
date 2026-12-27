"use client";

import { gsap } from "gsap";
import { ScrollTrigger } from "gsap/ScrollTrigger";
import { SplitText } from "gsap/SplitText";

// Register once for the whole app. GSAP and all its plugins are free to use
// since the Webflow acquisition.
gsap.registerPlugin(ScrollTrigger, SplitText);

/** Animations run only inside this media query. */
export const MOTION_OK = "(prefers-reduced-motion: no-preference)";

/** Editorial easing used across reveals. */
export const EASE_OUT = "power3.out";

/**
 * True when the element's top is above the bottom of the viewport. Motion
 * loads after the page, so the visitor may have seen the element already, and
 * hiding it to replay its entrance would look broken.
 */
export function onScreenOrAbove(el: Element): boolean {
  return el.getBoundingClientRect().top < window.innerHeight;
}

export { gsap, ScrollTrigger, SplitText };
export { default as Lenis } from "lenis";
