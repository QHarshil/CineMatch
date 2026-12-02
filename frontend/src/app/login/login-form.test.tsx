import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { TurnstileApi } from "@/lib/turnstile";
import { LoginForm } from "./login-form";

const signInWithMagicLink = vi.hoisted(() => vi.fn(async () => {}));

vi.mock("@/lib/auth-context", () => ({
  useAuth: () => ({
    user: null,
    session: null,
    loading: false,
    signInWithMagicLink,
  }),
}));

function requestLink() {
  fireEvent.change(screen.getByRole("textbox"), { target: { value: "viewer@example.com" } });
  fireEvent.click(screen.getByRole("button", { name: "Send magic link" }));
}

afterEach(() => {
  vi.unstubAllEnvs();
  delete window.turnstile;
  signInWithMagicLink.mockClear();
});

describe("LoginForm", () => {
  it("asks for an email to send the magic link to", () => {
    render(<LoginForm />);
    expect(screen.getByRole("textbox")).toHaveAttribute("type", "email");
  });

  it("sends the link without a CAPTCHA token when no site key is set", async () => {
    vi.stubEnv("NEXT_PUBLIC_TURNSTILE_SITE_KEY", "");
    render(<LoginForm />);
    requestLink();

    expect(await screen.findByText("Check your inbox")).toBeInTheDocument();
    expect(signInWithMagicLink).toHaveBeenCalledWith("viewer@example.com", {
      next: undefined,
      captchaToken: undefined,
    });
  });

  it("passes the Turnstile token to the magic-link request", async () => {
    vi.stubEnv("NEXT_PUBLIC_TURNSTILE_SITE_KEY", "1x00000000000000000000AA");
    window.turnstile = {
      render: vi.fn<TurnstileApi["render"]>((_container, options) => {
        queueMicrotask(() => options.callback("token-123"));
        return "widget-1";
      }),
      remove: vi.fn<TurnstileApi["remove"]>(),
    };
    render(<LoginForm />);
    requestLink();

    await waitFor(() =>
      expect(signInWithMagicLink).toHaveBeenCalledWith("viewer@example.com", {
        next: undefined,
        captchaToken: "token-123",
      }),
    );
  });
});
