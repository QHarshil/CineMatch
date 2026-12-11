import { fireEvent, render, screen } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import { track } from "@/lib/telemetry";
import { MovieCard } from "./movie-card";

vi.mock("@/lib/telemetry", () => ({ track: vi.fn() }));
import { arrival, darkSeries } from "@/test/fixtures";

describe("MovieCard", () => {
  it("links to the detail page and shows year, rating, and genre", () => {
    render(<MovieCard movie={arrival} sizes="180px" />);

    expect(screen.getByRole("link")).toHaveAttribute("href", `/movie/${arrival.id}`);
    expect(screen.getByText("Arrival")).toBeInTheDocument();
    expect(screen.getByText("2016")).toBeInTheDocument();
    expect(screen.getByText("7.6")).toBeInTheDocument();
    expect(screen.getByText("Science Fiction")).toBeInTheDocument();
    expect(screen.getByText("Film")).toBeInTheDocument();
  });

  it("labels series as TV", () => {
    render(<MovieCard movie={darkSeries} sizes="180px" />);
    expect(screen.getByText("TV")).toBeInTheDocument();
  });

  it("shows a match badge only above 70%", () => {
    const { rerender } = render(<MovieCard movie={arrival} sizes="180px" matchScore={0.91} />);
    expect(screen.getByText("91% match")).toBeInTheDocument();

    rerender(<MovieCard movie={arrival} sizes="180px" matchScore={0.5} />);
    expect(screen.queryByText(/% match/)).not.toBeInTheDocument();
  });

  it("loads above-the-fold posters eagerly at high priority", () => {
    const { rerender } = render(<MovieCard movie={arrival} sizes="180px" aboveFold />);
    expect(screen.getByRole("img")).toHaveAttribute("loading", "eager");
    expect(screen.getByRole("img")).toHaveAttribute("fetchpriority", "high");

    rerender(<MovieCard movie={arrival} sizes="180px" />);
    expect(screen.getByRole("img")).toHaveAttribute("loading", "lazy");
  });

  it("counts an open with its list and position, and only inside a list", () => {
    const { rerender } = render(<MovieCard movie={arrival} sizes="180px" surface="home:trending" position={3} />);
    fireEvent.click(screen.getByRole("link"));
    expect(track).toHaveBeenCalledWith({ name: "open", surface: "home:trending", position: 3 });

    vi.mocked(track).mockClear();
    rerender(<MovieCard movie={arrival} sizes="180px" />);
    fireEvent.click(screen.getByRole("link"));
    expect(track).not.toHaveBeenCalled();
  });
});
