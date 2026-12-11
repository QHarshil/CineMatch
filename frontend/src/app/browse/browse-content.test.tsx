import { render, screen } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import { supabaseStub } from "@/test/supabase-stub";
import { arrival, darkSeries } from "@/test/fixtures";
import { discoverTitles } from "@/lib/api";
import { track } from "@/lib/telemetry";
import { BrowseContent } from "./browse-content";
import BrowsePage from "./page";

vi.mock("@/lib/supabase-browser", () => ({
  createSupabaseBrowserClient: () => supabaseStub([arrival, darkSeries]),
}));

vi.mock("@/lib/supabase-public", () => ({
  readCatalog: (read: (db: unknown) => Promise<unknown>) =>
    read(supabaseStub([arrival, darkSeries], ["Drama", "Mystery"])),
}));

vi.mock("@/lib/telemetry", () => ({ track: vi.fn() }));

vi.mock("@/lib/api", () => ({
  discoverTitles: vi.fn(async () => ({
    retrieval: "hybrid",
    results: [{ ...arrival, similarity: 0.52, semantic_rank: 1, keyword_rank: null, title_rank: null, score: 0.016 }],
  })),
}));

describe("BrowsePage", () => {
  it("prerenders the first catalog page with genres from the RPC", async () => {
    render(await BrowsePage());

    expect(screen.getByRole("heading", { level: 1 })).toHaveTextContent("Browse");
    expect(screen.getByRole("button", { name: "Mystery" })).toBeInTheDocument();
    expect(screen.getByText("Arrival")).toBeInTheDocument();
    expect(screen.getByText("Dark")).toBeInTheDocument();
  });
});

describe("BrowseContent", () => {
  it("shows the prerendered titles without searching", () => {
    render(<BrowseContent genres={["Drama", "Mystery"]} initialTitles={[arrival, darkSeries]} searchQuery="" />);

    expect(screen.getByRole("button", { name: "Drama" })).toBeInTheDocument();
    expect(screen.getByText("Arrival")).toBeInTheDocument();
    expect(screen.getByText("Dark")).toBeInTheDocument();
    expect(discoverTitles).not.toHaveBeenCalled();
  });

  it("runs a natural-language search and says how results matched", async () => {
    render(<BrowseContent genres={["Drama"]} initialTitles={[darkSeries]} searchQuery="slow-burn first contact" />);

    expect(await screen.findByText("Arrival")).toBeInTheDocument();
    expect(screen.getByText("Matched by meaning, keywords, and title")).toBeInTheDocument();
    expect(discoverTitles).toHaveBeenCalledWith("slow-burn first contact", { limit: 40 });
    expect(track).toHaveBeenCalledWith({ name: "search", surface: "browse", detail: "hybrid", count: 1 });
    expect(screen.queryByText("Dark")).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Drama" })).not.toBeInTheDocument();
  });
});
