import { describe, expect, it } from "vitest";
import type { SupabaseClient } from "@supabase/supabase-js";
import {
  MOVIE_FIELDS,
  becauseYouLiked,
  browseTitles,
  catalogGenres,
  fansAlsoLiked,
  movieById,
  nearestTitles,
  similarMovies,
} from "./catalog";
import { arrival } from "@/test/fixtures";
import type { Movie } from "@/types/movie";

type Call = [method: string, ...args: unknown[]];

/**
 * A Supabase client whose queries record their calls and resolve to whatever
 * `answer` returns for them, so tests can assert on the query and its result.
 */
function fakeClient(answer: (table: string, calls: Call[]) => unknown) {
  const queries: { table: string; calls: Call[] }[] = [];
  const query = (table: string) => {
    const calls: Call[] = [];
    queries.push({ table, calls });
    const builder: object = new Proxy(
      {},
      {
        get(_target, method: string) {
          if (method === "then") {
            return (resolve: (value: unknown) => unknown) =>
              Promise.resolve({ data: answer(table, calls) }).then(resolve);
          }
          return (...args: unknown[]) => {
            calls.push([method, ...args]);
            return builder;
          };
        },
      },
    );
    return builder;
  };
  const rpc = (fn: string, args: unknown) => {
    const builder = query(`rpc:${fn}`);
    queries[queries.length - 1].calls.push(["args", args]);
    return builder;
  };
  return { db: { from: query, rpc } as unknown as SupabaseClient, queries };
}

const movie = (id: string, genres: string[], vote = 7): Movie => ({
  ...arrival,
  id,
  title: id,
  genres,
  vote_average: vote,
});
const has = (calls: Call[], method: string, ...args: unknown[]) =>
  calls.some(([m, ...a]) => m === method && JSON.stringify(a) === JSON.stringify(args));

describe("catalog", () => {
  it("reads the genre list from the catalog_genres RPC", async () => {
    const { db, queries } = fakeClient((table) => (table === "rpc:catalog_genres" ? ["Crime", "Drama"] : []));
    expect(await catalogGenres(db)).toEqual(["Crime", "Drama"]);
    expect(queries.map((q) => q.table)).toEqual(["rpc:catalog_genres"]);
  });

  it("filters browse pages by genre only when one is chosen", async () => {
    const { db, queries } = fakeClient(() => []);
    await browseTitles(db, { sort: "newest", offset: 30, limit: 30 });
    await browseTitles(db, { genre: "Horror", sort: "a_z", offset: 0, limit: 30 });
    expect(has(queries[0].calls, "order", "release_year", { ascending: false })).toBe(true);
    expect(has(queries[0].calls, "range", 30, 59)).toBe(true);
    expect(queries[0].calls.some(([m]) => m === "contains")).toBe(false);
    expect(has(queries[1].calls, "contains", "genres", ["Horror"])).toBe(true);
  });

  it("ranks neighbors in the database and reads only the seed's title", async () => {
    const neighbor = {
      id: "a",
      title: "Contact",
      genres: ["Drama"],
      vote_average: 7,
      poster_path: "/c.jpg",
      similarity: 0.8,
    };
    const { db, queries } = fakeClient((table) => (table === "movies" ? { title: "Arrival" } : [neighbor]));
    const { seedTitle, neighbors } = await nearestTitles(db, "seed", 5);

    expect(seedTitle).toBe("Arrival");
    expect(neighbors).toEqual([neighbor]);
    const rpc = queries.find((q) => q.table === "rpc:similar_titles");
    expect(rpc && has(rpc.calls, "args", { seed_id: "seed", match_count: 5 })).toBe(true);
    const selects = queries.flatMap((q) => q.calls.filter(([m]) => m === "select").map(([, columns]) => columns));
    expect(selects).toEqual(["title"]);
    expect(queries.some((q) => q.table === "rpc:match_movies")).toBe(false);
  });

  it("reads a title and its stored scores in one request", async () => {
    const stored = { ...arrival, movie_ratings: { imdb_rating: 7.9, rt_rating: 94 } };
    const { db, queries } = fakeClient(() => stored);
    expect(await movieById(db, arrival.id)).toEqual(stored);
    expect(queries).toHaveLength(1);
    expect(has(queries[0].calls, "select", `${MOVIE_FIELDS},movie_ratings(imdb_rating,rt_rating)`)).toBe(true);
    expect(has(queries[0].calls, "eq", "id", arrival.id)).toBe(true);
  });

  it("returns full rows for similar titles in similarity order", async () => {
    const ranked = [
      { id: "b", similarity: 0.9 },
      { id: "a", similarity: 0.7 },
    ];
    const { db, queries } = fakeClient((table) =>
      table === "movies" ? [movie("a", ["Drama"]), movie("b", ["Drama"])] : ranked,
    );
    expect((await similarMovies(db, "seed", 2)).map((m) => m.id)).toEqual(["b", "a"]);
    expect(has(queries[1].calls, "in", "id", ["b", "a"])).toBe(true);
    expect(has(queries[1].calls, "select", MOVIE_FIELDS)).toBe(true);
  });

  it("returns full rows for fans-also-liked titles in neighbour order", async () => {
    const { db, queries } = fakeClient((table) =>
      table === "movies" ? [movie("a", ["Drama"]), movie("b", ["Drama"])] : [{ id: "b" }, { id: "a" }],
    );
    expect((await fansAlsoLiked(db, "seed", 15)).map((m) => m.id)).toEqual(["b", "a"]);
    expect(has(queries[0].calls, "args", { seed_id: "seed", match_count: 15 })).toBe(true);
    expect(queries[0].table).toBe("rpc:fans_also_liked");
    expect(has(queries[1].calls, "in", "id", ["b", "a"])).toBe(true);
  });

  it("skips the movie read when a title has no neighbours", async () => {
    const { db, queries } = fakeClient(() => []);
    expect(await fansAlsoLiked(db, "seed", 15)).toEqual([]);
    expect(queries.map((q) => q.table)).toEqual(["rpc:fans_also_liked"]);
  });

  it("shows each title once across because-you-liked rows", async () => {
    const liked = [movie("liked-1", ["Drama", "Crime"], 8), movie("liked-2", ["Crime"], 7)];
    const { db } = fakeClient((table, calls) => {
      if (table === "interactions") return [{ movie_id: "liked-1" }, { movie_id: "liked-2" }];
      if (calls.some(([m]) => m === "in")) return liked;
      // Every genre query returns an overlapping set, including a liked title.
      return [movie("liked-2", ["Crime"]), movie("shared", ["Crime"]), movie(`only-${calls.length}`, ["Crime"])];
    });
    const sections = await becauseYouLiked(db, "user-1");
    const shown = sections.flatMap((s) => s.similarMovies.map((m) => m.id));
    expect(new Set(shown).size).toBe(shown.length);
    expect(shown).not.toContain("liked-2");
    expect(sections[0].likedMovie.id).toBe("liked-1");
  });

  it("returns no rows for a user with no likes", async () => {
    const { db, queries } = fakeClient(() => []);
    expect(await becauseYouLiked(db, "user-1")).toEqual([]);
    expect(queries).toHaveLength(1);
  });
});
