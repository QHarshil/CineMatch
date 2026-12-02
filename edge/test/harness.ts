import { createExecutionContext, waitOnExecutionContext } from "cloudflare:test";
import { env } from "cloudflare:workers";
import { vi } from "vitest";
import { BACKEND_URL, SITE_ORIGIN, type ServiceAccount } from "./upstream";

type EdgeWorker = (typeof import("../src/index"))["default"];

/** Imports the Worker fresh so module-scope caches start empty, as in a new isolate. */
export async function loadWorker(): Promise<EdgeWorker> {
  vi.resetModules();
  return (await import("../src/index")).default;
}

// A real Durable Object is invalidated when loadWorker reloads the module it
// is defined in, so only budget.test.ts uses one. Everything else gets a
// counter that always has budget left.
const unlimitedBudget = {
  getByName: () => ({ reserve: async () => true }),
} as unknown as Env["ORIGIN_BUDGET"];

export function testEnv(serviceAccount: ServiceAccount, overrides: Partial<Env> = {}): Env {
  return {
    ...env,
    BACKEND_URL,
    ALLOWED_ORIGINS: `${SITE_ORIGIN}, http://localhost:3000/`,
    GCP_SA_KEY: serviceAccount.json,
    ORIGIN_BUDGET: unlimitedBudget,
    ...overrides,
  };
}

export async function send(worker: EdgeWorker, environment: Env, request: Request): Promise<Response> {
  const ctx = createExecutionContext();
  const response = await worker.fetch(request as Request<unknown, IncomingRequestCfProperties>, environment, ctx);
  await waitOnExecutionContext(ctx);
  return response;
}

// Rate-limit counters persist for the whole file, so each test gets its own client IP.
const fileOctet = crypto.getRandomValues(new Uint8Array(1))[0] ?? 0;
let ipCounter = 0;
export function nextClientIp(): string {
  ipCounter += 1;
  return `10.${fileOctet}.${(ipCounter >> 8) & 255}.${ipCounter & 255}`;
}

interface ApiRequestInit extends RequestInit {
  host?: string;
}

export function apiRequest(path: string, init: ApiRequestInit = {}): Request {
  const headers = new Headers(init.headers);
  if (!headers.has("CF-Connecting-IP")) headers.set("CF-Connecting-IP", nextClientIp());
  return new Request(`https://${init.host ?? "api.cinematch.test"}${path}`, { ...init, headers });
}

/** A request body that fails the test if the Worker ever reads it. */
export function unreadableBody(): ReadableStream<Uint8Array> {
  return new ReadableStream({
    pull() {
      throw new Error("body was read");
    },
  });
}

/** A body delivered in separate chunks with no Content-Length, like a chunked upload. */
export function chunkedBody(chunkSizes: number[]): ReadableStream<Uint8Array> {
  let index = 0;
  return new ReadableStream({
    pull(controller) {
      const size = chunkSizes[index];
      if (size === undefined) {
        controller.close();
        return;
      }
      controller.enqueue(new Uint8Array(size).fill(97 + index));
      index += 1;
    },
  });
}

/** Waits out the last seconds of a rate-limit window so a burst of requests lands in one window. */
export async function startOfRateWindow(): Promise<void> {
  const intoWindow = Date.now() % 60_000;
  if (intoWindow > 45_000) await new Promise((resolve) => setTimeout(resolve, 60_000 - intoWindow + 50));
}
