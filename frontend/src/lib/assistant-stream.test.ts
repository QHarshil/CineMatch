import { afterEach, describe, expect, it, vi } from "vitest";
import { readAssistantStream, splitEvents, streamAssistant, toAssistantEvent } from "./assistant-stream";

function streamOf(chunks: string[]): ReadableStream<Uint8Array> {
  const encoder = new TextEncoder();
  return new ReadableStream({
    start(controller) {
      for (const chunk of chunks) controller.enqueue(encoder.encode(chunk));
      controller.close();
    },
  });
}

const movie = { id: "m1", title: "Oldboy", genres: [], release_year: 2003 };

describe("splitEvents", () => {
  it("returns complete events and keeps the unfinished tail", () => {
    const { events, rest } = splitEvents('event: start\ndata: {"model":"m"}\n\nevent: mess');
    expect(events).toEqual([{ event: "start", data: '{"model":"m"}' }]);
    expect(rest).toBe("event: mess");
  });

  it("handles CRLF line endings", () => {
    const { events } = splitEvents('event: message\r\ndata: {"text":"hi"}\r\n\r\n');
    expect(events).toEqual([{ event: "message", data: '{"text":"hi"}' }]);
  });
});

describe("toAssistantEvent", () => {
  it.each([
    ["unknown event types", { event: "debug", data: "{}" }],
    ["invalid JSON", { event: "message", data: "{" }],
    ["missing fields", { event: "tool_call", data: '{"id":"c1"}' }],
    ["picks without movie ids", { event: "picks", data: '{"message":"m","dropped":0,"picks":[{"reason":"r"}]}' }],
  ])("rejects %s", (_name, raw) => {
    expect(toAssistantEvent(raw)).toBeNull();
  });

  it("accepts a valid picks event", () => {
    const data = JSON.stringify({
      message: "Two picks",
      dropped: 1,
      picks: [{ movie, reason: "r", source: "search_catalog" }],
    });
    const event = toAssistantEvent({ event: "picks", data });
    expect(event?.type).toBe("picks");
  });

  it("rejects event names inherited from Object", () => {
    expect(toAssistantEvent({ event: "constructor", data: "{}" })).toBeNull();
  });
});

describe("toAssistantEvent preference", () => {
  const preference = {
    id: "8f14e45f-ceea-4e8b-9d1a-2b0c6c1d0a11",
    facet: "genre",
    value: "horror",
    label: "horror",
    polarity: "avoid",
    strength: "strong",
    scope: "saved",
    source: "stated",
    status: "created",
  };
  const raw = (fields: Record<string, unknown>) => ({ event: "preference", data: JSON.stringify(fields) });

  it("accepts a genre preference", () => {
    expect(toAssistantEvent(raw(preference))).toEqual({ type: "preference", data: preference });
  });

  it("accepts a title preference with movie_id and no value", () => {
    const title = { ...preference, facet: "title", value: undefined, movie_id: "m1", label: '"Oldboy"' };
    expect(toAssistantEvent(raw(title))?.type).toBe("preference");
  });

  it.each([
    ["an unknown polarity", { polarity: "love" }],
    ["an unknown strength", { strength: "very" }],
    ["the database scope name", { scope: "persistent" }],
    ["an unknown source", { source: "model" }],
    ["the limit status, which never streams", { status: "limit" }],
    ["a missing label", { label: undefined }],
    ["a numeric value", { value: 7 }],
    ["a non-string movie_id", { movie_id: ["m1"] }],
  ])("rejects %s", (_name, change) => {
    expect(toAssistantEvent(raw({ ...preference, ...change }))).toBeNull();
  });
});

describe("toAssistantEvent clarify", () => {
  const clarify = {
    facet: "media_type",
    question: "Films or series?",
    options: [
      { value: "movie", label: "Films" },
      { value: "tv", label: "Series" },
    ],
  };
  const raw = (fields: Record<string, unknown>) => ({ event: "clarify", data: JSON.stringify(fields) });

  it("accepts a question with options", () => {
    expect(toAssistantEvent(raw(clarify))).toEqual({ type: "clarify", data: clarify });
  });

  it.each([
    ["a missing question", { question: undefined }],
    ["options that are not a list", { options: { value: "tv", label: "Series" } }],
    ["an option without a label", { options: [{ value: "tv" }] }],
    ["an option with a numeric value", { options: [{ value: 1, label: "Series" }] }],
  ])("rejects %s", (_name, change) => {
    expect(toAssistantEvent(raw({ ...clarify, ...change }))).toBeNull();
  });
});

describe("streamAssistant", () => {
  afterEach(() => vi.unstubAllGlobals());

  async function sentBody(conversationId?: string): Promise<unknown> {
    const fetchMock = vi.fn(async () => new Response("", { status: 200 }));
    vi.stubGlobal("fetch", fetchMock);
    const turns = [{ role: "user" as const, content: "no horror" }];
    const events = [];
    for await (const event of streamAssistant({ apiBase: "http://api", token: "t", turns, conversationId })) {
      events.push(event);
    }
    expect(events).toEqual([]);
    const init = (fetchMock.mock.calls[0] as unknown[])[1] as RequestInit;
    return JSON.parse(String(init.body));
  }

  it("sends the conversation ID with the messages", async () => {
    expect(await sentBody("6f9619ff-8b86-4d11-b42d-00c04fc964ff")).toEqual({
      messages: [{ role: "user", content: "no horror" }],
      conversation_id: "6f9619ff-8b86-4d11-b42d-00c04fc964ff",
    });
  });

  it("leaves the field out without one, as the eval runner sends", async () => {
    expect(await sentBody()).toEqual({ messages: [{ role: "user", content: "no horror" }] });
  });
});

describe("readAssistantStream", () => {
  it("yields events split across arbitrary chunk boundaries", async () => {
    const body = [
      'event: start\ndata: {"model":"qwen3:8b","prompt_version":"assistant-v1"}\n\n',
      'event: tool_call\ndata: {"id":"c1","tool":"search_catalog","lab',
      'el":"Searching","args":{}}\n\nevent: tool_result\ndata: {"id":"c1","tool":"search_catalog","count":8,"latency_ms":90}\n',
      '\nevent: done\ndata: {"run_id":"r1","status":"picks","model":"m","usage":{"input_tokens":1,"output_tokens":1},"latency_ms":900,"remaining_today":3}',
    ];
    const types: string[] = [];
    for await (const event of readAssistantStream(streamOf(body))) types.push(event.type);
    expect(types).toEqual(["start", "tool_call", "tool_result", "done"]);
  });
});
