import { cloudflareTest } from "@cloudflare/vitest-plugin";
import { defineConfig } from "vitest/config";

// secrets.required makes the pool warn when GCP_SA_KEY is unset. Tests pass a
// freshly generated key per case, so any value will do here.
process.env.GCP_SA_KEY ??= "{}";

export default defineConfig({
  plugins: [cloudflareTest({ wrangler: { configPath: "./wrangler.toml" } })],
});
