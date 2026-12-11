"use client";

import { usePathname } from "next/navigation";
import { useEffect } from "react";
import { useAuth } from "@/lib/auth-context";
import { SIGNED_IN_HASH, routeTemplate, setTelemetrySignedIn, track } from "@/lib/telemetry";

/** Counts a view per route change, and a completed sign-in when a magic link lands. */
export function PageViewTracker() {
  const pathname = usePathname();
  const { user } = useAuth();

  useEffect(() => {
    setTelemetrySignedIn(user !== null);
  }, [user]);

  useEffect(() => {
    track({ name: "view", surface: routeTemplate(pathname) });
    if (window.location.hash === SIGNED_IN_HASH) {
      track({ name: "signin_done", detail: "email" });
      window.history.replaceState(window.history.state, "", window.location.pathname + window.location.search);
    }
  }, [pathname]);

  return null;
}
