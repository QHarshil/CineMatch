import type { ProductSnapshot } from "@/lib/product-metrics";
import type { Movie } from "@/types/movie";

export const arrival: Movie = {
  id: "7f1c2a4e-0000-4000-8000-000000000001",
  tmdb_id: 329865,
  media_type: "movie",
  title: "Arrival",
  overview: "A linguist works with the military to communicate with alien lifeforms.",
  genres: ["Science Fiction", "Drama"],
  release_year: 2016,
  poster_path: "/x2FJsf1ElAgr63Y3PNPtJrcmpoe.jpg",
  backdrop_path: "/yIZ1xendyqKvY3FGeeUYUd5X9Mm.jpg",
  vote_average: 7.6,
  popularity: 54.2,
  runtime: 116,
};

export const darkSeries: Movie = {
  ...arrival,
  id: "7f1c2a4e-0000-4000-8000-000000000002",
  tmdb_id: 70523,
  media_type: "tv",
  title: "Dark",
  genres: ["Mystery", "Drama"],
  release_year: 2017,
  vote_average: 8.4,
};

/** A week of product events, as the Worker's /metrics serves it. */
export const SNAPSHOT: ProductSnapshot = {
  generatedAt: "2026-12-11T15:00:00.000Z",
  days: [
    { day: "2026-12-09", visitors: 30, discoverers: 4 },
    { day: "2026-12-10", visitors: 40, discoverers: 6 },
    { day: "2026-12-11", visitors: 5, discoverers: 1 },
  ],
  week: {
    start: "2026-12-04",
    end: "2026-12-10",
    visitorDays: 200,
    discoveries: 24,
    previousDiscoveries: 16,
    opened: 90,
  },
  search: { searches: 80, zeroResultRate: 0.075 },
  surfaces: [
    { surface: "home:taste-picks", opens: 30 },
    { surface: "browse:search", opens: 12 },
  ],
  automatedShare: 0.25,
};
