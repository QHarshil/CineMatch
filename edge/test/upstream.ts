import { vi } from "vitest";

export const BACKEND_URL = "https://backend.test";
export const LAB_URL = "https://lab.test";
export const SITE_ORIGIN = "https://cinematch.test";
export const TOKEN_ENDPOINT = "https://oauth2.googleapis.com/token";
export const MOVIE_ID = "3f2b8c1e-9a4d-4e6f-8b7a-1c2d3e4f5a6b";

export interface ServiceAccount {
  json: string;
  email: string;
  publicKey: CryptoKey;
}

export interface DecodedJwt {
  header: Record<string, unknown>;
  payload: Record<string, unknown>;
  signingInput: string;
  signature: Uint8Array<ArrayBuffer>;
}

export interface ForwardedRequest {
  url: string;
  method: string;
  headers: Headers;
  body: Uint8Array;
}

/** Generates a throwaway RSA key shaped like a Google service-account JSON key. */
export async function createServiceAccount(): Promise<ServiceAccount> {
  const pair = (await crypto.subtle.generateKey(
    { name: "RSASSA-PKCS1-v1_5", modulusLength: 2048, publicExponent: new Uint8Array([1, 0, 1]), hash: "SHA-256" },
    true,
    ["sign", "verify"],
  )) as CryptoKeyPair;
  const pkcs8 = new Uint8Array((await crypto.subtle.exportKey("pkcs8", pair.privateKey)) as ArrayBuffer);
  const lines = btoa(String.fromCharCode(...pkcs8)).match(/.{1,64}/g) ?? [];
  const privateKey = `-----BEGIN PRIVATE KEY-----\n${lines.join("\n")}\n-----END PRIVATE KEY-----\n`;
  const email = "edge-proxy@cinematch-test.iam.gserviceaccount.com";
  const json = JSON.stringify({
    type: "service_account",
    client_email: email,
    private_key: privateKey,
    private_key_id: "test-key-1",
  });
  return { json, email, publicKey: pair.publicKey };
}

function base64Url(text: string): string {
  return btoa(text).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
}

function fromBase64Url(encoded: string): Uint8Array<ArrayBuffer> {
  const standard = encoded.replace(/-/g, "+").replace(/_/g, "/");
  const binary = atob(standard.padEnd(Math.ceil(standard.length / 4) * 4, "="));
  return Uint8Array.from(binary, (char) => char.charCodeAt(0));
}

export function decodeJwt(token: string): DecodedJwt {
  const [header = "", payload = "", signature = ""] = token.split(".");
  const decodeJson = (part: string) =>
    JSON.parse(new TextDecoder().decode(fromBase64Url(part))) as Record<string, unknown>;
  return {
    header: decodeJson(header),
    payload: decodeJson(payload),
    signingInput: `${header}.${payload}`,
    signature: fromBase64Url(signature),
  };
}

/** A Google-style ID token. Only the payload matters to the edge. */
export function fakeIdToken(audience: string, expiresAtSeconds: number, serial: number): string {
  const header = base64Url(JSON.stringify({ alg: "RS256", typ: "JWT" }));
  const payload = base64Url(JSON.stringify({ aud: audience, exp: expiresAtSeconds, serial }));
  return `${header}.${payload}.c2lnbmF0dXJl`;
}

export interface UpstreamMock {
  /** Decoded assertions the Worker sent to the token endpoint, in order. */
  assertions: DecodedJwt[];
  /** ID tokens the mock token endpoint issued, in order. */
  issuedTokens: string[];
  /** Requests that reached an origin, with their bodies read. */
  forwarded: ForwardedRequest[];
}

interface UpstreamOptions {
  origin?: (request: Request) => Response | Promise<Response>;
  token?: (request: Request) => Response | Promise<Response> | undefined;
  tokenLifetimeSeconds?: number;
}

/** Replaces global fetch with a Google token endpoint and a Cloud Run origin. */
export function mockUpstream(options: UpstreamOptions = {}): UpstreamMock {
  const mock: UpstreamMock = { assertions: [], issuedTokens: [], forwarded: [] };
  vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
    const request = new Request(input, init);
    if (request.url === TOKEN_ENDPOINT) {
      const form = new URLSearchParams(await request.clone().text());
      const assertion = decodeJwt(form.get("assertion") ?? "");
      mock.assertions.push(assertion);
      const override = await options.token?.(request);
      if (override) return override;
      const expiresAt = Math.floor(Date.now() / 1000) + (options.tokenLifetimeSeconds ?? 3600);
      const token = fakeIdToken(String(assertion.payload.target_audience), expiresAt, mock.issuedTokens.length + 1);
      mock.issuedTokens.push(token);
      return Response.json({ id_token: token });
    }
    mock.forwarded.push({
      url: request.url,
      method: request.method,
      headers: new Headers(request.headers),
      body: new Uint8Array(await request.clone().arrayBuffer()),
    });
    return options.origin ? options.origin(request) : Response.json({ ok: true });
  });
  return mock;
}
