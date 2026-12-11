import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import { searchMovies } from "@/lib/api";
import { track } from "@/lib/telemetry";
import { arrival, darkSeries } from "@/test/fixtures";
import { SearchBar } from "./search-bar";

vi.mock("@/lib/telemetry", () => ({ track: vi.fn() }));
vi.mock("@/lib/api", () => ({ searchMovies: vi.fn() }));

function typeQuery(text: string) {
  fireEvent.change(screen.getByPlaceholderText("Title, genre, or mood"), { target: { value: text } });
}

describe("SearchBar", () => {
  it("counts a lookup that found nothing", async () => {
    vi.mocked(searchMovies).mockResolvedValue([]);
    render(<SearchBar variant="header" />);
    typeQuery("zzqx");

    await waitFor(() => expect(track).toHaveBeenCalledWith({ name: "search", surface: "search-bar:header", count: 0 }));
  });

  it("counts a suggestion opened with its position", async () => {
    vi.mocked(searchMovies).mockResolvedValue([arrival, darkSeries]);
    render(<SearchBar />);
    typeQuery("da");

    fireEvent.click(await screen.findByRole("link", { name: /dark/i }));
    expect(track).toHaveBeenCalledWith({ name: "search", surface: "search-bar:inline", count: 2 });
    expect(track).toHaveBeenCalledWith({ name: "open", surface: "search-bar", position: 1 });
  });
});
