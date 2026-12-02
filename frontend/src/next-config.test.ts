import { describe, expect, it } from "vitest";
import nextConfig from "../next.config";

describe("next.config", () => {
  it("redirects /search to Browse, which keeps the query string", async () => {
    const redirects = (await nextConfig.redirects?.()) ?? [];
    expect(redirects).toContainEqual({ source: "/search", destination: "/browse", permanent: false });
  });

  it("lets Turnstile load, frame, and call home under the CSP, with fonts self-hosted", async () => {
    const [{ headers }] = (await nextConfig.headers?.()) ?? [];
    const csp = headers.find((header) => header.key === "Content-Security-Policy")?.value ?? "";
    const directive = (name: string) => csp.split("; ").find((d) => d.startsWith(`${name} `)) ?? "";

    for (const name of ["script-src", "frame-src", "connect-src"]) {
      expect(directive(name)).toContain("https://challenges.cloudflare.com");
    }
    expect(csp).not.toContain("fonts.googleapis.com");
    expect(csp).not.toContain("fonts.gstatic.com");
  });
});
