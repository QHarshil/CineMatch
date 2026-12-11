import { fireEvent, render, screen, within } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import { SNAPSHOT } from "@/test/fixtures";
import { DailyTrendChart, niceCeiling } from "./daily-trend-chart";

const snapshotRef: { current: unknown } = { current: null };

vi.mock("@/lib/product-metrics", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/lib/product-metrics")>()),
  fetchProductSnapshot: async () => snapshotRef.current,
}));

async function renderProductPage(snapshot: unknown) {
  snapshotRef.current = snapshot;
  const { default: ProductPage } = await import("./page");
  render(await ProductPage());
}

describe("ProductPage", () => {
  it("leads with the north star and its change against the week before", async () => {
    await renderProductPage(SNAPSHOT);

    const northStar = screen.getByRole("region", { name: /weekly discoveries, dec 4 to dec 10/i });
    expect(within(northStar).getByText("24")).toBeInTheDocument();
    expect(within(northStar).getByText("+8 (+50%) vs the week before")).toBeInTheDocument();
  });

  it("shows the inputs, the surfaces and the data-quality note", async () => {
    await renderProductPage(SNAPSHOT);

    const tiles = within(screen.getByText("Zero-result searches", { selector: "dt" }).closest("dl") as HTMLElement);
    expect(tiles.getByText("Visitor-days").nextElementSibling).toHaveTextContent("200");
    expect(tiles.getByText("Opened a title").nextElementSibling).toHaveTextContent("45%");
    expect(tiles.getByText("Discovery rate").nextElementSibling).toHaveTextContent("12%");
    expect(tiles.getByText("Zero-result searches").nextElementSibling).toHaveTextContent("8%");
    expect(screen.getByText("Home, taste matches")).toBeInTheDocument();
    expect(screen.getByText("Search results")).toBeInTheDocument();
    expect(screen.getByText(/today so far: 5 visitors, 1 discovery\./i)).toBeInTheDocument();
    expect(screen.getByText(/^updated .* utc\. automated traffic left out: 25% of events\.$/i)).toBeInTheDocument();
  });

  it("drops the automated-traffic note when last week had no events", async () => {
    await renderProductPage({ ...SNAPSHOT, automatedShare: null });

    expect(screen.getByText(/^updated .* utc\.$/i)).toBeInTheDocument();
    expect(screen.queryByText(/automated traffic/i)).not.toBeInTheDocument();
  });

  it("keeps today's partial day out of the chart and its table", async () => {
    await renderProductPage(SNAPSHOT);

    const table = screen.getByRole("table", { name: "Visitors and discoveries per day" });
    expect(within(table).queryByText("Dec 11")).not.toBeInTheDocument();
    expect(within(table).getByText("Dec 10")).toBeInTheDocument();
  });

  it("explains that counting has started before the first snapshot", async () => {
    await renderProductPage(null);

    expect(screen.getByText(/the first numbers appear after the next hourly refresh/i)).toBeInTheDocument();
    expect(screen.getByRole("heading", { name: "Definitions" })).toBeInTheDocument();
    expect(screen.getByRole("heading", { name: "How visits and discoveries are counted" })).toBeInTheDocument();
  });

  it("lets a visitor stop being counted", async () => {
    localStorage.clear();
    await renderProductPage(null);

    fireEvent.click(screen.getByRole("button", { name: "Stop counting me" }));
    expect(localStorage.getItem("cinematch:no-count")).toBe("1");
    expect(screen.getByText("This browser is not counted.")).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Count me again" }));
    expect(localStorage.getItem("cinematch:no-count")).toBeNull();
  });

  it("offers no toggle when the browser already asks not to be tracked", async () => {
    Object.defineProperty(navigator, "globalPrivacyControl", { value: true, configurable: true });
    await renderProductPage(null);

    expect(screen.getByText(/sends global privacy control or do not track, so it is not counted/i)).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Stop counting me" })).not.toBeInTheDocument();
    Object.defineProperty(navigator, "globalPrivacyControl", { value: undefined, configurable: true });
  });
});

describe("DailyTrendChart", () => {
  it("scales the axis to whichever series is higher", () => {
    const { container } = render(
      <DailyTrendChart
        days={[
          { day: "2026-12-09", visitors: 3, discoverers: 1 },
          { day: "2026-12-10", visitors: 4, discoverers: 6 },
        ]}
      />,
    );
    const ticks = [...container.querySelectorAll("text")].map((label) => label.textContent);
    expect(ticks).toContain("10");
  });
});

describe("niceCeiling", () => {
  it.each([
    [0, 1],
    [1, 1],
    [7, 10],
    [12, 20],
    [40, 50],
    [500, 500],
    [501, 1000],
  ])("rounds %i up to %i", (value, expected) => {
    expect(niceCeiling(value)).toBe(expected);
  });
});
