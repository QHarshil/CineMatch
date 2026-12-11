import { describe, expect, it, vi } from "vitest";
import { GET } from "./route";

const exchange = vi.hoisted(() => ({ error: null as Error | null }));
vi.mock("@/lib/supabase-server", () => ({
  createSupabaseServerClient: async () => ({
    auth: { exchangeCodeForSession: async () => ({ error: exchange.error }) },
  }),
}));

async function land(query: string): Promise<string | null> {
  const response = await GET(new Request(`https://cinematch.test/auth/callback${query}`));
  return response.headers.get("location");
}

describe("GET /auth/callback", () => {
  it.each([
    ["?code=abc", "https://cinematch.test/for-you#signed-in"],
    ["?code=abc&next=/movie/1", "https://cinematch.test/movie/1#signed-in"],
    ["?code=abc&next=//evil.test", "https://cinematch.test/for-you#signed-in"],
  ])("signs in from %s and marks the landing page", async (query, location) => {
    exchange.error = null;
    expect(await land(query)).toBe(location);
  });

  it("sends a failed exchange to the login page without the marker", async () => {
    exchange.error = new Error("expired");
    expect(await land("?code=abc")).toBe("https://cinematch.test/login?error=auth_callback_failed");
  });
});
