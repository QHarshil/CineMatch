import { afterEach, describe, expect, it, vi } from "vitest";
import nextConfig from "../next.config";

async function contentSecurityPolicy(config: typeof nextConfig): Promise<string> {
  const [{ headers }] = (await config.headers?.()) ?? [];
  return headers.find((header) => header.key === "Content-Security-Policy")?.value ?? "";
}

async function cspDirective(config: typeof nextConfig, name: string): Promise<string> {
  const csp = await contentSecurityPolicy(config);
  return csp.split("; ").find((d) => d.startsWith(`${name} `)) ?? "";
}

afterEach(() => {
  vi.unstubAllEnvs();
});

describe("next.config", () => {
  it("redirects /search to Browse, which keeps the query string", async () => {
    const redirects = (await nextConfig.redirects?.()) ?? [];
    expect(redirects).toContainEqual({ source: "/search", destination: "/browse", permanent: false });
  });

  it("lets Turnstile load, frame, and call home under the CSP, with fonts self-hosted", async () => {
    for (const name of ["script-src", "frame-src", "connect-src"]) {
      expect(await cspDirective(nextConfig, name)).toContain("https://challenges.cloudflare.com");
    }
    const csp = await contentSecurityPolicy(nextConfig);
    expect(csp).not.toContain("fonts.googleapis.com");
    expect(csp).not.toContain("fonts.gstatic.com");
  });

  it("allows only this project's Supabase host in connect-src", async () => {
    vi.stubEnv("NEXT_PUBLIC_SUPABASE_URL", "https://abcdefghijklmnop.supabase.co/");
    vi.resetModules();
    const { default: config } = await import("../next.config");

    const sources = (await cspDirective(config, "connect-src")).split(" ");
    expect(sources).toContain("https://abcdefghijklmnop.supabase.co");
    expect(sources).toContain("wss://abcdefghijklmnop.supabase.co");
    expect(sources.filter((source) => source.includes("*"))).toEqual([]);
  });

  it("allows exactly the API origin from NEXT_PUBLIC_API_URL in connect-src", async () => {
    vi.stubEnv("NEXT_PUBLIC_API_URL", "https://api-proxy.example.workers.dev/v1/");
    vi.resetModules();
    const { default: config } = await import("../next.config");
    const { API_BASE } = await import("./lib/api");

    expect(API_BASE).toBe("https://api-proxy.example.workers.dev/v1");
    const connectSrc = await cspDirective(config, "connect-src");
    expect(connectSrc.split(" ")).toContain("https://api-proxy.example.workers.dev");
    expect(connectSrc).not.toContain("run.app");
  });
});
