"use client";

import { useImperativeHandle, useRef, useState, type Ref } from "react";
import { loadTurnstile, turnstileSiteKey, type TurnstileApi } from "@/lib/turnstile";
import { cn } from "@/lib/utils";

export interface CaptchaHandle {
  /** A fresh single-use token, or undefined when no site key is set (local dev). */
  getToken(): Promise<string | undefined>;
}

/** Thrown when Turnstile cannot vouch for the browser; the message is shown to the visitor. */
export class CaptchaError extends Error {
  constructor() {
    super("Could not verify this browser. Please try again.");
    this.name = "CaptchaError";
  }
}

interface CaptchaChallengeProps {
  ref: Ref<CaptchaHandle>;
  /** Shown in Turnstile analytics to tell the sign-in flows apart. */
  action: "magic_link" | "guest";
  /** Applied while the widget is on screen; the slot is hidden otherwise. */
  className?: string;
}

/**
 * Renders a Turnstile widget only when a token is requested, so the script
 * never loads on pages where nobody signs in. Each token is used once and the
 * widget is removed after it answers.
 */
export function CaptchaChallenge({ ref, action, className }: CaptchaChallengeProps) {
  const container = useRef<HTMLDivElement>(null);
  const [verifying, setVerifying] = useState(false);
  const siteKey = turnstileSiteKey();

  useImperativeHandle(
    ref,
    () => ({
      async getToken() {
        if (!siteKey) return undefined;
        setVerifying(true);
        const widget: { api?: TurnstileApi; id?: string } = {};
        try {
          const api = await loadTurnstile();
          widget.api = api;
          return await new Promise<string>((resolve, reject) => {
            if (!container.current) return reject(new CaptchaError());
            widget.id = api.render(container.current, {
              sitekey: siteKey,
              action,
              theme: "light",
              size: "flexible",
              callback: resolve,
              "error-callback": () => reject(new CaptchaError()),
              "timeout-callback": () => reject(new CaptchaError()),
            });
          });
        } catch (err) {
          throw err instanceof CaptchaError ? err : new CaptchaError();
        } finally {
          if (widget.api && widget.id) widget.api.remove(widget.id);
          setVerifying(false);
        }
      },
    }),
    [siteKey, action],
  );

  if (!siteKey) return null;
  // The slot stays mounted so the widget has a container; it is only shown
  // while a check runs, since Turnstile cannot render into a hidden element.
  return (
    <div aria-live="polite" className={verifying ? cn("flex flex-col gap-2", className) : "hidden"}>
      {verifying && <p className="eyebrow text-muted-foreground">Checking this browser</p>}
      <div ref={container} />
    </div>
  );
}
