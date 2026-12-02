/** Environment and service helpers for the evals. Reads the repo-root .env. */

import { createHmac } from "node:crypto";
import { mkdirSync, writeFileSync } from "node:fs";

try {
  process.loadEnvFile(new URL("../../.env", import.meta.url));
} catch {
  // Variables may come from the shell instead.
}

export function requireEnv(name: string): string {
  const value = process.env[name];
  if (!value) throw new Error(`${name} is required (set it in .env or the shell)`);
  return value;
}

export const supabaseUrl = () => requireEnv("SUPABASE_URL").replace(/\/$/, "");

/** Calls a Postgres function through PostgREST with the service key. */
export async function callRpc<T>(fn: string, payload: Record<string, unknown>): Promise<T> {
  const key = requireEnv("SUPABASE_SECRET_KEY");
  const res = await fetch(`${supabaseUrl()}/rest/v1/rpc/${fn}`, {
    method: "POST",
    headers: { apikey: key, Authorization: `Bearer ${key}`, "Content-Type": "application/json" },
    body: JSON.stringify(payload),
  });
  if (!res.ok) throw new Error(`${fn}: HTTP ${res.status} ${await res.text()}`);
  return (await res.json()) as T;
}

/** Reads every matching row through PostgREST, paging past its 1,000-row cap. */
export async function selectRows<T>(table: string, query: string): Promise<T[]> {
  const key = requireEnv("SUPABASE_SECRET_KEY");
  const pageSize = 1000;
  const rows: T[] = [];
  for (let offset = 0; ; offset += pageSize) {
    const res = await fetch(`${supabaseUrl()}/rest/v1/${table}?${query}&order=id&limit=${pageSize}&offset=${offset}`, {
      headers: { apikey: key, Authorization: `Bearer ${key}` },
    });
    if (!res.ok) throw new Error(`${table}: HTTP ${res.status} ${await res.text()}`);
    const page = (await res.json()) as T[];
    rows.push(...page);
    if (page.length < pageSize) return rows;
  }
}

const GEMINI_BASE_URL = "https://generativelanguage.googleapis.com/v1beta";
/** The size of movies.embedding, vector(1536). */
export const EMBEDDING_DIMENSIONS = 1536;

/**
 * Scales a vector to unit length. gemini-embedding-001 normalizes only its
 * full 3072-dim output, and the backend and seeder normalize the same way.
 */
export function normalizeVector(values: number[]): number[] {
  const norm = Math.sqrt(values.reduce((sum, x) => sum + x * x, 0));
  if (!Number.isFinite(norm) || norm === 0) throw new Error(`embedding norm is ${norm}`);
  return values.map((x) => x / norm);
}

/**
 * Embeds a search query the way the backend does: EMBED_MODEL (default
 * gemini-embedding-001) with RETRIEVAL_QUERY, 1536 dimensions, normalized.
 * The catalog was embedded with the same model as RETRIEVAL_DOCUMENT.
 */
export async function embed(text: string, fetchFn: typeof fetch = fetch): Promise<number[]> {
  const key = requireEnv("GEMINI_API_KEY");
  const model = (process.env.EMBED_MODEL || "gemini-embedding-001").replace(/^models\//, "");
  const res = await fetchFn(`${GEMINI_BASE_URL}/models/${encodeURIComponent(model)}:embedContent`, {
    method: "POST",
    // A header keeps the key out of the URL, which fetch errors can include.
    headers: { "x-goog-api-key": key, "Content-Type": "application/json" },
    body: JSON.stringify({
      content: { parts: [{ text }] },
      taskType: "RETRIEVAL_QUERY",
      outputDimensionality: EMBEDDING_DIMENSIONS,
    }),
  });
  if (!res.ok) {
    const detail = (await res.text()).replaceAll(key, "[redacted]").slice(0, 300);
    throw new Error(`embeddings: HTTP ${res.status} ${detail}`);
  }
  const body = (await res.json()) as { embedding?: { values?: number[] } };
  const values = body.embedding?.values ?? [];
  if (values.length !== EMBEDDING_DIMENSIONS) {
    throw new Error(`embeddings: expected ${EMBEDDING_DIMENSIONS} dimensions, got ${values.length}`);
  }
  return normalizeVector(values);
}

/**
 * Signs a short-lived HS256 Supabase-style JWT for the eval user. The backend
 * accepts HS256 tokens signed with JWT_SECRET, so this only works against a
 * backend that shares the local secret.
 */
export function mintToken(userId: string, ttlSeconds = 3600): string {
  const encode = (value: object) => Buffer.from(JSON.stringify(value)).toString("base64url");
  const now = Math.floor(Date.now() / 1000);
  const header = encode({ alg: "HS256", typ: "JWT" });
  const claims = encode({ sub: userId, role: "authenticated", aud: "authenticated", iat: now, exp: now + ttlSeconds });
  const signature = createHmac("sha256", requireEnv("JWT_SECRET")).update(`${header}.${claims}`).digest("base64url");
  return `${header}.${claims}.${signature}`;
}

/** Writes a JSON report to eval/ai/results/ and returns its path. */
export function writeReport(name: string, report: unknown): string {
  const dir = new URL("./results/", import.meta.url);
  mkdirSync(dir, { recursive: true });
  const stamp = new Date().toISOString().replace(/[:.]/g, "-");
  const file = new URL(`${name}-${stamp}.json`, dir);
  writeFileSync(file, `${JSON.stringify(report, null, 2)}\n`);
  return file.pathname;
}
