import type { MovieDetail } from "@/types/movie";

/** What a pick card needs, trimmed to keep the embedded page data small. */
export interface PickCard {
  id: string;
  title: string;
  poster_path: string;
  release_year: number;
  media_type: "movie" | "tv";
  genres: string[];
  original_language: string;
  imdb: number | null;
  /** TMDB's average, the fallback when IMDb has no score. */
  vote: number;
  popularity: number;
}

const GENRE_WORDS: Record<string, string> = {
  "Science Fiction": "sci-fi",
  "Sci-Fi & Fantasy": "sci-fi",
  "Action & Adventure": "action",
  "War & Politics": "war",
  "TV Movie": "",
};

function genreWord(genre: string): string {
  return GENRE_WORDS[genre] ?? genre.toLowerCase();
}

// Formats that say little about taste.
const UNPICKABLE_GENRES = ["Reality", "Talk", "News", "Soap", "Kids", "Documentary", "TV Movie"];

function pickable(genres: readonly string[]): boolean {
  return !genres.some((genre) => UNPICKABLE_GENRES.includes(genre));
}

export function toPickCard(title: MovieDetail): PickCard | null {
  if (!title.poster_path || !pickable(title.genres)) return null;
  return {
    id: title.id,
    title: title.title,
    poster_path: title.poster_path,
    release_year: title.release_year,
    media_type: title.media_type ?? "movie",
    genres: title.genres,
    original_language: title.original_language ?? "en",
    imdb: title.movie_ratings?.imdb_rating ?? null,
    vote: title.vote_average,
    popularity: title.popularity,
  };
}

/** IMDb where stored, since it has far more votes per title than TMDB. */
function quality(title: PickCard): number {
  return title.imdb ?? title.vote;
}

/**
 * Titles to pick a taste from: well rated and widely seen, so most visitors
 * know several. Films and series split the grid evenly, since the most
 * popular titles are mostly series, and no primary genre fills more than two
 * cells per kind.
 */
export function tasteSeeds(pool: readonly PickCard[], count: number): PickCard[] {
  const score = (t: PickCard) => quality(t) * Math.log10(t.popularity + 10);
  const known = pool.filter((title) => quality(title) >= 7.8).sort((a, b) => score(b) - score(a));
  const pickKind = (kind: PickCard["media_type"], wanted: number) => {
    const perGenre = new Map<string, number>();
    const chosen: PickCard[] = [];
    for (const title of known) {
      if (title.media_type !== kind) continue;
      const primary = title.genres[0] ?? "";
      const used = perGenre.get(primary) ?? 0;
      if (used >= 2) continue;
      perGenre.set(primary, used + 1);
      chosen.push(title);
      if (chosen.length === wanted) break;
    }
    return chosen;
  };
  const films = pickKind("movie", Math.ceil(count / 2));
  const series = pickKind("tv", count - films.length);
  // Alternate so the first row mixes films and series.
  return Array.from({ length: Math.max(films.length, series.length) }, (_, i) => [films[i], series[i]])
    .flat()
    .filter((title): title is PickCard => title !== undefined)
    .slice(0, count);
}

export interface TasteSummary {
  sentence: string;
  /** Genre words, most frequent first, for the chips that mute a genre. */
  traits: string[];
}

const LANGUAGE_NAMES = new Intl.DisplayNames(["en"], { type: "language" });

// TMDB uses "cn" for Cantonese, which is not an ISO 639 code, and "xx" for
// no language. Intl echoes a code it cannot name, so that counts as unknown.
function languageName(code: string): string | null {
  const iso = code === "cn" ? "yue" : code;
  try {
    const name = LANGUAGE_NAMES.of(iso);
    return name && name !== iso ? name : null;
  } catch {
    return null;
  }
}

/** A plain-language read of the picked titles: genres, era, kind and language. */
export function describeTaste(picked: readonly PickCard[]): TasteSummary {
  if (picked.length === 0) return { sentence: "", traits: [] };

  const genreCounts = new Map<string, number>();
  for (const title of picked) {
    for (const word of new Set(title.genres.map(genreWord).filter(Boolean))) {
      genreCounts.set(word, (genreCounts.get(word) ?? 0) + 1);
    }
  }
  const traits = [...genreCounts.entries()]
    .sort((a, b) => b[1] - a[1])
    .map(([word]) => word)
    .slice(0, 4);

  const years = picked.map((title) => title.release_year).sort((a, b) => a - b);
  const span = (years.at(-1) ?? 0) - (years[0] ?? 0);
  const median = years[Math.floor(years.length / 2)] ?? 0;
  const era = span > 15 ? "across the decades" : `mostly from the ${Math.floor(median / 10) * 10}s`;

  const kinds = new Set(picked.map((title) => title.media_type));
  const kind = kinds.size > 1 ? "films and series" : kinds.has("tv") ? "series" : "films";

  const languages = [
    ...new Set(
      picked
        .map((title) => title.original_language)
        .filter((code) => code && code !== "en")
        .flatMap((code) => languageName(code) ?? []),
    ),
  ];
  const languageNote = languages.length > 0 ? ` Some in ${languages.join(" and ")}.` : "";

  const lead = traits.slice(0, 2).join(" and ");
  const sentence = `${lead ? `${lead} ` : ""}${kind}, ${era}.${languageNote}`;
  return { sentence: `${sentence.charAt(0).toUpperCase()}${sentence.slice(1)}`, traits };
}

export interface Neighbor {
  id: string;
  title: string;
  poster_path: string;
  genres: string[];
  similarity: number;
}

export interface SeedRecommendation extends Neighbor {
  /** The picked title this one is closest to, named in its reason. */
  because: string;
}

/** "Law & Order: Organized Crime" and "Law & Order" share a franchise key. */
export function franchiseKey(title: string): string {
  return (title.split(":")[0] ?? title)
    .replace(/^the\s+/i, "")
    .trim()
    .toLowerCase();
}

// Shorter keys ("dark", "up", "house") are common words, not franchises.
const MIN_FRANCHISE_KEY = 6;

/** Whether one franchise key appears in the other as whole words. */
function sameFranchise(a: string, b: string): boolean {
  if (a === b) return true;
  const [short, long] = a.length < b.length ? [a, b] : [b, a];
  return short.length >= MIN_FRANCHISE_KEY && ` ${long} `.includes(` ${short} `);
}

const isKidsTitle = (genres: readonly string[]) => genres.includes("Animation") && genres.includes("Family");

/**
 * Titles near the picked ones. Titles near two or more picks come first, by
 * summed similarity; the rest alternate between picks so one pick cannot
 * fill the list. One title per franchise, none from a picked franchise,
 * children's animation only when a pick is, and muted traits drop any title
 * carrying them.
 */
export function recommendFromSeeds(
  picked: readonly PickCard[],
  neighbors: Readonly<Record<string, readonly Neighbor[]>>,
  muted: ReadonlySet<string>,
): SeedRecommendation[] {
  const pickedKeys = picked.map((title) => franchiseKey(title.title));
  // "The Amazing Spider-Man" contains the key of "Spider-Man: Brand New Day".
  const samePickedFranchise = (title: string) => {
    const key = franchiseKey(title);
    return pickedKeys.some((pickedKey) => sameFranchise(key, pickedKey));
  };
  const kidsWanted = picked.some((title) => isKidsTitle(title.genres));
  const perSeed = picked.map((seed) =>
    (neighbors[seed.id] ?? [])
      .filter(
        (n) =>
          pickable(n.genres) &&
          (kidsWanted || !isKidsTitle(n.genres)) &&
          !samePickedFranchise(n.title) &&
          !n.genres.some((g) => muted.has(genreWord(g))),
      )
      .map((n): SeedRecommendation => ({ ...n, because: seed.title })),
  );

  const total = new Map<string, number>();
  const seedsNear = new Map<string, number>();
  for (const list of perSeed) {
    for (const rec of list) {
      total.set(rec.id, (total.get(rec.id) ?? 0) + rec.similarity);
      seedsNear.set(rec.id, (seedsNear.get(rec.id) ?? 0) + 1);
    }
  }
  const shared = perSeed
    .flat()
    .filter((rec) => (seedsNear.get(rec.id) ?? 0) > 1)
    .sort((a, b) => (total.get(b.id) ?? 0) - (total.get(a.id) ?? 0) || b.similarity - a.similarity);

  const alternating: SeedRecommendation[] = [];
  for (let rank = 0; perSeed.some((list) => rank < list.length); rank += 1) {
    for (const list of perSeed) {
      const rec = list[rank];
      if (rec) alternating.push(rec);
    }
  }

  const seenIds = new Set<string>();
  const keptKeys: string[] = [];
  return [...shared, ...alternating].filter((rec) => {
    const key = franchiseKey(rec.title);
    if (seenIds.has(rec.id) || keptKeys.some((kept) => sameFranchise(key, kept))) return false;
    seenIds.add(rec.id);
    keptKeys.push(key);
    return true;
  });
}
