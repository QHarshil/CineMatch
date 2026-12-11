import { afterEach, beforeAll, describe, expect, it, vi } from "vitest";
import { apiRequest, loadWorker, send, testEnv } from "./harness";
import { SITE_ORIGIN, createServiceAccount, mockUpstream, type ServiceAccount } from "./upstream";
import { ASSISTANT_RESTRICTED_MESSAGE, KEYWORD_ONLY_HEADER, geminiRestricted } from "../src/region";

let serviceAccount: ServiceAccount;

beforeAll(async () => {
  serviceAccount = await createServiceAccount();
});

afterEach(() => {
  vi.restoreAllMocks();
});

function fromCountry(country: string | undefined, path: string, init: RequestInit & { host?: string } = {}): Request {
  const request = apiRequest(path, { ...init, headers: { Origin: SITE_ORIGIN, ...init.headers } });
  return country === undefined ? request : new Request(request, { cf: { country } });
}

let queryCounter = 0;
const uniqueDiscover = () => `/discover?q=slow+burn+${++queryCounter}`;

describe("geminiRestricted", () => {
  it.each(["DE", "fr", "IE", "NO", "IS", "LI", "CH", "GB", "RE", "AX"])("restricts %s", (country) => {
    expect(geminiRestricted(country)).toBe(true);
  });

  it.each(["JE", "GI", "T1", "XX"])(
    "restricts %s, which Cloudflare reports apart from the UK or as unplaceable",
    (country) => {
      expect(geminiRestricted(country)).toBe(true);
    },
  );

  it.each(["US", "CA", "IN", "KR", "TR", "UA", "", undefined, 49])("allows %s", (country) => {
    expect(geminiRestricted(country)).toBe(false);
  });
});

describe("region gate", () => {
  it("answers the assistant from a restricted country with 451 and never reaches the origin", async () => {
    const upstream = mockUpstream();
    const worker = await loadWorker();
    const response = await send(
      worker,
      testEnv(serviceAccount),
      fromCountry("DE", "/assistant", { method: "POST", body: "{}", headers: { "Content-Type": "application/json" } }),
    );
    expect(response.status).toBe(451);
    expect(await response.json()).toEqual({ error: ASSISTANT_RESTRICTED_MESSAGE });
    expect(response.headers.get("Access-Control-Allow-Origin")).toBe(SITE_ORIGIN);
    expect(upstream.forwarded).toHaveLength(0);
  });

  it.each(["US", undefined])("forwards the assistant from %s", async (country) => {
    const upstream = mockUpstream();
    const worker = await loadWorker();
    const response = await send(
      worker,
      testEnv(serviceAccount),
      fromCountry(country, "/assistant", {
        method: "POST",
        body: "{}",
        headers: { "Content-Type": "application/json" },
      }),
    );
    expect(response.status).toBe(200);
    expect(upstream.forwarded).toHaveLength(1);
  });

  it("marks discover from a restricted country keyword-only", async () => {
    const upstream = mockUpstream();
    const worker = await loadWorker();
    await send(worker, testEnv(serviceAccount), fromCountry("GB", uniqueDiscover()));
    expect(upstream.forwarded[0]?.headers.get(KEYWORD_ONLY_HEADER)).toBe("1");
  });

  it("drops a client's keyword-only header elsewhere", async () => {
    const upstream = mockUpstream();
    const worker = await loadWorker();
    await send(
      worker,
      testEnv(serviceAccount),
      fromCountry("US", uniqueDiscover(), { headers: { [KEYWORD_ONLY_HEADER]: "1" } }),
    );
    await send(
      worker,
      testEnv(serviceAccount),
      fromCountry("US", "/recommend", { headers: { [KEYWORD_ONLY_HEADER]: "1", Authorization: "Bearer user" } }),
    );
    expect(upstream.forwarded).toHaveLength(2);
    for (const forwarded of upstream.forwarded) expect(forwarded.headers.has(KEYWORD_ONLY_HEADER)).toBe(false);
  });

  it("keeps keyword-only and full results in separate cache entries", async () => {
    let call = 0;
    const upstream = mockUpstream({
      origin: () =>
        Response.json({ call: ++call }, { headers: { "Cache-Control": "public, max-age=60, s-maxage=300" } }),
    });
    const worker = await loadWorker();
    const path = uniqueDiscover();
    const env = testEnv(serviceAccount);

    const restricted = await send(worker, env, fromCountry("DE", path));
    const open = await send(worker, env, fromCountry("US", path));
    const restrictedAgain = await send(worker, env, fromCountry("FR", path));
    const openAgain = await send(worker, env, fromCountry("CA", path));

    expect(await restricted.json()).toEqual({ call: 1 });
    expect(await open.json()).toEqual({ call: 2 });
    expect(await restrictedAgain.json()).toEqual({ call: 1 });
    expect(await openAgain.json()).toEqual({ call: 2 });
    expect(restrictedAgain.headers.get("x-edge-cache")).toBe("HIT");
    expect(upstream.forwarded.map((r) => r.headers.get(KEYWORD_ONLY_HEADER))).toEqual(["1", null]);
  });

  it("marks a signed-in discover from a restricted country keyword-only", async () => {
    const upstream = mockUpstream();
    const worker = await loadWorker();
    await send(
      worker,
      testEnv(serviceAccount),
      fromCountry("DE", uniqueDiscover(), { headers: { Authorization: "Bearer user" } }),
    );
    expect(upstream.forwarded[0]?.headers.get(KEYWORD_ONLY_HEADER)).toBe("1");
  });

  it.each([
    ["GET", "/assistant/usage"],
    ["POST", "/assistant/preferences/forget"],
    ["POST", "/assistant/preferences/keep"],
  ])("still serves %s %s to a restricted country", async (method, path) => {
    const upstream = mockUpstream();
    const worker = await loadWorker();
    const init: RequestInit = { method, headers: { Authorization: "Bearer user" } };
    if (method === "POST") init.body = "{}";
    const response = await send(worker, testEnv(serviceAccount), fromCountry("FR", path, init));
    expect(response.status).toBe(200);
    expect(upstream.forwarded).toHaveLength(1);
  });

  it("leaves other routes alone for a restricted country", async () => {
    const upstream = mockUpstream();
    const worker = await loadWorker();
    const response = await send(worker, testEnv(serviceAccount), fromCountry("DE", "/search?q=dune"));
    expect(response.status).toBe(200);
    expect(upstream.forwarded[0]?.headers.has(KEYWORD_ONLY_HEADER)).toBe(false);
  });
});
