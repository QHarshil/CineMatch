// The Gemini API's free tier may not serve users in the European Economic
// Area, Switzerland or the United Kingdom (Gemini API Additional Terms of
// Service). CineMatch calls Gemini for the assistant and for /discover query
// embeddings, so visitors from these countries get neither. Visitors Cloudflare
// cannot place, on Tor (T1) or an unknown address (XX), are treated the same.
const GEMINI_RESTRICTED_COUNTRIES: ReadonlySet<string> = new Set([
  // European Union, then the EU regions Cloudflare reports under their own codes.
  ...["AT", "BE", "BG", "CY", "CZ", "DE", "DK", "EE", "ES", "FI", "FR", "GR", "HR", "HU"],
  ...["IE", "IT", "LT", "LU", "LV", "MT", "NL", "PL", "PT", "RO", "SE", "SI", "SK"],
  ...["AX", "GF", "GP", "MF", "MQ", "RE", "YT"],
  // The rest of the EEA, Switzerland and the United Kingdom, with the Crown
  // dependencies and Gibraltar, which Cloudflare reports under their own codes.
  ...["IS", "LI", "NO", "CH", "GB", "GG", "GI", "IM", "JE"],
  ...["T1", "XX"],
]);

/** Whether a visitor in this country (Cloudflare's `request.cf.country`) may not be served by Gemini. */
export function geminiRestricted(country: unknown): boolean {
  return typeof country === "string" && GEMINI_RESTRICTED_COUNTRIES.has(country.toUpperCase());
}

/**
 * Tells the backend to search without a query embedding. The Worker sets it
 * and drops any value a client sends; the backend accepts traffic only from
 * the Worker.
 */
export const KEYWORD_ONLY_HEADER = "X-Keyword-Only";

export const ASSISTANT_RESTRICTED_MESSAGE =
  "The assistant is not available in your country. Search, browse and recommendations still work.";
