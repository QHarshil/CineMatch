import { act, renderHook } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { track } from "@/lib/telemetry";
import { arrival } from "@/test/fixtures";
import { useAssistant } from "./use-assistant";

vi.mock("@/lib/telemetry", () => ({ track: vi.fn() }));

const UUID = /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/;

const picksEvent = `event: picks\ndata: ${JSON.stringify({
  message: "Two picks",
  picks: [arrival, arrival].map((movie) => ({ movie, reason: "slow first contact", source: "search_titles" })),
  dropped: 0,
})}\n\n`;

const doneEvent =
  'event: done\ndata: {"run_id":"r1","status":"answered","model":"m","usage":{"input_tokens":1,"output_tokens":1},"latency_ms":5,"remaining_today":3}\n\n';

/** Answers the quota read and every run, and keeps each run's request body. */
function stubApi(stream = doneEvent): Record<string, unknown>[] {
  const runBodies: Record<string, unknown>[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn(async (url: string, init?: RequestInit) => {
      if (url.endsWith("/assistant/usage")) {
        return Response.json({ used: 0, limit: 8, remaining: 8, resets_at: "", model_available: true });
      }
      runBodies.push(JSON.parse(String(init?.body)));
      return new Response(stream, { headers: { "Content-Type": "text/event-stream" } });
    }),
  );
  return runBodies;
}

describe("useAssistant", () => {
  afterEach(() => vi.unstubAllGlobals());

  it("sends one conversation ID through a chat and a new one after New chat", async () => {
    const runBodies = stubApi();
    const { result } = renderHook(() => useAssistant("token"));
    const firstChat = result.current.conversationId;
    expect(firstChat).toMatch(UUID);

    await act(() => result.current.send("no horror tonight"));
    await act(() => result.current.send("a series, then"));
    act(() => result.current.reset());
    const secondChat = result.current.conversationId;
    await act(() => result.current.send("something light"));

    expect(secondChat).toMatch(UUID);
    expect(secondChat).not.toBe(firstChat);
    expect(runBodies.map((body) => body.conversation_id)).toEqual([firstChat, firstChat, secondChat]);
    expect(result.current.exchanges.map((ex) => ex.prompt)).toEqual(["something light"]);
  });

  it("counts each finished run with its status and the number of picks shown", async () => {
    stubApi(picksEvent + doneEvent);
    const { result } = renderHook(() => useAssistant("token"));

    await act(() => result.current.send("first contact, slow"));

    expect(track).toHaveBeenCalledExactlyOnceWith({ name: "assistant", detail: "answered", count: 2 });
  });
});
