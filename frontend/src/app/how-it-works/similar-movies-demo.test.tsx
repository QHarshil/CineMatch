import { fireEvent, render, screen } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import { arrival } from "@/test/fixtures";
import { SimilarMoviesDemo } from "./similar-movies-demo";

const supabase = vi.hoisted(() => {
  const selects: string[] = [];
  const rpcCalls: [string, unknown][] = [];
  const contact = {
    id: "c",
    title: "Contact",
    genres: ["Drama"],
    vote_average: 7.1,
    poster_path: "/c.jpg",
    similarity: 0.81,
  };
  const query = (answer: unknown) => {
    const builder: object = new Proxy(
      {},
      {
        get(_target, method: string) {
          if (method === "then") {
            return (resolve: (value: unknown) => unknown) =>
              Promise.resolve({ data: answer, error: null }).then(resolve);
          }
          return (...args: unknown[]) => {
            if (method === "select") selects.push(String(args[0]));
            return builder;
          };
        },
      },
    );
    return builder;
  };
  const client = {
    from: () => query({ title: "Arrival" }),
    rpc: (fn: string, args: unknown) => {
      rpcCalls.push([fn, args]);
      return query([contact]);
    },
  };
  return { client, selects, rpcCalls };
});

vi.mock("@/lib/supabase-browser", () => ({
  createSupabaseBrowserClient: () => supabase.client,
}));

describe("SimilarMoviesDemo", () => {
  it("asks the similar_titles RPC for neighbors and never selects the embedding", async () => {
    render(<SimilarMoviesDemo seedMovies={[arrival]} />);
    fireEvent.change(screen.getByLabelText(/choose a title/i), { target: { value: arrival.id } });

    expect(await screen.findByText("Contact")).toBeInTheDocument();
    expect(screen.getByText("81.0%")).toBeInTheDocument();
    expect(screen.getByText("Seed title").nextSibling).toHaveTextContent("Arrival");
    expect(supabase.rpcCalls).toEqual([["similar_titles", { seed_id: arrival.id, match_count: 5 }]]);
    expect(supabase.selects).toEqual(["title"]);
    expect(supabase.selects.some((columns) => columns.includes("embedding"))).toBe(false);
  });
});
