import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import { arrival } from "@/test/fixtures";
import { toggleInteraction } from "@/lib/api";
import { applyEvent, newExchange, type Exchange } from "@/lib/assistant-session";
import { track } from "@/lib/telemetry";
import { ExchangeView } from "./exchange-view";

vi.mock("@/components/toast", () => ({ useToast: () => ({ showToast: vi.fn() }) }));
vi.mock("@/lib/telemetry", () => ({ track: vi.fn() }));
vi.mock("@/lib/api", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/lib/api")>()),
  toggleInteraction: vi.fn(),
}));

const finished: Exchange = {
  ...newExchange("e1", "A slow-burn sci-fi that makes me think"),
  status: "picks",
  model: "qwen3:8b",
  message: "Two patient first-contact films.",
  steps: [
    {
      id: "c1",
      tool: "search_catalog",
      label: 'Searching for "slow-burn sci-fi"',
      args: {},
      status: "done",
      count: 8,
      latencyMs: 140,
    },
  ],
  picks: [
    { movie: arrival, reason: "A linguist decodes an alien language.", similarity: 0.54, source: "search_catalog" },
  ],
  dropped: 1,
  run: {
    run_id: "r1",
    status: "picks",
    model: "qwen3:8b",
    usage: { input_tokens: 5000, output_tokens: 200 },
    latency_ms: 9400,
    remaining_today: 6,
  },
};

describe("ExchangeView", () => {
  it("shows the tool steps, grounded picks, and run summary", () => {
    render(<ExchangeView exchange={finished} token="t" />);

    expect(screen.getByText('Searching for "slow-burn sci-fi"')).toBeInTheDocument();
    expect(screen.getByText("8 results · 140 ms")).toBeInTheDocument();
    expect(screen.getByRole("heading", { name: "Arrival" })).toBeInTheDocument();
    expect(screen.getByText("Strong match")).toBeInTheDocument();
    expect(screen.getByText(/1 grounded pick, 1 ungrounded blocked/)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Like Arrival" })).toBeInTheDocument();
  });

  it("counts opening a pick", () => {
    render(<ExchangeView exchange={finished} token="t" />);
    fireEvent.click(screen.getByRole("link", { name: "Arrival" }));
    expect(track).toHaveBeenCalledWith({ name: "open", surface: "assistant", position: 0 });
  });

  it.each([
    ["added", [{ name: "like", surface: "assistant" }]],
    ["removed", []],
  ])("counts a like on a pick only when it is %s", async (action, expected) => {
    vi.mocked(toggleInteraction).mockResolvedValue({ action } as Awaited<ReturnType<typeof toggleInteraction>>);
    render(<ExchangeView exchange={finished} token="t" />);
    fireEvent.click(screen.getByRole("button", { name: "Like Arrival" }));
    await waitFor(() => expect(toggleInteraction).toHaveBeenCalledWith("t", arrival.id, "like"));
    await waitFor(() => expect(screen.getByRole("button", { name: "Like Arrival" })).toBeEnabled());
    expect(vi.mocked(track).mock.calls.map(([event]) => event)).toEqual(expected);
  });

  it("explains a daily-limit error without offering a retry", () => {
    const limited: Exchange = {
      ...newExchange("e2", "one more"),
      status: "failed",
      error: { message: "daily limit of 8 assistant requests reached", status: 429, resetsAt: "2026-09-29T00:00:00Z" },
    };
    render(<ExchangeView exchange={limited} onRetry={vi.fn()} />);

    expect(screen.getByRole("alert")).toHaveTextContent(/daily limit of 8/);
    expect(screen.queryByRole("button", { name: /retry/i })).not.toBeInTheDocument();
  });

  it("shows an error the stream reported and offers a retry", () => {
    const timedOut: Exchange = {
      ...newExchange("e3", "a heist film"),
      status: "error",
      error: { message: "The assistant took too long. Please try again." },
    };
    render(<ExchangeView exchange={timedOut} onRetry={vi.fn()} />);

    expect(screen.getByRole("alert")).toHaveTextContent(/took too long/);
    expect(screen.getByRole("button", { name: /retry/i })).toBeInTheDocument();
  });

  const asked: Exchange = applyEvent(
    applyEvent(newExchange("e4", "something tense"), {
      type: "clarify",
      data: {
        facet: "media_type",
        question: "Films or series?",
        options: [
          { value: "movie", label: "Films" },
          { value: "tv", label: "Series" },
        ],
      },
    }),
    { type: "message", data: { text: "Films or series?" } },
  );

  it("shows the question once, with answers that send their label", () => {
    const onAnswer = vi.fn();
    render(<ExchangeView exchange={{ ...asked, status: "answered" }} onAnswer={onAnswer} canAnswer />);

    expect(screen.getAllByText("Films or series?")).toHaveLength(1);
    const answers = within(screen.getByRole("list", { name: "Answers" })).getAllByRole("button");
    expect(answers.map((b) => b.textContent)).toEqual(["Films", "Series"]);

    fireEvent.click(screen.getByRole("button", { name: "Series" }));
    expect(onAnswer).toHaveBeenCalledWith("Series");
  });

  it("disables the answers once the question is not the latest turn or a run streams", () => {
    const onAnswer = vi.fn();
    render(<ExchangeView exchange={{ ...asked, status: "answered" }} onAnswer={onAnswer} canAnswer={false} />);

    const series = screen.getByRole("button", { name: "Series" });
    expect(series).toBeDisabled();
    fireEvent.click(series);
    expect(onAnswer).not.toHaveBeenCalled();
  });
});
