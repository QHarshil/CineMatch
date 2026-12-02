import type { SupabaseClient } from "@supabase/supabase-js";
import type { PreferenceEvent, PreferencePolarity, PreferenceSource, PreferenceStrength } from "./assistant-stream";

/**
 * Preferences the assistant learned (migration 0017, preference_facets).
 * People read their own rows from Supabase under RLS; every change goes
 * through the Go API. Labels here must match facetLabel in
 * backend/assistant/preferences.go, because stream events carry Go's label
 * and rows read from Supabase carry this one, and the panel shows both.
 */

/** A preference as the panel shows it, from a Supabase row or a stream event. */
export interface KnownPreference {
  id: string;
  facet: string;
  value?: string;
  movieId?: string;
  label: string;
  polarity: PreferencePolarity;
  strength: PreferenceStrength;
  /** "saved" applies to later chats; "session" to this chat only. */
  scope: "saved" | "session";
  source: PreferenceSource;
}

// The first name for each code in languageWords.
const LANGUAGE_NAMES = new Map([
  ["en", "English"],
  ["ko", "Korean"],
  ["ja", "Japanese"],
  ["es", "Spanish"],
  ["fr", "French"],
  ["it", "Italian"],
  ["zh", "Chinese"],
  ["hi", "Hindi"],
  ["pt", "Portuguese"],
  ["de", "German"],
  ["ru", "Russian"],
  ["sv", "Swedish"],
  ["no", "Norwegian"],
  ["da", "Danish"],
]);

const RUNTIME_MINUTES = new Map([
  ["le90", 90],
  ["le120", 120],
  ["le150", 150],
]);

const TITLE_LABEL_LIMIT = 80;

// Go's regexp \s is ASCII only; strings.Fields splits on Unicode White_Space.
const MARKDOWN_ITALIC = /\*([^\t\n\f\r ](?:[^*]*[^\t\n\f\r ])?)\*/g;
const GO_SPACE = /[\t\n\v\f\r \u0085\u00a0\u1680\u2000-\u200a\u2028\u2029\u202f\u205f\u3000]+/;
const WORD_CHAR = /^[0-9A-Za-z_]$/;
// strconv.IsPrint: letters, marks, numbers, punctuation, symbols and the ASCII space.
const GO_PRINTABLE = /^[ \p{L}\p{M}\p{N}\p{P}\p{S}]$/u;

/** cleanText in backend/assistant/grounding.go, applied to a catalog title. */
function cleanTitle(title: string): string {
  const unbolded = title.replace(/\*\*|__/g, "");
  // Italic markers inside a word stay, so a title like M*A*S*H survives.
  const plain = unbolded.replace(MARKDOWN_ITALIC, (match: string, inner: string, at: number) =>
    WORD_CHAR.test(unbolded[at - 1] ?? "") || WORD_CHAR.test(unbolded[at + match.length] ?? "") ? match : inner,
  );
  const printable = [...plain]
    .map((ch) => (ch === "\n" || ch === "\t" ? " " : ch))
    .filter((ch) => {
      const code = ch.codePointAt(0) ?? 0;
      return code >= 0x20 && code !== 0x7f;
    })
    .join("");
  const collapsed = printable
    .split(GO_SPACE)
    .filter((word) => word !== "")
    .join(" ");
  const chars = [...collapsed];
  if (chars.length <= TITLE_LABEL_LIMIT) return collapsed;
  return `${chars
    .slice(0, TITLE_LABEL_LIMIT - 1)
    .join("")
    .replace(/ $/, "")}…`;
}

/** strconv.Quote for text cleanTitle produced, which has no control characters left. */
function goQuote(text: string): string {
  let quoted = '"';
  for (const ch of text) {
    if (ch === '"' || ch === "\\") {
      quoted += `\\${ch}`;
    } else if (GO_PRINTABLE.test(ch)) {
      quoted += ch;
    } else {
      const code = ch.codePointAt(0) ?? 0;
      quoted +=
        code < 0x10000 ? `\\u${code.toString(16).padStart(4, "0")}` : `\\U${code.toString(16).padStart(8, "0")}`;
    }
  }
  return `${quoted}"`;
}

/** Describes a facet in plain words, as facetLabel does in Go. */
export function facetLabel(facet: string, value = "", title = ""): string {
  switch (facet) {
    case "genre":
      return value;
    case "language": {
      const name = LANGUAGE_NAMES.get(value);
      return name ? `${name} language` : value;
    }
    case "era":
      return value === "pre1970" ? "released before 1970" : `the ${value}`;
    case "runtime":
      return `up to ${RUNTIME_MINUTES.get(value) ?? 0} minutes`;
    case "rating_floor":
      return `rated ${value} or higher`;
    case "media_type":
      return value === "tv" ? "series" : "films";
    case "title":
      return goQuote(cleanTitle(title));
  }
  return value;
}

/** The chip text: "Avoid horror", "Prefer films". */
export function preferenceText(preference: KnownPreference): string {
  return `${preference.polarity === "avoid" ? "Avoid" : "Prefer"} ${preference.label}`;
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

function oneOf<T extends string>(value: unknown, allowed: readonly T[]): value is T {
  return typeof value === "string" && (allowed as readonly string[]).includes(value);
}

const POLARITIES = ["prefer", "avoid"] as const;
const STRENGTHS = ["mild", "strong", "must"] as const;
const SOURCES = ["stated", "inferred", "corrected"] as const;

/** One preference_facets row with its title embedded, or null for a row the panel cannot show. */
export function preferenceFromRow(row: unknown): KnownPreference | null {
  if (!isRecord(row) || typeof row.id !== "string" || typeof row.facet !== "string") return null;
  if (row.scope !== "persistent" && row.scope !== "session") return null;
  if (!oneOf(row.polarity, POLARITIES) || !oneOf(row.strength, STRENGTHS) || !oneOf(row.source, SOURCES)) return null;
  const value = typeof row.value === "string" ? row.value : undefined;
  const movieId = typeof row.movie_id === "string" ? row.movie_id : undefined;
  const title = isRecord(row.movies) && typeof row.movies.title === "string" ? row.movies.title : "";
  if (row.facet === "title" ? !movieId : value === undefined) return null;
  return {
    id: row.id,
    facet: row.facet,
    value,
    movieId,
    label: facetLabel(row.facet, value, title),
    polarity: row.polarity,
    strength: row.strength,
    scope: row.scope === "persistent" ? "saved" : "session",
    source: row.source,
  };
}

export function preferenceFromEvent(event: PreferenceEvent): KnownPreference {
  return {
    id: event.id,
    facet: event.facet,
    value: event.value || undefined,
    movieId: event.movie_id || undefined,
    label: event.label,
    polarity: event.polarity,
    strength: event.strength,
    scope: event.scope,
    source: event.source,
  };
}

const PREFERENCE_COLUMNS = "id,scope,facet,value,movie_id,polarity,strength,source,movies(title)";

/**
 * The person's active preferences: every saved one, plus this chat's session
 * ones that have not expired. Mirrors active_preference_facets in migration
 * 0017. RLS limits the rows to the signed-in person. Throws on a failed read.
 */
export async function readKnownPreferences(
  db: SupabaseClient,
  conversationId: string,
  now: Date = new Date(),
): Promise<KnownPreference[]> {
  const { data, error } = await db
    .from("preference_facets")
    .select(PREFERENCE_COLUMNS)
    .is("superseded_by", null)
    // The timestamp is quoted because "." and ":" are reserved in PostgREST filters.
    .or(
      `scope.eq.persistent,and(scope.eq.session,conversation_id.eq.${conversationId},expires_at.gt."${now.toISOString()}")`,
    )
    .order("created_at");
  if (error) throw new Error(`Preference read failed: ${error.message}`);
  return ((data ?? []) as unknown[]).flatMap((row) => preferenceFromRow(row) ?? []);
}

/** The key the database keeps one active row per: scope, facet and value or title. */
function sameFacet(a: KnownPreference, b: KnownPreference): boolean {
  return (
    a.scope === b.scope &&
    a.facet === b.facet &&
    (a.value ?? "") === (b.value ?? "") &&
    (a.movieId ?? "") === (b.movieId ?? "")
  );
}

/**
 * Adds a preference, or puts it in place of the one it replaces. A changed
 * preference gets a new row ID, so the old row is found by its key.
 */
export function mergePreference(known: KnownPreference[], next: KnownPreference): KnownPreference[] {
  const replaces = (p: KnownPreference) => p.id === next.id || sameFacet(p, next);
  const at = known.findIndex(replaces);
  if (at === -1) return [...known, next];
  return known.flatMap((p, i) => (i === at ? [next] : replaces(p) ? [] : [p]));
}

/** Applies stream events on top of a read, then drops what the person deleted or kept. */
export function withLiveEvents(
  base: KnownPreference[],
  events: PreferenceEvent[],
  removed: ReadonlySet<string>,
): KnownPreference[] {
  return events
    .reduce((known, event) => mergePreference(known, preferenceFromEvent(event)), base)
    .filter((p) => !removed.has(p.id));
}
