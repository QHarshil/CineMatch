import type { ReactElement } from "react";
import { render, screen } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import { ToastProvider } from "@/components/toast";
import { arrival, darkSeries } from "@/test/fixtures";
import type { Movie, MovieDetail } from "@/types/movie";
import MovieDetailPage, { dynamicParams, generateStaticParams, revalidate } from "./page";

/**
 * Answers single-row reads with `catalog.title`, each table list read with
 * the next of `catalog.pages` (then empty lists), and each RPC with
 * `catalog.rpcs[name]`, or an error for a name in `catalog.failingRpcs`.
 */
function catalogStub() {
  const answering = (result: () => { data: unknown; error: { message: string } | null }) => {
    const builder: object = new Proxy(
      {},
      {
        get(_target, prop) {
          if (prop === "then") {
            return (resolve: (value: unknown) => unknown) => Promise.resolve(result()).then(resolve);
          }
          if (prop === "maybeSingle") return async () => ({ data: catalog.title, error: null });
          return () => builder;
        },
      },
    );
    return builder;
  };
  return {
    from: () => answering(() => ({ data: catalog.pages.shift() ?? [], error: null })),
    rpc: (name: string) =>
      answering(() =>
        catalog.failingRpcs.includes(name)
          ? { data: null, error: { message: `${name} does not exist` } }
          : { data: catalog.rpcs[name] ?? [], error: null },
      ),
  };
}

const catalog = vi.hoisted(() => ({
  title: null as Movie | MovieDetail | null,
  pages: [] as unknown[][],
  rpcs: {} as Record<string, unknown[]>,
  failingRpcs: [] as string[],
}));

vi.mock("@/lib/supabase-public", () => ({
  readCatalog: (read: (db: unknown) => Promise<unknown>) => read(catalogStub()),
}));

vi.mock("next/navigation", () => ({
  notFound: () => {
    throw new Error("NEXT_NOT_FOUND");
  },
  useRouter: () => ({ push: vi.fn() }),
  usePathname: () => "/movie",
}));

vi.mock("@/lib/auth-context", () => ({
  useAuth: () => ({ user: null, session: null, loading: false }),
}));

vi.mock("@/lib/api", () => ({
  fetchInteractionState: vi.fn(),
  toggleInteraction: vi.fn(),
  submitRating: vi.fn(),
  RateLimitError: class extends Error {},
}));

const renderPage = (page: ReactElement) => render(<ToastProvider>{page}</ToastProvider>);

describe("MovieDetailPage", () => {
  it("prerenders every title once, never regenerates it, and 404s the rest without a function", async () => {
    catalog.pages = [[{ id: arrival.id }], [{ id: darkSeries.id }]];
    expect(await generateStaticParams()).toEqual([{ id: arrival.id }, { id: darkSeries.id }]);
    expect(dynamicParams).toBe(false);
    expect(revalidate).toBe(false);
  });

  it("renders the title from Supabase", async () => {
    catalog.title = arrival;
    renderPage(await MovieDetailPage({ params: Promise.resolve({ id: arrival.id }) }));

    expect(screen.getByRole("heading", { level: 1 })).toHaveTextContent("Arrival");
    expect(screen.getByText(arrival.overview)).toBeInTheDocument();
    expect(screen.getByText("Science Fiction")).toBeInTheDocument();
  });

  it.each([
    { ratings: { imdb_rating: 8.8, rt_rating: 87 }, shown: ["8.8", "87%"], hidden: [] },
    { ratings: { imdb_rating: 7, rt_rating: null }, shown: ["7.0"], hidden: ["RT"] },
    { ratings: { imdb_rating: 0, rt_rating: null }, shown: ["0.0"], hidden: ["RT"] },
    { ratings: { imdb_rating: 6.1, rt_rating: 0 }, shown: ["6.1", "0%"], hidden: [] },
    { ratings: { imdb_rating: null, rt_rating: null }, shown: [], hidden: ["IMDb", "RT"] },
    { ratings: null, shown: [], hidden: ["IMDb", "RT"] },
  ])("renders stored scores $ratings into the page", async ({ ratings, shown, hidden }) => {
    catalog.title = { ...arrival, movie_ratings: ratings };
    renderPage(await MovieDetailPage({ params: Promise.resolve({ id: arrival.id }) }));

    for (const text of shown) expect(screen.getByText(text)).toBeInTheDocument();
    for (const text of hidden) expect(screen.queryByText(text)).not.toBeInTheDocument();
  });

  it("shows what fans also liked with the MovieLens notice", async () => {
    catalog.title = arrival;
    catalog.rpcs = { fans_also_liked: [{ id: darkSeries.id }] };
    catalog.failingRpcs = [];
    catalog.pages = [[darkSeries]];
    renderPage(await MovieDetailPage({ params: Promise.resolve({ id: arrival.id }) }));

    expect(screen.getByRole("heading", { level: 3, name: "Fans Also Liked" })).toBeInTheDocument();
    expect(screen.queryByRole("heading", { level: 3, name: "Similar Titles" })).not.toBeInTheDocument();
    expect(screen.getAllByText(darkSeries.title).length).toBeGreaterThan(0);
    expect(screen.getByText(/From MovieLens 32M ratings by GroupLens Research/)).toBeInTheDocument();
  });

  it.each(["similar_titles", "fans_also_liked"])(
    "fails the page when the %s read fails, so the build retries it",
    async (rpc) => {
      catalog.title = arrival;
      catalog.rpcs = {};
      catalog.failingRpcs = [rpc];
      catalog.pages = [];
      await expect(MovieDetailPage({ params: Promise.resolve({ id: arrival.id }) })).rejects.toThrow(
        `${rpc} does not exist`,
      );
    },
  );

  it("shows a title with no neighbours of either kind without their rows", async () => {
    catalog.title = arrival;
    catalog.rpcs = {};
    catalog.failingRpcs = [];
    catalog.pages = [];
    renderPage(await MovieDetailPage({ params: Promise.resolve({ id: arrival.id }) }));

    expect(screen.getByRole("heading", { level: 1 })).toHaveTextContent("Arrival");
    expect(screen.queryByRole("heading", { level: 3, name: "Similar Titles" })).not.toBeInTheDocument();
    expect(screen.queryByRole("heading", { level: 3, name: "Fans Also Liked" })).not.toBeInTheDocument();
    expect(screen.queryByText(/MovieLens/)).not.toBeInTheDocument();
  });

  it("returns the not-found page for an ID the catalog lacks", async () => {
    catalog.title = null;
    await expect(MovieDetailPage({ params: Promise.resolve({ id: "missing" }) })).rejects.toThrow("NEXT_NOT_FOUND");
  });
});
