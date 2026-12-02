import { createClient, type SupabaseClient } from "@supabase/supabase-js";
import { SUPABASE_ANON_KEY, SUPABASE_CONFIGURED, SUPABASE_URL } from "./supabase-config";

let catalogClient: SupabaseClient | undefined;

/**
 * A session-free Supabase client for catalog reads on prerendered pages.
 * Reading cookies would render every request on demand, so this client never
 * touches them. One instance serves every page in a build worker.
 */
function publicCatalogClient(): SupabaseClient {
  catalogClient ??= createClient(SUPABASE_URL, SUPABASE_ANON_KEY, {
    auth: { persistSession: false, autoRefreshToken: false, detectSessionInUrl: false },
  });
  return catalogClient;
}

/**
 * Runs a catalog read for a static or ISR page. Without Supabase settings (CI)
 * the page builds from `fallback`. With them, a failed read throws: the build
 * fails, and an ISR revalidation keeps serving the last good page.
 */
export async function readCatalog<T>(read: (db: SupabaseClient) => Promise<T>, fallback: T): Promise<T> {
  if (!SUPABASE_CONFIGURED) return fallback;
  return read(publicCatalogClient());
}
