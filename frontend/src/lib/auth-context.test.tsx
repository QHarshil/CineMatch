import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { createSupabaseBrowserClient } from "@/lib/supabase-browser";
import { track } from "@/lib/telemetry";
import { AuthProvider, useAuth } from "./auth-context";

vi.mock("@/lib/telemetry", () => ({ track: vi.fn() }));

const auth = vi.hoisted(() => ({
  session: null as { user: { id: string } } | null,
  signInAnonymously: vi.fn<(credentials?: unknown) => Promise<{ error: null }>>(async () => ({ error: null })),
  signInWithOtp: vi.fn<(credentials: unknown) => Promise<{ error: null }>>(async () => ({ error: null })),
  signOut: vi.fn(async () => ({ error: null })),
}));

vi.mock("@/lib/supabase-browser", () => ({
  createSupabaseBrowserClient: vi.fn(() => ({
    auth: {
      ...auth,
      onAuthStateChange: (callback: (event: string, session: typeof auth.session) => void) => {
        queueMicrotask(() => callback("INITIAL_SESSION", auth.session));
        return { data: { subscription: { unsubscribe() {} } } };
      },
    },
  })),
}));

// Tests run without Supabase settings, so the client uses the placeholder project ref.
const SESSION_COOKIE = "sb-placeholder-auth-token";

function AuthProbe() {
  const { loading, user } = useAuth();
  return <p>{loading ? "loading" : (user?.id ?? "signed out")}</p>;
}

afterEach(() => {
  document.cookie = `${SESSION_COOKIE}=; max-age=0`;
});

describe("AuthProvider", () => {
  it("leaves the Supabase client unloaded for a visitor without a session", async () => {
    render(
      <AuthProvider>
        <AuthProbe />
      </AuthProvider>,
    );

    expect(await screen.findByText("signed out")).toBeInTheDocument();
    expect(createSupabaseBrowserClient).not.toHaveBeenCalled();
  });

  it("loads the client and restores the session when the cookie is present", async () => {
    auth.session = { user: { id: "user-1" } };
    document.cookie = `${SESSION_COOKIE}=base64-session`;
    render(
      <AuthProvider>
        <AuthProbe />
      </AuthProvider>,
    );

    expect(await screen.findByText("user-1")).toBeInTheDocument();
    expect(createSupabaseBrowserClient).toHaveBeenCalledTimes(1);
  });

  it("loads the client on demand, passes the CAPTCHA token to both sign-in calls and counts each", async () => {
    auth.session = null;
    function SignInButtons() {
      const { signInAsGuest, signInWithMagicLink } = useAuth();
      return (
        <>
          <button onClick={() => void signInAsGuest("guest-token")}>Try it as a guest</button>
          <button onClick={() => void signInWithMagicLink("viewer@example.com", { captchaToken: "link-token" })}>
            Send magic link
          </button>
        </>
      );
    }
    render(
      <AuthProvider>
        <SignInButtons />
      </AuthProvider>,
    );

    fireEvent.click(screen.getByRole("button", { name: "Try it as a guest" }));
    await waitFor(() =>
      expect(auth.signInAnonymously).toHaveBeenCalledWith({ options: { captchaToken: "guest-token" } }),
    );
    await waitFor(() => expect(track).toHaveBeenCalledWith({ name: "signin_done", detail: "guest" }));

    fireEvent.click(screen.getByRole("button", { name: "Send magic link" }));
    await waitFor(() =>
      expect(auth.signInWithOtp).toHaveBeenCalledWith({
        email: "viewer@example.com",
        options: { emailRedirectTo: "http://localhost:3000/auth/callback", captchaToken: "link-token" },
      }),
    );
    await waitFor(() => expect(track).toHaveBeenCalledWith({ name: "signin_start", detail: "email" }));
  });
});
