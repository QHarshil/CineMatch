/**
 * Setup shared by the assistant evals: the eval account and its taste
 * profile, the run quota, and the preference facets the assistant keeps for
 * the account.
 */

import type { PreferencePolarity, PreferenceStrength } from "../../frontend/src/lib/assistant-stream.ts";
import { requireEnv, selectRows, supabaseUrl } from "./env.ts";

export const API = (process.env.EVAL_API_URL ?? "http://localhost:8080").replace(/\/$/, "");
// POST /assistant allows 6 requests a minute per user, so runs start at least
// 10.5 s apart. Providers with tighter per-minute limits (Gemini's free tier
// allows 15 requests, and a run makes 2 to 3) need EVAL_SPACING_MS raised.
export const MIN_SPACING_MS = Math.max(10_500, Number(process.env.EVAL_SPACING_MS ?? 0));
const EVAL_EMAIL = process.env.EVAL_USER_EMAIL ?? "eval@cinematch.harshilc.com";
export const LIKED_TITLES = ["Arrival", "Interstellar", "The Martian"];

async function adminRequest<T>(path: string, init: RequestInit = {}): Promise<T> {
  const key = requireEnv("SUPABASE_SECRET_KEY");
  const res = await fetch(`${supabaseUrl()}/auth/v1/admin/${path}`, {
    ...init,
    headers: { apikey: key, Authorization: `Bearer ${key}`, "Content-Type": "application/json" },
  });
  if (!res.ok) throw new Error(`auth admin ${path}: HTTP ${res.status} ${await res.text()}`);
  return (await res.json()) as T;
}

/** Finds or creates the dedicated eval account. */
export async function ensureEvalUser(): Promise<string> {
  for (let page = 1; page <= 20; page++) {
    const { users } = await adminRequest<{ users: Array<{ id: string; email?: string }> }>(`users?page=${page}&per_page=100`);
    const match = users.find((u) => u.email === EVAL_EMAIL);
    if (match) return match.id;
    if (users.length < 100) break;
  }
  const created = await adminRequest<{ id: string }>("users", {
    method: "POST",
    body: JSON.stringify({ email: EVAL_EMAIL, email_confirm: true, user_metadata: { purpose: "assistant evals" } }),
  });
  return created.id;
}

/** Gives the eval user a small, fixed taste profile through the public API. */
export async function ensureLikes(token: string): Promise<void> {
  const auth = { Authorization: `Bearer ${token}`, "Content-Type": "application/json" };
  for (const title of LIKED_TITLES) {
    const res = await fetch(`${API}/search?q=${encodeURIComponent(title)}&limit=5`);
    const results = (await res.json()) as Array<{ id: string; title: string }>;
    const movie = results.find((m) => m.title === title);
    if (!movie) throw new Error(`"${title}" not found for the eval taste profile`);
    const state = (await (await fetch(`${API}/interactions?movie_id=${movie.id}`, { headers: auth })).json()) as { interactions: string[] };
    if (!state.interactions.includes("like")) {
      await fetch(`${API}/interactions`, { method: "POST", headers: auth, body: JSON.stringify({ movie_id: movie.id, type: "like" }) });
    }
  }
}

/**
 * Fails before any run when the eval user has fewer than `runs` runs left
 * today or no model. The usage endpoint reports the lower of the per-user and
 * per-IP caps, so either can be the one to raise.
 */
export async function ensureQuota(token: string, runs: number): Promise<void> {
  const usage = (await (await fetch(`${API}/assistant/usage`, { headers: { Authorization: `Bearer ${token}` } })).json()) as { remaining: number; model_available: boolean };
  if (usage.remaining < runs) {
    throw new Error(`eval user has ${usage.remaining} runs left today; raise ASSISTANT_USER_DAILY_RUNS and ASSISTANT_IP_DAILY_RUNS on the backend under test`);
  }
  if (!usage.model_available) throw new Error("the backend has no model configured or its budget is spent");
}

async function postForget(token: string, target: { id: string } | { scope: "all" }): Promise<Response> {
  return fetch(`${API}/assistant/preferences/forget`, {
    method: "POST",
    headers: { Authorization: `Bearer ${token}`, "Content-Type": "application/json" },
    body: JSON.stringify(target),
  });
}

/** Deletes every saved and session facet of the eval user. Returns how many went. */
export async function clearPreferences(token: string): Promise<number> {
  const res = await postForget(token, { scope: "all" });
  if (!res.ok) throw new Error(`forget all preferences: HTTP ${res.status} ${await res.text()}`);
  return ((await res.json()) as { deleted: number }).deleted;
}

/**
 * Deletes one facet by ID, as the preferences panel does. Returns false on a
 * 404, which means the facet was already gone (deleting a facet also deletes
 * the rows it replaced).
 */
export async function forgetPreference(token: string, id: string): Promise<boolean> {
  const res = await postForget(token, { id });
  if (res.status === 404) return false;
  if (!res.ok) throw new Error(`forget preference ${id}: HTTP ${res.status} ${await res.text()}`);
  return true;
}

/** A preference_facets row that applies now. */
export interface ActiveFacet {
  id: string;
  facet: string;
  /** Null for a title facet. */
  value: string | null;
  polarity: PreferencePolarity;
  strength: PreferenceStrength;
  /** As the API names it; the database stores a saved facet as "persistent". */
  scope: "saved" | "session";
  /** The chat a session facet belongs to; null for saved facets. */
  conversation_id: string | null;
}

/**
 * Reads the user's facets that are neither superseded nor expired, across
 * every conversation, with the secret key. Mirrors active_preference_facets
 * in migration 0017, which takes one conversation instead.
 */
export async function activeFacets(userId: string, now = new Date()): Promise<ActiveFacet[]> {
  const query = new URLSearchParams({
    select: "id,facet,value,polarity,strength,scope,conversation_id",
    user_id: `eq.${userId}`,
    superseded_by: "is.null",
    or: `(expires_at.is.null,expires_at.gt."${now.toISOString()}")`,
  });
  const rows = await selectRows<Omit<ActiveFacet, "scope"> & { scope: "persistent" | "session" }>("preference_facets", query.toString());
  return rows.map((row) => ({ ...row, scope: row.scope === "persistent" ? "saved" : "session" }));
}
