import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { supabaseStub } from "@/test/supabase-stub";
import { arrival, darkSeries } from "@/test/fixtures";
import { discoverTitles } from "@/lib/api";
import HomePage from "./page";

vi.mock("@/lib/supabase-public", () => ({
  readCatalog: (read: (db: unknown) => Promise<unknown>) => read(supabaseStub([arrival, darkSeries])),
}));

vi.mock("@/lib/auth-context", () => ({
  useAuth: () => ({ user: null, session: null, loading: false }),
}));

vi.mock("@/lib/api", () => ({
  discoverTitles: vi.fn(),
}));

vi.mock("@/lib/telemetry", () => ({ track: vi.fn() }));

const inception = {
  ...arrival,
  id: "7f1c2a4e-0000-4000-8000-000000000003",
  title: "Inception",
  similarity: 0.515,
  semantic_rank: 1,
  keyword_rank: null,
  title_rank: null,
  score: 0.016,
};

beforeEach(() => localStorage.clear());

describe("HomePage", () => {
  it("leads with the taste builder, then live demo and eval results", async () => {
    vi.mocked(discoverTitles).mockResolvedValue({ retrieval: "hybrid", results: [inception] });
    render(await HomePage());

    expect(screen.getByRole("heading", { level: 1 })).toHaveTextContent(/pick three you love/i);
    // Only titles rated 7.8 or higher are offered as picks.
    const picks = screen.getByRole("list", { name: "Titles to pick from" });
    expect(within(picks).getByRole("button", { name: "Dark" })).toHaveAttribute("aria-pressed", "false");
    expect(within(picks).queryByRole("button", { name: "Arrival" })).not.toBeInTheDocument();
    expect(screen.getByText("Agent eval cases passed")).toBeInTheDocument();
    // The synthetic ranker check must never be presented as a retrieval benchmark.
    expect(screen.getByText("NDCG@10, synthetic users")).toBeInTheDocument();
    expect(screen.queryByText(/NDCG@10, LambdaMART/)).not.toBeInTheDocument();
    expect(await screen.findByText(/1\s+Inception\s+cos 0\.52/)).toBeInTheDocument();
    expect(discoverTitles).toHaveBeenCalledWith(
      "mind-bending dream heist",
      { limit: 3 },
      expect.objectContaining({ signal: expect.any(AbortSignal) }),
    );
  });

  it("hands each pick its stored neighbors", async () => {
    vi.mocked(discoverTitles).mockResolvedValue({ retrieval: "hybrid", results: [] });
    render(await HomePage());

    fireEvent.click(
      within(screen.getByRole("list", { name: "Titles to pick from" })).getByRole("button", { name: "Dark" }),
    );
    const recommended = screen.getByRole("list", { name: "Recommended for you" });
    expect(within(recommended).getByText("Arrival")).toBeInTheDocument();
    expect(within(recommended).getByText("Because you picked Dark")).toBeInTheDocument();
  });

  it("still renders when the API is down", async () => {
    vi.mocked(discoverTitles).mockRejectedValue(new Error("unreachable"));
    render(await HomePage());

    await waitFor(() => expect(discoverTitles).toHaveBeenCalled());
    expect(screen.getAllByText(/try any description in the search bar/).length).toBeGreaterThan(0);
    expect(screen.queryByText(/cos 0\./)).not.toBeInTheDocument();
    expect(screen.getByRole("heading", { level: 1 })).toHaveTextContent(/pick three you love/i);
  });
});
