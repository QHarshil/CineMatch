import type { NextConfig } from "next";
import { API_BASE } from "./src/lib/api";
import { SUPABASE_URL } from "./src/lib/supabase-config";
import { TMDB_DEVICE_SIZES, TMDB_IMAGE_SIZES } from "./src/lib/tmdb-image";

// Only the dev server's fast refresh needs eval.
const devEval = process.env.NODE_ENV === "development" ? " 'unsafe-eval'" : "";

// The origin only: a source with a path would match that exact path and
// block every API route under it.
const API_ORIGIN = new URL(API_BASE).origin;

// This project's Supabase host only. A wildcard would let injected script
// send a session to any other Supabase project.
const SUPABASE_ORIGIN = new URL(SUPABASE_URL).origin;
const SUPABASE_SOCKET_ORIGIN = SUPABASE_ORIGIN.replace(/^http/, "ws");

// Turnstile's script, its challenge iframe, and the requests it makes.
const TURNSTILE_ORIGIN = "https://challenges.cloudflare.com";

const cspDirectives = [
  "default-src 'self'",
  `script-src 'self' 'unsafe-inline'${devEval} ${TURNSTILE_ORIGIN}`,
  "style-src 'self' 'unsafe-inline'",
  "font-src 'self'",
  "img-src 'self' data: https://image.tmdb.org",
  `connect-src 'self' ${SUPABASE_ORIGIN} ${SUPABASE_SOCKET_ORIGIN} ${API_ORIGIN} ${TURNSTILE_ORIGIN}`,
  `frame-src ${TURNSTILE_ORIGIN}`,
  "frame-ancestors 'none'",
  "base-uri 'self'",
  "form-action 'self'",
].join("; ");

const securityHeaders = [
  { key: "Content-Security-Policy", value: cspDirectives },
  { key: "X-Frame-Options", value: "DENY" },
  { key: "X-Content-Type-Options", value: "nosniff" },
  { key: "Referrer-Policy", value: "strict-origin-when-cross-origin" },
  { key: "Permissions-Policy", value: "camera=(), microphone=(), geolocation=()" },
  { key: "Strict-Transport-Security", value: "max-age=63072000; includeSubDomains; preload" },
  { key: "X-DNS-Prefetch-Control", value: "on" },
];

const nextConfig: NextConfig = {
  // Title pages are built once per deploy, and a failed catalog read fails
  // its page. Retrying first keeps one dropped request from failing all 2,060.
  experimental: {
    staticGenerationRetryCount: 3,
  },
  // TMDB resizes images on its own CDN, so the loader requests its widths
  // directly and no image goes through Vercel's optimizer.
  images: {
    loader: "custom",
    loaderFile: "./src/lib/tmdb-image.ts",
    imageSizes: TMDB_IMAGE_SIZES,
    deviceSizes: TMDB_DEVICE_SIZES,
  },
  // Search lives on Browse; the redirect carries ?q= across unchanged.
  async redirects() {
    return [{ source: "/search", destination: "/browse", permanent: false }];
  },
  async headers() {
    return [
      {
        source: "/(.*)",
        headers: securityHeaders,
      },
    ];
  },
};

export default nextConfig;
