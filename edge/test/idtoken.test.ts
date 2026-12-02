import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";
import { BACKEND_URL, TOKEN_ENDPOINT, createServiceAccount, mockUpstream, type ServiceAccount } from "./upstream";

type IdTokenModule = typeof import("../src/idtoken");

const OTHER_AUDIENCE = "https://other-service.test";

let serviceAccount: ServiceAccount;
let idtoken: IdTokenModule;

beforeAll(async () => {
  serviceAccount = await createServiceAccount();
});

beforeEach(async () => {
  vi.resetModules();
  idtoken = await import("../src/idtoken");
});

afterEach(() => {
  vi.restoreAllMocks();
  vi.useRealTimers();
});

describe("fetchOriginIdToken", () => {
  it("exchanges an RS256 assertion signed by the service account", async () => {
    const upstream = mockUpstream();
    const fetchSpy = vi.mocked(globalThis.fetch);

    const token = await idtoken.fetchOriginIdToken(serviceAccount.json, BACKEND_URL);

    expect(token).toBe(upstream.issuedTokens[0]);
    const [input, init] = fetchSpy.mock.calls[0] ?? [];
    const request = new Request(input ?? "", init);
    expect(request.url).toBe(TOKEN_ENDPOINT);
    expect(request.method).toBe("POST");
    expect(request.headers.get("Content-Type")).toBe("application/x-www-form-urlencoded");
    const form = new URLSearchParams(new TextDecoder().decode(await request.arrayBuffer()));
    expect(form.get("grant_type")).toBe("urn:ietf:params:oauth:grant-type:jwt-bearer");

    const assertion = upstream.assertions[0];
    expect(assertion?.header).toEqual({ alg: "RS256", typ: "JWT", kid: "test-key-1" });
    const claims = assertion?.payload ?? {};
    expect(claims).toMatchObject({
      iss: serviceAccount.email,
      sub: serviceAccount.email,
      aud: TOKEN_ENDPOINT,
      target_audience: BACKEND_URL,
    });
    expect(Number(claims.exp) - Number(claims.iat)).toBe(3600);
    expect(Math.abs(Number(claims.iat) - Date.now() / 1000)).toBeLessThan(5);

    const verified = await crypto.subtle.verify(
      "RSASSA-PKCS1-v1_5",
      serviceAccount.publicKey,
      assertion?.signature ?? new Uint8Array(),
      new TextEncoder().encode(assertion?.signingInput),
    );
    expect(verified).toBe(true);
  });

  it("reuses the token until five minutes before it expires", async () => {
    vi.useFakeTimers({ toFake: ["Date"] });
    const start = new Date("2026-12-01T12:00:00Z").getTime();
    vi.setSystemTime(start);
    const upstream = mockUpstream({ tokenLifetimeSeconds: 3600 });

    const first = await idtoken.fetchOriginIdToken(serviceAccount.json, BACKEND_URL);
    vi.setSystemTime(start + 54 * 60_000 + 59_000);
    const reused = await idtoken.fetchOriginIdToken(serviceAccount.json, BACKEND_URL);
    expect(reused).toBe(first);
    expect(upstream.assertions).toHaveLength(1);

    vi.setSystemTime(start + 55 * 60_000 + 1_000);
    const refreshed = await idtoken.fetchOriginIdToken(serviceAccount.json, BACKEND_URL);
    expect(upstream.assertions).toHaveLength(2);
    expect(refreshed).toBe(upstream.issuedTokens[1]);
    expect(refreshed).not.toBe(first);
  });

  it("caches one token per audience and imports the key once", async () => {
    const importKey = vi.spyOn(crypto.subtle, "importKey");
    const upstream = mockUpstream();

    const backend = await idtoken.fetchOriginIdToken(serviceAccount.json, BACKEND_URL);
    const other = await idtoken.fetchOriginIdToken(serviceAccount.json, OTHER_AUDIENCE);
    await idtoken.fetchOriginIdToken(serviceAccount.json, BACKEND_URL);
    await idtoken.fetchOriginIdToken(serviceAccount.json, OTHER_AUDIENCE);

    expect(backend).not.toBe(other);
    expect(upstream.assertions.map((assertion) => assertion.payload.target_audience)).toEqual([
      BACKEND_URL,
      OTHER_AUDIENCE,
    ]);
    expect(importKey).toHaveBeenCalledTimes(1);
  });

  it("does not cache a failed exchange and keeps the response out of the error", async () => {
    let failures = 1;
    mockUpstream({
      token: () =>
        failures-- > 0 ? new Response('{"error":"invalid_grant","secret":"leak"}', { status: 400 }) : undefined,
    });

    const failure = await idtoken.fetchOriginIdToken(serviceAccount.json, BACKEND_URL).catch((error: unknown) => error);
    expect(failure).toBeInstanceOf(Error);
    expect((failure as Error).message).toBe("token endpoint returned 400");

    await expect(idtoken.fetchOriginIdToken(serviceAccount.json, BACKEND_URL)).resolves.toMatch(/^ey/);
  });

  it("rejects a malformed key without quoting it", async () => {
    mockUpstream();
    const failure = await idtoken
      .fetchOriginIdToken('{"private_key": "-----BEGIN PRIVATE KEY-----secret-material', BACKEND_URL)
      .catch((error: unknown) => error);
    expect((failure as Error).message).toBe("GCP_SA_KEY is not valid JSON");
    expect(vi.mocked(globalThis.fetch)).not.toHaveBeenCalled();
  });
});
