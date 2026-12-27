import { act, fireEvent, render, screen, within } from "@testing-library/react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import type { Neighbor, PickCard } from "@/lib/picks";

const track = vi.fn();
vi.mock("@/lib/telemetry", () => ({ track: (...args: unknown[]) => track(...args) }));

function seed(id: string, title: string, genres: string[], media_type: "movie" | "tv" = "movie"): PickCard {
  return {
    id,
    title,
    poster_path: `/${id}.jpg`,
    release_year: 2016,
    media_type,
    genres,
    original_language: "en",
    imdb: 8,
    vote: 8,
    popularity: 100,
  };
}

const SEEDS = [
  seed("s1", "Arrival", ["Science Fiction", "Drama"]),
  seed("s2", "Dark", ["Mystery", "Drama"], "tv"),
  seed("s3", "Heat", ["Crime", "Thriller"]),
  seed("s4", "Fargo", ["Crime", "Drama"], "tv"),
  seed("s5", "Up", ["Animation", "Family"]),
  seed("s6", "Alien", ["Horror", "Science Fiction"]),
];

const near = (id: string, title: string, genres: string[], similarity: number): Neighbor => ({
  id,
  title,
  poster_path: `/${id}.jpg`,
  genres,
  similarity,
});

const NEIGHBORS: Record<string, Neighbor[]> = {
  s1: [near("n1", "Contact", ["Science Fiction", "Drama"], 0.9), near("n2", "Interstellar", ["Adventure"], 0.8)],
  s2: [near("n3", "1899", ["Mystery"], 0.85)],
};

/** Imports the builder fresh, so the stored pick and save lists are read again. */
async function renderBuilder({ seeds = SEEDS, neighbors = NEIGHBORS } = {}) {
  vi.resetModules();
  const { TasteBuilder } = await import("./taste-builder");
  return render(<TasteBuilder seeds={seeds} neighbors={neighbors} />);
}

const pickButton = (title: string) =>
  within(screen.getByRole("list", { name: "Titles to pick from" })).getByRole("button", { name: title });

beforeEach(() => {
  localStorage.clear();
  track.mockClear();
});

describe("TasteBuilder", () => {
  it("builds a profile from a pick and counts the pick with its position", async () => {
    await renderBuilder();
    expect(screen.getByText("0 of 3 picked")).toBeInTheDocument();
    expect(screen.queryByRole("region", { name: "Your taste so far" })).not.toBeInTheDocument();
    expect(screen.queryByRole("link", { name: /see your matches/i })).not.toBeInTheDocument();

    fireEvent.click(pickButton("Arrival"));

    expect(pickButton("Arrival")).toHaveAttribute("aria-pressed", "true");
    expect(screen.getByText("1 of 3 picked")).toBeInTheDocument();
    const profile = screen.getByRole("region", { name: "Your taste so far" });
    expect(within(profile).getByText("Sci-fi and drama films, mostly from the 2010s.")).toBeInTheDocument();
    expect(within(profile).getByText("Contact")).toBeInTheDocument();
    expect(within(profile).getAllByText("Because you picked Arrival")).toHaveLength(2);
    expect(track).toHaveBeenCalledWith({ name: "taste_pick", surface: "home:taste", position: 0 });
  });

  it("does not count removing a pick", async () => {
    await renderBuilder();
    fireEvent.click(pickButton("Dark"));
    fireEvent.click(pickButton("Dark"));
    expect(track).toHaveBeenCalledTimes(1);
    expect(pickButton("Dark")).toHaveAttribute("aria-pressed", "false");
  });

  it("keeps picks for the next visit", async () => {
    const { unmount } = await renderBuilder();
    fireEvent.click(pickButton("Dark"));
    unmount();
    await renderBuilder();
    expect(pickButton("Dark")).toHaveAttribute("aria-pressed", "true");
  });

  it("asks for more picks until three, then stops at five", async () => {
    await renderBuilder();
    fireEvent.click(pickButton("Arrival"));
    expect(screen.getByText(/Pick 2 more for better matches\./)).toBeInTheDocument();
    fireEvent.click(pickButton("Dark"));
    fireEvent.click(pickButton("Heat"));
    expect(screen.getByText("Profile ready")).toBeInTheDocument();
    expect(screen.queryByText(/Pick \d more/)).not.toBeInTheDocument();
    fireEvent.click(pickButton("Fargo"));
    fireEvent.click(pickButton("Up"));
    expect(pickButton("Alien")).toBeDisabled();
    expect(pickButton("Up")).toBeEnabled();
    fireEvent.click(pickButton("Up"));
    expect(pickButton("Up")).toHaveAttribute("aria-pressed", "false");
    expect(pickButton("Alien")).toBeEnabled();
  });

  it("ignores stored picks that are no longer offered", async () => {
    localStorage.setItem("cinematch:taste", JSON.stringify(["gone-1", "gone-2", "gone-3", "gone-4", "gone-5"]));
    await renderBuilder();
    expect(screen.getByText("0 of 3 picked")).toBeInTheDocument();
    fireEvent.click(pickButton("Arrival"));
    expect(pickButton("Arrival")).toHaveAttribute("aria-pressed", "true");
    expect(JSON.parse(localStorage.getItem("cinematch:taste") ?? "[]")).toEqual(["s1"]);
  });

  const TWELVE_SEEDS = [
    ...SEEDS,
    seed("s7", "Coco", ["Animation", "Family"]),
    seed("s8", "Ran", ["Drama"]),
    seed("s9", "Jaws", ["Thriller"]),
    seed("s10", "Rocky", ["Drama"]),
    seed("s11", "Ikiru", ["Drama"]),
    seed("s12", "Brazil", ["Comedy"]),
  ];
  const seedItem = (title: string) => pickButton(title).closest("li");

  it("hides the last six seeds on phones until asked, then focuses the first one shown", async () => {
    await renderBuilder({ seeds: TWELVE_SEEDS });
    expect(seedItem("Alien")).not.toHaveClass("max-sm:hidden");
    expect(seedItem("Coco")).toHaveClass("max-sm:hidden");
    expect(seedItem("Brazil")).toHaveClass("max-sm:hidden");
    const showMore = screen.getByRole("button", { name: "Show 6 more" });
    expect(showMore).toHaveClass("sm:hidden");

    fireEvent.click(showMore);

    expect(seedItem("Coco")).not.toHaveClass("max-sm:hidden");
    expect(seedItem("Brazil")).not.toHaveClass("max-sm:hidden");
    expect(screen.queryByRole("button", { name: /^show \d+ more$/i })).not.toBeInTheDocument();
    expect(document.activeElement).toBe(pickButton("Coco"));
  });

  it("focuses the list when the seeds it shows are disabled by the five-pick cap", async () => {
    await renderBuilder({ seeds: TWELVE_SEEDS });
    for (const title of ["Arrival", "Dark", "Heat", "Fargo", "Up"]) fireEvent.click(pickButton(title));

    fireEvent.click(screen.getByRole("button", { name: "Show 6 more" }));

    expect(pickButton("Coco")).toBeDisabled();
    expect(document.activeElement).toBe(screen.getByRole("list", { name: "Titles to pick from" }));
  });

  it("shows every seed when a stored pick is in the hidden rows, and keeps them after unpicking it", async () => {
    localStorage.setItem("cinematch:taste", JSON.stringify(["s9"]));
    await renderBuilder({ seeds: TWELVE_SEEDS });
    expect(seedItem("Jaws")).not.toHaveClass("max-sm:hidden");
    expect(seedItem("Brazil")).not.toHaveClass("max-sm:hidden");
    expect(screen.queryByRole("button", { name: /^show \d+ more$/i })).not.toBeInTheDocument();

    fireEvent.click(pickButton("Jaws"));

    expect(pickButton("Jaws")).toHaveAttribute("aria-pressed", "false");
    expect(seedItem("Jaws")).not.toHaveClass("max-sm:hidden");
    expect(screen.queryByRole("button", { name: /^show \d+ more$/i })).not.toBeInTheDocument();
  });

  it("has no show-more button with six seeds", async () => {
    await renderBuilder();
    expect(screen.queryByRole("button", { name: /^show \d+ more$/i })).not.toBeInTheDocument();
  });

  it("shows at most six recommendations", async () => {
    const many = Array.from({ length: 8 }, (_, i) => near(`m${i}`, `Title ${i}`, ["Drama"], 0.9 - i / 100));
    await renderBuilder({ neighbors: { s1: many } });
    fireEvent.click(pickButton("Arrival"));
    const picks = screen.getByRole("list", { name: "Recommended for you" });
    expect(within(picks).getAllByRole("listitem")).toHaveLength(6);
  });

  it("shows the jump link only while the profile is below the screen", async () => {
    const original = globalThis.IntersectionObserver;
    const watchers: { target: Element; callback: IntersectionObserverCallback }[] = [];
    class WatchingObserver {
      constructor(private readonly callback: IntersectionObserverCallback) {}
      observe(target: Element) {
        watchers.push({ target, callback: this.callback });
      }
      unobserve() {}
      disconnect() {}
      takeRecords() {
        return [];
      }
    }
    vi.stubGlobal("IntersectionObserver", WatchingObserver);
    try {
      await renderBuilder();
      fireEvent.click(pickButton("Arrival"));
      const jumpLink = () => screen.queryByRole("link", { name: /see your matches/i });
      expect(jumpLink()).toBeInTheDocument();

      const profile = screen.getByRole("region", { name: "Your taste so far" });
      const report = (isIntersecting: boolean, top: number) =>
        act(() =>
          watchers
            .find((entry) => entry.target === profile)
            ?.callback(
              [{ isIntersecting, boundingClientRect: { top } } as IntersectionObserverEntry],
              {} as IntersectionObserver,
            ),
        );
      report(true, 200);
      expect(jumpLink()).not.toBeInTheDocument();
      report(false, -900);
      expect(jumpLink()).not.toBeInTheDocument();
      report(false, 1200);
      expect(jumpLink()).toBeInTheDocument();

      // A batch can hold several entries for the profile; the last one is current.
      act(() =>
        watchers
          .find((entry) => entry.target === profile)
          ?.callback(
            [
              { isIntersecting: false, boundingClientRect: { top: 1200 } } as IntersectionObserverEntry,
              { isIntersecting: true, boundingClientRect: { top: 200 } } as IntersectionObserverEntry,
            ],
            {} as IntersectionObserver,
          ),
      );
      expect(jumpLink()).not.toBeInTheDocument();
    } finally {
      vi.stubGlobal("IntersectionObserver", original);
    }
  });

  it("keeps a muted trait's chip after more picks push it out of the top four", async () => {
    await renderBuilder();
    fireEvent.click(pickButton("Heat"));
    const profile = screen.getByRole("region", { name: "Your taste so far" });
    fireEvent.click(within(profile).getByRole("button", { name: "thriller" }));
    for (const title of ["Fargo", "Dark", "Arrival"]) fireEvent.click(pickButton(title));

    const chip = within(profile).getByRole("button", { name: "thriller" });
    expect(chip).toHaveAttribute("aria-pressed", "false");
    fireEvent.click(chip);
    expect(within(profile).queryByRole("button", { name: "thriller" })).not.toBeInTheDocument();
    expect(document.activeElement).toBe(within(profile).getByRole("button", { name: "drama" }));
  });

  it("says so when every match is muted", async () => {
    await renderBuilder({ neighbors: { s1: [near("n1", "Contact", ["Science Fiction", "Drama"], 0.9)] } });
    fireEvent.click(pickButton("Arrival"));
    const profile = screen.getByRole("region", { name: "Your taste so far" });
    fireEvent.click(within(profile).getByRole("button", { name: "sci-fi" }));
    expect(within(profile).queryByRole("list", { name: "Recommended for you" })).not.toBeInTheDocument();
    expect(within(profile).getByText(/No matches left/)).toBeInTheDocument();
  });

  it("says so when the picks have no neighbors and nothing is muted", async () => {
    await renderBuilder({ neighbors: {} });
    fireEvent.click(pickButton("Heat"));
    expect(screen.getByText("No matches for these picks yet. Try changing one.")).toBeInTheDocument();
  });

  it("explains an empty title list", async () => {
    await renderBuilder({ seeds: [] });
    expect(screen.getByRole("heading", { level: 1, name: "Titles did not load." })).toBeInTheDocument();
    expect(screen.queryByRole("list", { name: "Titles to pick from" })).not.toBeInTheDocument();
  });

  it("drops titles with a muted trait and counts the mute once", async () => {
    await renderBuilder();
    fireEvent.click(pickButton("Arrival"));
    const profile = screen.getByRole("region", { name: "Your taste so far" });

    const trait = within(profile).getByRole("button", { name: "sci-fi" });
    expect(trait).toHaveAttribute("aria-pressed", "true");
    fireEvent.click(trait);
    expect(trait).toHaveAttribute("aria-pressed", "false");
    expect(within(profile).queryByText("Contact")).not.toBeInTheDocument();
    expect(within(profile).getByText("Interstellar")).toBeInTheDocument();
    expect(track).toHaveBeenCalledWith({ name: "dismiss", surface: "home:taste", detail: "sci-fi" });

    fireEvent.click(within(profile).getByRole("button", { name: "sci-fi" }));
    expect(within(profile).getByText("Contact")).toBeInTheDocument();
    expect(track.mock.calls.filter(([event]) => event.name === "dismiss")).toHaveLength(1);
  });

  it("counts an opened pick with its position and a save only when added", async () => {
    await renderBuilder();
    fireEvent.click(pickButton("Arrival"));
    const picks = screen.getByRole("list", { name: "Recommended for you" });

    fireEvent.click(within(picks).getAllByRole("link")[1] as HTMLElement);
    expect(track).toHaveBeenCalledWith({ name: "open", surface: "home:taste-picks", position: 1 });

    const save = within(picks).getByRole("button", { name: "Save Contact" });
    fireEvent.click(save);
    expect(save).toHaveAttribute("aria-pressed", "true");
    expect(JSON.parse(localStorage.getItem("cinematch:saved") ?? "[]")).toEqual(["n1"]);
    const savedList = screen.getByRole("list", { name: "Saved for later" });
    fireEvent.click(within(savedList).getByRole("link", { name: "Contact" }));
    expect(track).toHaveBeenCalledWith({ name: "open", surface: "home:saved", position: 0 });

    fireEvent.click(save);
    expect(save).toHaveAttribute("aria-pressed", "false");
    expect(screen.queryByRole("list", { name: "Saved for later" })).not.toBeInTheDocument();
    expect(track.mock.calls.filter(([event]) => event.name === "save")).toEqual([
      [{ name: "save", surface: "home:taste-picks" }],
    ]);

    fireEvent.click(save);
    fireEvent.click(screen.getByRole("button", { name: "Remove Contact from saved" }));
    expect(save).toHaveAttribute("aria-pressed", "false");
    expect(JSON.parse(localStorage.getItem("cinematch:saved") ?? "[]")).toEqual([]);
  });

  it("lists saves newest first, from every neighbor list, and keeps ones this page cannot show", async () => {
    localStorage.setItem("cinematch:saved", JSON.stringify(["from-older-page"]));
    await renderBuilder();
    fireEvent.click(pickButton("Arrival"));
    const profile = screen.getByRole("region", { name: "Your taste so far" });
    fireEvent.click(screen.getByRole("button", { name: "Save Contact" }));
    fireEvent.click(screen.getByRole("button", { name: "Save Interstellar" }));

    // Muting sci-fi hides Contact from the recommendations; it stays saved.
    fireEvent.click(within(profile).getByRole("button", { name: "sci-fi" }));
    const savedList = screen.getByRole("list", { name: "Saved for later" });
    expect(
      within(savedList)
        .getAllByRole("link")
        .map((link) => link.textContent),
    ).toEqual(["Interstellar", "Contact"]);
    fireEvent.click(within(savedList).getByRole("link", { name: "Contact" }));
    expect(track).toHaveBeenCalledWith({ name: "open", surface: "home:saved", position: 1 });
    expect(JSON.parse(localStorage.getItem("cinematch:saved") ?? "[]")).toEqual(["n2", "n1", "from-older-page"]);
  });

  it("moves focus to the next saved title, then to the profile heading, as saves are removed", async () => {
    await renderBuilder();
    fireEvent.click(pickButton("Arrival"));
    fireEvent.click(screen.getByRole("button", { name: "Save Contact" }));
    fireEvent.click(screen.getByRole("button", { name: "Save Interstellar" }));

    // Removing the last row focuses the row above it.
    fireEvent.click(screen.getByRole("button", { name: "Remove Contact from saved" }));
    expect(document.activeElement).toBe(screen.getByRole("button", { name: "Remove Interstellar from saved" }));
    fireEvent.click(screen.getByRole("button", { name: "Remove Interstellar from saved" }));
    expect(document.activeElement).toBe(screen.getByRole("heading", { name: "Your taste so far" }));
  });
});
