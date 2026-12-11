import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import { ToastProvider } from "@/components/toast";
import { fetchInteractionState, submitRating, toggleInteraction } from "@/lib/api";
import { track } from "@/lib/telemetry";
import { InteractionButtons } from "./interaction-buttons";

vi.mock("@/lib/telemetry", () => ({ track: vi.fn() }));
const auth = vi.hoisted(() => ({ session: { access_token: "token" } }));
vi.mock("@/lib/auth-context", () => ({ useAuth: () => auth }));
vi.mock("@/lib/api", () => ({
  fetchInteractionState: vi.fn(async () => ({ interactions: [], rating: 7 })),
  toggleInteraction: vi.fn(),
  submitRating: vi.fn(async () => undefined),
  RateLimitError: class extends Error {},
}));

async function renderButtons() {
  render(
    <ToastProvider>
      <InteractionButtons movieId="m1" />
    </ToastProvider>,
  );
  await waitFor(() => expect(fetchInteractionState).toHaveBeenCalled());
  return screen.findByRole("button", { name: "Rate 7 out of 10" });
}

describe("InteractionButtons", () => {
  it.each([
    ["added", [{ name: "like", surface: "title" }]],
    ["removed", []],
  ])("counts a like only when it is %s", async (action, expected) => {
    vi.mocked(toggleInteraction).mockResolvedValue({ action } as Awaited<ReturnType<typeof toggleInteraction>>);
    await renderButtons();
    fireEvent.click(screen.getByRole("button", { name: "Like" }));
    await waitFor(() => expect(toggleInteraction).toHaveBeenCalledWith("token", "m1", "like"));
    expect(vi.mocked(track).mock.calls.map(([event]) => event)).toEqual(expected);
  });

  it("counts a new rating and not a cleared one", async () => {
    const current = await renderButtons();
    expect(current).toHaveAttribute("aria-pressed", "true");

    fireEvent.click(screen.getByRole("button", { name: "Rate 9 out of 10" }));
    expect(await screen.findByText("9/10")).toBeInTheDocument();
    expect(track).toHaveBeenCalledWith({ name: "rate", surface: "title", count: 9 });

    vi.mocked(track).mockClear();
    fireEvent.click(screen.getByRole("button", { name: "Rate 9 out of 10" }));
    await waitFor(() => expect(submitRating).toHaveBeenLastCalledWith("token", "m1", 0));
    expect(track).not.toHaveBeenCalled();
  });
});
