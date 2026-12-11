import type { StoredRatings } from "@/types/movie";

/**
 * A title's IMDb and Rotten Tomatoes scores, rendered into the static page at
 * build time. Renders nothing for a title with neither score.
 */
export function MovieRatings({ ratings }: { ratings: StoredRatings | null }) {
  const imdb = ratings?.imdb_rating ?? null;
  const rt = ratings?.rt_rating ?? null;
  if (imdb === null && rt === null) return null;

  return (
    <div className="flex items-center justify-center gap-5 font-mono text-sm sm:justify-start">
      {imdb !== null && (
        <span className="flex items-baseline gap-1.5">
          <span className="eyebrow text-primary">IMDb</span>
          <span className="text-foreground">{imdb.toFixed(1)}</span>
        </span>
      )}
      {rt !== null && (
        <span className="flex items-baseline gap-1.5">
          <span className="eyebrow text-primary">RT</span>
          <span className="text-foreground">{rt}%</span>
        </span>
      )}
    </div>
  );
}
