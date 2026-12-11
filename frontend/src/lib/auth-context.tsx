"use client";

import { createContext, useContext, useEffect, useState, useCallback, type ReactNode } from "react";
import type { Session, User } from "@supabase/supabase-js";
import { hasSessionCookie, loadSupabaseBrowserClient } from "@/lib/supabase-loader";
import { track } from "@/lib/telemetry";

interface AuthState {
  session: Session | null;
  user: User | null;
  loading: boolean;
  /**
   * Sends a magic link; `next` is the relative path to land on after sign-in.
   * `captchaToken` is the Turnstile token Supabase Auth verifies.
   */
  signInWithMagicLink: (email: string, options?: { next?: string; captchaToken?: string }) => Promise<void>;
  /** Starts a guest session so visitors can try the assistant without an email. */
  signInAsGuest: (captchaToken?: string) => Promise<void>;
  signOut: () => Promise<void>;
}

const AuthContext = createContext<AuthState | undefined>(undefined);

export function AuthProvider({ children }: { children: ReactNode }) {
  const [session, setSession] = useState<Session | null>(null);
  const [loading, setLoading] = useState(true);
  // The Supabase client loads only for a visitor with a session cookie or one
  // who starts signing in, so signed-out pages do not download it.
  const [clientWanted, setClientWanted] = useState(false);

  useEffect(() => {
    if (clientWanted) return;
    // A sign-in in another tab sets the cookie; pick it up on return.
    const connectIfSignedIn = () => {
      if (hasSessionCookie()) setClientWanted(true);
      else setLoading(false);
    };
    connectIfSignedIn();
    window.addEventListener("focus", connectIfSignedIn);
    return () => window.removeEventListener("focus", connectIfSignedIn);
  }, [clientWanted]);

  useEffect(() => {
    if (!clientWanted) return;
    let cancelled = false;
    let unsubscribe: (() => void) | undefined;
    loadSupabaseBrowserClient()
      .then((supabase) => {
        if (cancelled) return;
        // The first event is INITIAL_SESSION, so this also restores the session.
        const { data } = supabase.auth.onAuthStateChange((_event, s) => {
          setSession(s);
          setLoading(false);
        });
        unsubscribe = () => data.subscription.unsubscribe();
      })
      .catch(() => setLoading(false));
    return () => {
      cancelled = true;
      unsubscribe?.();
    };
  }, [clientWanted]);

  const connect = useCallback(() => {
    setClientWanted(true);
    return loadSupabaseBrowserClient();
  }, []);

  const signInWithMagicLink = useCallback(
    async (email: string, { next, captchaToken }: { next?: string; captchaToken?: string } = {}) => {
      const supabase = await connect();
      const callback = new URL("/auth/callback", window.location.origin);
      if (next) callback.searchParams.set("next", next);
      const { error } = await supabase.auth.signInWithOtp({
        email,
        options: { emailRedirectTo: callback.toString(), captchaToken },
      });
      if (error) throw error;
      track({ name: "signin_start", detail: "email" });
    },
    [connect],
  );

  const signInAsGuest = useCallback(
    async (captchaToken?: string) => {
      const supabase = await connect();
      const { error } = await supabase.auth.signInAnonymously({ options: { captchaToken } });
      if (error) throw error;
      track({ name: "signin_done", detail: "guest" });
    },
    [connect],
  );

  const signOut = useCallback(async () => {
    const supabase = await connect();
    const { error } = await supabase.auth.signOut();
    if (error) throw error;
  }, [connect]);

  return (
    <AuthContext.Provider
      value={{
        session,
        user: session?.user ?? null,
        loading,
        signInWithMagicLink,
        signInAsGuest,
        signOut,
      }}
    >
      {children}
    </AuthContext.Provider>
  );
}

export function useAuth(): AuthState {
  const ctx = useContext(AuthContext);
  if (!ctx) throw new Error("useAuth must be used within AuthProvider");
  return ctx;
}
