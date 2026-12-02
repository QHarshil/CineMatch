import type { ReactElement } from "react";
import { render, screen } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import { ToastProvider } from "@/components/toast";
import { arrival, darkSeries } from "@/test/fixtures";
import type { Movie } from "@/types/movie";
import MovieDetailPage, { dynamicParams, generateStaticParams, revalidate } from "./page";

/**
 * Answers single-row reads with `catalog.title`, and each list read or RPC
 * with the next of `catalog.pages`, then empty lists.
 */
function catalogStub() {
  const builder: object = new Proxy(
    {},
    {
      get(_target, prop) {
        if (prop === "then") {
          return (resolve: (value: unknown) => unknown) =>
            Promise.resolve({ data: catalog.pages.shift() ?? [], error: null }).then(resolve);
        }
        if (prop === "maybeSingle") return async () => ({ data: catalog.title, error: null });
        return () => builder;
      },
    },
  );
  return { from: () => builder, rpc: () => builder };
}

const catalog = vi.hoisted(() => ({ title: null as Movie | null, pages: [] as unknown[][] }));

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
  fetchMovieRatings: vi.fn(async () => ({ imdb_rating: null, rt_rating: null })),
  fetchInteractionState: vi.fn(),
  toggleInteraction: vi.fn(),
  submitRating: vi.fn(),
  RateLimitError: class extends Error {},
}));

const renderPage = (page: ReactElement) => render(<ToastProvider>{page}</ToastProvider>);

describe("MovieDetailPage", () => {
  it("prerenders every title and 404s the rest without a function", async () => {
    catalog.pages = [[{ id: arrival.id }], [{ id: darkSeries.id }]];
    expect(await generateStaticParams()).toEqual([{ id: arrival.id }, { id: darkSeries.id }]);
    expect(dynamicParams).toBe(false);
    expect(revalidate).toBe(86400);
  });

  it("renders the title from Supabase", async () => {
    catalog.title = arrival;
    renderPage(await MovieDetailPage({ params: Promise.resolve({ id: arrival.id }) }));

    expect(screen.getByRole("heading", { level: 1 })).toHaveTextContent("Arrival");
    expect(screen.getByText(arrival.overview)).toBeInTheDocument();
    expect(screen.getByText("Science Fiction")).toBeInTheDocument();
  });

  it("returns the not-found page for an ID the catalog lacks", async () => {
    catalog.title = null;
    await expect(MovieDetailPage({ params: Promise.resolve({ id: "missing" }) })).rejects.toThrow("NEXT_NOT_FOUND");
  });
});
