"use client";

import { useSyncExternalStore } from "react";
import { OPT_OUT_KEY, countingAllowed, setCountingOptOut } from "@/lib/telemetry";

type CountingState = "counted" | "opted-out" | "browser-signal" | "unknown";

const listeners = new Set<() => void>();

function readState(): CountingState {
  const nav = navigator as Navigator & { globalPrivacyControl?: boolean };
  if (nav.globalPrivacyControl === true || nav.doNotTrack === "1") return "browser-signal";
  return countingAllowed() ? "counted" : "opted-out";
}

function subscribe(listener: () => void): () => void {
  listeners.add(listener);
  const onStorage = (event: StorageEvent) => {
    if (event.key === OPT_OUT_KEY) listener();
  };
  window.addEventListener("storage", onStorage);
  return () => {
    listeners.delete(listener);
    window.removeEventListener("storage", onStorage);
  };
}

/** Lets a visitor stop or resume counting in this browser. */
export function CountingToggle() {
  const state = useSyncExternalStore<CountingState>(subscribe, readState, () => "unknown");

  if (state === "unknown") return null;
  if (state === "browser-signal") {
    return (
      <p className="font-serif text-foreground">
        Your browser sends Global Privacy Control or Do Not Track, so it is not counted.
      </p>
    );
  }

  const counted = state === "counted";
  return (
    <div className="flex flex-wrap items-center gap-4">
      <p className="font-serif text-foreground">
        {counted ? "This browser is counted." : "This browser is not counted."}
      </p>
      <button
        type="button"
        onClick={() => {
          setCountingOptOut(counted);
          for (const listener of listeners) listener();
        }}
        className="eyebrow h-11 cursor-pointer border border-primary px-5 text-primary transition-colors hover:bg-primary hover:text-primary-foreground"
      >
        {counted ? "Stop counting me" : "Count me again"}
      </button>
    </div>
  );
}
