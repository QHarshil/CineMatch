import { describe, expect, it } from "vitest";
import type { MovieDetail } from "@/types/movie";
import {
  describeTaste,
  franchiseKey,
  recommendFromSeeds,
  tasteSeeds,
  toPickCard,
  type Neighbor,
  type PickCard,
} from "./picks";

function card(overrides: Partial<PickCard> & Pick<PickCard, "id">): PickCard {
  return {
    title: overrides.id,
    poster_path: `/${overrides.id}.jpg`,
    release_year: 2015,
    media_type: "movie",
    genres: ["Drama"],
    original_language: "en",
    imdb: 8,
    vote: 7,
    popularity: 100,
    ...overrides,
  };
}

function neighbor(id: string, similarity: number, genres = ["Drama"], title = id): Neighbor {
  return { id, title, poster_path: `/${id}.jpg`, genres, similarity };
}

describe("toPickCard", () => {
  const detail: MovieDetail = {
    id: "m1",
    tmdb_id: 1,
    title: "Heat",
    overview: "",
    genres: ["Crime", "Thriller"],
    release_year: 1995,
    poster_path: "/heat.jpg",
    vote_average: 7.9,
    popularity: 40,
    runtime: 170,
    media_type: "movie",
    original_language: "en",
    movie_ratings: { imdb_rating: 8.3, rt_rating: 88 },
  };

  it("keeps what a pick card needs, with IMDb from the stored ratings", () => {
    expect(toPickCard(detail)).toEqual({
      id: "m1",
      title: "Heat",
      poster_path: "/heat.jpg",
      release_year: 1995,
      media_type: "movie",
      genres: ["Crime", "Thriller"],
      original_language: "en",
      imdb: 8.3,
      vote: 7.9,
      popularity: 40,
    });
  });

  it.each([
    ["no poster", { poster_path: "" }],
    ["a format that says little about taste", { genres: ["Reality"] }],
  ])("drops a title with %s", (_label, overrides) => {
    expect(toPickCard({ ...detail, ...overrides })).toBeNull();
  });

  it("defaults the kind, language and IMDb score", () => {
    const bare = toPickCard({ ...detail, media_type: undefined, original_language: undefined, movie_ratings: null });
    expect(bare).toMatchObject({ media_type: "movie", original_language: "en", imdb: null });
  });
});

describe("tasteSeeds", () => {
  it("alternates films and series, keeps well-rated titles, and caps each primary genre at two per kind", () => {
    const pool = [
      card({ id: "f-drama-1", genres: ["Drama"], popularity: 900 }),
      card({ id: "f-drama-2", genres: ["Drama"], popularity: 800 }),
      card({ id: "f-drama-3", genres: ["Drama"], popularity: 700 }),
      card({ id: "f-crime", genres: ["Crime"], popularity: 600 }),
      card({ id: "f-weak", genres: ["Comedy"], imdb: 7.1, popularity: 5000 }),
      card({ id: "t-drama", media_type: "tv", genres: ["Drama"], popularity: 900 }),
      card({ id: "t-mystery", media_type: "tv", genres: ["Mystery"], imdb: null, vote: 8.1 }),
    ];
    expect(tasteSeeds(pool, 5).map((seed) => seed.id)).toEqual([
      "f-drama-1",
      "t-drama",
      "f-drama-2",
      "t-mystery",
      "f-crime",
    ]);
  });

  it.each([
    [7.8, ["edge"]],
    [7.7, []],
  ])("keeps a title rated %s only from 7.8 up", (imdb, expected) => {
    expect(tasteSeeds([card({ id: "edge", imdb })], 1).map((seed) => seed.id)).toEqual(expected);
  });
});

describe("describeTaste", () => {
  it("is empty with no picks", () => {
    expect(describeTaste([])).toEqual({ sentence: "", traits: [] });
  });

  it("names the shared genres, the kind and the decade", () => {
    const summary = describeTaste([
      card({ id: "a", genres: ["Science Fiction", "Drama"], release_year: 2014 }),
      card({ id: "b", genres: ["Science Fiction", "Thriller"], release_year: 2016 }),
      card({ id: "c", genres: ["Sci-Fi & Fantasy", "Drama"], release_year: 2019, media_type: "tv" }),
    ]);
    expect(summary.traits).toEqual(["sci-fi", "drama", "thriller"]);
    expect(summary.sentence).toBe("Sci-fi and drama films and series, mostly from the 2010s.");
  });

  it("notes a wide span of years and languages other than English", () => {
    const summary = describeTaste([
      card({ id: "a", genres: ["Crime"], release_year: 1972 }),
      card({ id: "b", genres: ["Crime"], release_year: 2019, original_language: "ko" }),
    ]);
    expect(summary.sentence).toBe("Crime films, across the decades. Some in Korean.");
  });

  it.each([
    ["two picks 24 years apart", [1995, 2019], "Drama films, across the decades."],
    ["the middle year", [2001, 2012, 2014], "Drama films, mostly from the 2010s."],
    ["a 15-year span by its later pick", [2000, 2015], "Drama films, mostly from the 2010s."],
    ["a 16-year span as wide", [2000, 2016], "Drama films, across the decades."],
  ])("dates %s", (_label, years, sentence) => {
    const summary = describeTaste(years.map((release_year, i) => card({ id: `y${i}`, release_year })));
    expect(summary.sentence).toBe(sentence);
  });

  it("names Cantonese from TMDB's code and skips blank and unknown languages", () => {
    const summary = describeTaste([
      card({ id: "a", original_language: "cn" }),
      card({ id: "b", original_language: "" }),
      card({ id: "c", original_language: "xx" }),
    ]);
    expect(summary.sentence).toBe("Drama films, mostly from the 2010s. Some in Cantonese.");
  });

  it("offers at most four traits", () => {
    const summary = describeTaste([card({ id: "a", genres: ["Crime", "Drama", "Mystery", "Thriller", "Horror"] })]);
    expect(summary.traits).toEqual(["crime", "drama", "mystery", "thriller"]);
  });
});

describe("franchiseKey", () => {
  it.each([
    ["Law & Order: Organized Crime", "law & order"],
    ["The Batman", "batman"],
    ["Dune", "dune"],
  ])("maps %s to %s", (title, key) => {
    expect(franchiseKey(title)).toBe(key);
  });
});

describe("recommendFromSeeds", () => {
  const first = card({ id: "seed-1", title: "Arrival" });
  const second = card({ id: "seed-2", title: "Dark" });

  it("puts titles near several picks first, naming the closest pick, then alternates between picks", () => {
    const recs = recommendFromSeeds(
      [first, second],
      {
        "seed-1": [neighbor("a1", 0.9), neighbor("both", 0.5), neighbor("a2", 0.8)],
        "seed-2": [neighbor("b1", 0.95), neighbor("both", 0.6)],
      },
      new Set(),
    );
    expect(recs.map((rec) => [rec.id, rec.because])).toEqual([
      ["both", "Dark"],
      ["a1", "Arrival"],
      ["b1", "Dark"],
      ["a2", "Arrival"],
    ]);
  });

  it("orders titles near several picks by summed similarity", () => {
    const recs = recommendFromSeeds(
      [first, second],
      {
        "seed-1": [neighbor("weak", 0.3), neighbor("strong", 0.5)],
        "seed-2": [neighbor("weak", 0.2), neighbor("strong", 0.6)],
      },
      new Set(),
    );
    expect(recs.map((rec) => rec.id)).toEqual(["strong", "weak"]);
  });

  it("keeps one title per franchise and none from a picked franchise", () => {
    const recs = recommendFromSeeds(
      [card({ id: "seed", title: "Spider-Man: Brand New Day" })],
      {
        seed: [
          neighbor("amazing", 0.9, ["Action"], "The Amazing Spider-Man"),
          neighbor("dune", 0.8, ["Drama"], "Dune"),
          neighbor("dune-2", 0.7, ["Drama"], "Dune: Part Two"),
        ],
      },
      new Set(),
    );
    expect(recs.map((rec) => rec.id)).toEqual(["dune"]);
  });

  it.each([
    ["Dark", "The Dark Knight"],
    ["House", "House of the Dragon"],
    ["Arrival", "Arrivals Lounge"],
  ])("does not treat %s as the franchise of %s", (pick, title) => {
    const recs = recommendFromSeeds(
      [card({ id: "seed", title: pick })],
      { seed: [neighbor("other", 0.9, ["Action"], title), neighbor("same", 0.8, ["Drama"], pick)] },
      new Set(),
    );
    expect(recs.map((rec) => rec.id)).toEqual(["other"]);
  });

  it("keeps the first of a numbered series", () => {
    const recs = recommendFromSeeds(
      [card({ id: "seed", title: "Heat" })],
      {
        seed: [
          neighbor("godfather", 0.9, ["Crime"], "The Godfather"),
          neighbor("godfather-2", 0.8, ["Crime"], "The Godfather Part II"),
          neighbor("toy-story", 0.7, ["Comedy"], "Toy Story"),
          neighbor("toy-story-2", 0.6, ["Comedy"], "Toy Story 2"),
        ],
      },
      new Set(),
    );
    expect(recs.map((rec) => rec.id)).toEqual(["godfather", "toy-story"]);
  });

  it.each([
    ["drops children's animation for other picks", ["Action"], []],
    ["keeps it when a pick is children's animation", ["Animation", "Family"], ["kids"]],
  ])("%s", (_label, pickGenres, expected) => {
    const recs = recommendFromSeeds(
      [card({ id: "seed", title: "Seed", genres: pickGenres })],
      { seed: [neighbor("kids", 0.9, ["Animation", "Family", "Comedy"], "Kids Special")] },
      new Set(),
    );
    expect(recs.map((rec) => rec.id)).toEqual(expected);
  });

  it("drops titles carrying a muted trait or a format that says little about taste", () => {
    const recs = recommendFromSeeds(
      [first],
      {
        "seed-1": [
          neighbor("horror", 0.9, ["Horror"]),
          neighbor("reality", 0.8, ["Reality"]),
          neighbor("scifi", 0.7, ["Sci-Fi & Fantasy"]),
          neighbor("drama", 0.6, ["Drama"]),
        ],
      },
      new Set(["horror", "sci-fi"]),
    );
    expect(recs.map((rec) => rec.id)).toEqual(["drama"]);
  });
});
