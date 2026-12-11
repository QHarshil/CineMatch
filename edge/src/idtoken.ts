const TOKEN_ENDPOINT = "https://oauth2.googleapis.com/token";
const JWT_BEARER_GRANT = "urn:ietf:params:oauth:grant-type:jwt-bearer";
const ASSERTION_LIFETIME_SECONDS = 3600;
// Google ID tokens last about an hour. Refreshing early keeps a token from
// expiring between the edge check and Cloud Run's check.
const REFRESH_MARGIN_MS = 5 * 60 * 1000;

interface ServiceAccountKey {
  client_email: string;
  private_key: string;
  private_key_id?: string;
}

interface SigningIdentity {
  email: string;
  keyId: string | undefined;
  key: CryptoKey;
}

interface CachedIdToken {
  token: string;
  refreshAt: number;
}

// Module scope lasts for the isolate. Only resolved values are cached: a
// pending promise tied to one request's I/O is cancelled with that request
// and would strand any other request awaiting it.
let signingIdentity: { rawKey: string; identity: SigningIdentity } | undefined;
const idTokens = new Map<string, CachedIdToken>();

/**
 * Returns a Google-signed ID token for the service account in GCP_SA_KEY,
 * with the given Cloud Run URL as its audience.
 */
export async function fetchOriginIdToken(rawKey: string, audience: string): Promise<string> {
  const cached = idTokens.get(audience);
  if (cached && Date.now() < cached.refreshAt) return cached.token;

  const identity = await loadSigningIdentity(rawKey);
  const assertion = await signTokenRequest(identity, audience);
  const response = await fetch(TOKEN_ENDPOINT, {
    method: "POST",
    headers: { "Content-Type": "application/x-www-form-urlencoded" },
    body: new URLSearchParams({ grant_type: JWT_BEARER_GRANT, assertion }).toString(),
  });
  if (!response.ok) {
    await response.body?.cancel();
    throw new Error(`token endpoint returned ${response.status}`);
  }
  const { id_token: token } = await response.json<{ id_token?: unknown }>();
  if (typeof token !== "string" || token === "") {
    throw new Error("token endpoint returned no id_token");
  }

  const expiresAt = idTokenExpiry(token);
  if (expiresAt !== null) {
    idTokens.set(audience, { token, refreshAt: expiresAt - REFRESH_MARGIN_MS });
  }
  return token;
}

async function loadSigningIdentity(rawKey: string): Promise<SigningIdentity> {
  if (signingIdentity?.rawKey === rawKey) return signingIdentity.identity;

  let serviceAccount: Partial<ServiceAccountKey>;
  try {
    serviceAccount = JSON.parse(rawKey) as Partial<ServiceAccountKey>;
  } catch {
    // SyntaxError messages quote the input, which would put key material in logs.
    throw new Error("GCP_SA_KEY is not valid JSON");
  }
  if (typeof serviceAccount.client_email !== "string" || typeof serviceAccount.private_key !== "string") {
    throw new Error("GCP_SA_KEY is missing client_email or private_key");
  }
  const pemBody = serviceAccount.private_key.replace(/-----(BEGIN|END) PRIVATE KEY-----/g, "").replace(/\s+/g, "");
  const key = await crypto.subtle.importKey(
    "pkcs8",
    base64ToBytes(pemBody),
    { name: "RSASSA-PKCS1-v1_5", hash: "SHA-256" },
    false,
    ["sign"],
  );
  const identity = { email: serviceAccount.client_email, keyId: serviceAccount.private_key_id, key };
  signingIdentity = { rawKey, identity };
  return identity;
}

async function signTokenRequest(identity: SigningIdentity, audience: string): Promise<string> {
  const issuedAt = Math.floor(Date.now() / 1000);
  const header = { alg: "RS256", typ: "JWT", ...(identity.keyId ? { kid: identity.keyId } : {}) };
  const claims = {
    iss: identity.email,
    sub: identity.email,
    aud: TOKEN_ENDPOINT,
    target_audience: audience,
    iat: issuedAt,
    exp: issuedAt + ASSERTION_LIFETIME_SECONDS,
  };
  const signingInput = `${base64UrlEncode(JSON.stringify(header))}.${base64UrlEncode(JSON.stringify(claims))}`;
  const signature = await crypto.subtle.sign("RSASSA-PKCS1-v1_5", identity.key, new TextEncoder().encode(signingInput));
  return `${signingInput}.${base64UrlEncode(new Uint8Array(signature))}`;
}

/** Reads exp from the token payload. The edge only needs it for cache timing; Cloud Run verifies the signature. */
function idTokenExpiry(token: string): number | null {
  const exp = unverifiedClaims(token)?.exp;
  return typeof exp === "number" ? exp * 1000 : null;
}

/** A JWT's payload, without checking the signature. Use it only where another service verifies the token. */
export function unverifiedClaims(token: string): Record<string, unknown> | null {
  const payload = token.split(".")[1];
  if (!payload) return null;
  try {
    const claims: unknown = JSON.parse(new TextDecoder().decode(base64ToBytes(payload)));
    return typeof claims === "object" && claims !== null ? (claims as Record<string, unknown>) : null;
  } catch {
    return null;
  }
}

function base64UrlEncode(input: string | Uint8Array): string {
  const bytes = typeof input === "string" ? new TextEncoder().encode(input) : input;
  let binary = "";
  for (const byte of bytes) binary += String.fromCharCode(byte);
  return btoa(binary).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
}

/** Decodes standard or URL-safe base64, padded or not. */
function base64ToBytes(encoded: string): Uint8Array<ArrayBuffer> {
  const standard = encoded.replace(/-/g, "+").replace(/_/g, "/");
  const binary = atob(standard.padEnd(Math.ceil(standard.length / 4) * 4, "="));
  return Uint8Array.from(binary, (char) => char.charCodeAt(0));
}
