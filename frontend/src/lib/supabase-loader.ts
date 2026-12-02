import type { SupabaseClient } from "@supabase/supabase-js";
import { SUPABASE_URL } from "./supabase-config";

let browserClient: Promise<SupabaseClient> | undefined;

/**
 * The browser Supabase client, downloaded on first use. Pages a signed-out
 * visitor reads never need it, and it is the largest chunk in the bundle.
 */
export function loadSupabaseBrowserClient(): Promise<SupabaseClient> {
  browserClient ??= import("./supabase-browser").then(({ createSupabaseBrowserClient }) =>
    createSupabaseBrowserClient(),
  );
  return browserClient;
}

// supabase-js stores the session under this key; @supabase/ssr writes it as
// one cookie or as numbered chunks (.0, .1, ...).
const SESSION_COOKIE = `sb-${new URL(SUPABASE_URL).hostname.split(".")[0]}-auth-token`;

/** True when the browser holds a Supabase session cookie, checked without loading the client. */
export function hasSessionCookie(): boolean {
  return document.cookie.split(";").some((cookie) => {
    const name = cookie.trim().split("=")[0];
    return name === SESSION_COOKIE || name.startsWith(`${SESSION_COOKIE}.`);
  });
}
