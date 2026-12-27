import { createRef } from "react";
import { act, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { TurnstileApi, TurnstileRenderOptions } from "@/lib/turnstile";
import { CaptchaChallenge, CaptchaError, type CaptchaHandle } from "./captcha-challenge";

// Cloudflare's test key that always passes.
const TEST_SITE_KEY = "1x00000000000000000000AA";

const turnstileScript = () => document.querySelector<HTMLScriptElement>('script[src*="challenges.cloudflare.com"]');

function fakeTurnstile(answer: (options: TurnstileRenderOptions) => void) {
  return {
    render: vi.fn<TurnstileApi["render"]>((container, options) => {
      // Turnstile cannot run in a hidden element, so the slot must be shown first.
      if (container.closest(".hidden")) throw new Error("rendered into a hidden container");
      queueMicrotask(() => answer(options));
      return "widget-1";
    }),
    remove: vi.fn<TurnstileApi["remove"]>(),
  };
}

afterEach(() => {
  vi.unstubAllEnvs();
  delete window.turnstile;
});

describe("CaptchaChallenge", () => {
  it("skips the widget and the script when no site key is set", async () => {
    vi.stubEnv("NEXT_PUBLIC_TURNSTILE_SITE_KEY", "");
    const captcha = createRef<CaptchaHandle>();
    const { container } = render(<CaptchaChallenge ref={captcha} action="guest" />);

    expect(await captcha.current?.getToken()).toBeUndefined();
    expect(container).toBeEmptyDOMElement();
    expect(turnstileScript()).toBeNull();
  });

  it("loads Turnstile on demand and resolves with its token", async () => {
    vi.stubEnv("NEXT_PUBLIC_TURNSTILE_SITE_KEY", TEST_SITE_KEY);
    const captcha = createRef<CaptchaHandle>();
    render(<CaptchaChallenge ref={captcha} action="magic_link" />);
    expect(turnstileScript()).toBeNull();

    let token: Promise<string | undefined> | undefined;
    act(() => {
      token = captcha.current?.getToken();
    });
    expect(turnstileScript()?.src).toContain("render=explicit");
    expect(screen.getByText("Checking this browser")).toBeInTheDocument();

    const turnstile = fakeTurnstile((options) => options.callback("token-123"));
    window.turnstile = turnstile;
    await act(async () => {
      window.onTurnstileLoad?.();
      expect(await token).toBe("token-123");
    });

    expect(turnstile.render).toHaveBeenCalledWith(
      expect.any(HTMLElement),
      expect.objectContaining({ sitekey: TEST_SITE_KEY, action: "magic_link", theme: "dark" }),
    );
    expect(turnstile.remove).toHaveBeenCalledWith("widget-1");
    expect(screen.queryByText("Checking this browser")).not.toBeInTheDocument();
  });

  it("rejects with a visitor-facing error when the challenge fails", async () => {
    vi.stubEnv("NEXT_PUBLIC_TURNSTILE_SITE_KEY", TEST_SITE_KEY);
    window.turnstile = fakeTurnstile((options) => options["error-callback"]("600010"));
    const captcha = createRef<CaptchaHandle>();
    render(<CaptchaChallenge ref={captcha} action="guest" />);

    let failure: unknown;
    await act(async () => {
      failure = await captcha.current?.getToken().catch((err: unknown) => err);
    });
    expect(failure).toBeInstanceOf(CaptchaError);
    expect((failure as CaptchaError).code).toBe("600010");
    expect((failure as CaptchaError).message).toBe("Could not verify this browser. Please try again. (code 600010)");
    expect(window.turnstile.remove).toHaveBeenCalledWith("widget-1");
  });
});
