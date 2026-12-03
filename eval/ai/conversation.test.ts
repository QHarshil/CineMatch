import assert from "node:assert/strict";
import { describe, it } from "node:test";
import type { AssistantEvent, AssistantPick, ChatTurn, PreferenceEvent } from "../../frontend/src/lib/assistant-stream.ts";
import { newExchange, type Exchange } from "../../frontend/src/lib/assistant-session.ts";
import type { Movie } from "../../frontend/src/types/movie.ts";
import {
  CASES,
  answerFor,
  evaluateTurn,
  expectationFor,
  forgetIds,
  matchesFacet,
  planTurn,
  runConversationCase,
  turnPickViolations,
  type CaseDeps,
  type ConversationCase,
} from "./conversation.eval.ts";
import type { ActiveFacet } from "./harness.ts";

function facetRow(overrides: Partial<ActiveFacet> = {}): ActiveFacet {
  return { id: "f-1", facet: "genre", value: "horror", polarity: "avoid", strength: "strong", scope: "saved", conversation_id: null, ...overrides };
}

function pick(title: string, overrides: Partial<Movie> = {}): AssistantPick {
  const movie: Movie = {
    id: `m-${title}`,
    tmdb_id: 1,
    title,
    overview: "",
    genres: ["Thriller"],
    release_year: 2020,
    poster_path: "",
    vote_average: 7,
    popularity: 10,
    runtime: 110,
    media_type: "movie",
    original_language: "en",
    ...overrides,
  };
  return { movie, reason: "fits", source: "search_catalog" };
}

function finished(prompt: string, overrides: Partial<Exchange> = {}): Exchange {
  return { ...newExchange(`ex-${prompt}`, prompt), status: "picks", ...overrides };
}

function preferenceEvent(id: string, value: string): PreferenceEvent {
  return { id, facet: "genre", value, label: value, polarity: "avoid", strength: "strong", scope: "saved", source: "stated", status: "created" };
}

const done = (status: "picks" | "answered" = "picks"): AssistantEvent => ({
  type: "done",
  data: { run_id: "run", status, model: "fake-model", usage: { input_tokens: 10, output_tokens: 5 }, latency_ms: 42, remaining_today: 9 },
});

const picksEvent = (message: string, picks: AssistantPick[]): AssistantEvent => ({ type: "picks", data: { message, picks, dropped: 0 } });

/** Fakes every outside call and logs them in order. */
function fakeDeps(runs: AssistantEvent[][], facetReads: ActiveFacet[][] = []) {
  const log: string[] = [];
  const requests: Array<{ turns: ChatTurn[]; conversationId: string }> = [];
  let conversations = 0;
  let run = 0;
  const deps: CaseDeps = {
    clearPreferences: async () => {
      log.push("clear");
    },
    stream: (turns, conversationId) => {
      requests.push({ turns, conversationId });
      log.push("run");
      const events = runs[run++] ?? [];
      return (async function* () {
        yield* events;
      })();
    },
    activeFacets: async () => {
      log.push("facets");
      return facetReads.shift() ?? [];
    },
    forget: async (id) => {
      log.push(`forget ${id}`);
      return true;
    },
    beforeRun: async () => {
      log.push("wait");
    },
    newConversationId: () => `conv-${++conversations}`,
  };
  return { deps, log, requests };
}

describe("matchesFacet", () => {
  const ids = ["conv-1", "conv-2"];

  it("matches facet and value, ignoring polarity and scope when unset", () => {
    assert.equal(matchesFacet(facetRow(), { facet: "genre", value: "horror" }, ids), true);
    assert.equal(matchesFacet(facetRow(), { facet: "genre", value: "comedy" }, ids), false);
    assert.equal(matchesFacet(facetRow(), { facet: "language", value: "horror" }, ids), false);
  });

  it("requires polarity and scope when set", () => {
    assert.equal(matchesFacet(facetRow(), { facet: "genre", value: "horror", polarity: "prefer" }, ids), false);
    assert.equal(matchesFacet(facetRow(), { facet: "genre", value: "horror", polarity: "avoid", scope: "saved" }, ids), true);
    assert.equal(matchesFacet(facetRow(), { facet: "genre", value: "horror", scope: "session" }, ids), false);
  });

  it("maps a conversation index to the case's conversation ID", () => {
    const row = facetRow({ scope: "session", conversation_id: "conv-1" });
    assert.equal(matchesFacet(row, { facet: "genre", value: "horror", conversation: 0 }, ids), true);
    assert.equal(matchesFacet(row, { facet: "genre", value: "horror", conversation: 1 }, ids), false);
    assert.equal(matchesFacet(facetRow(), { facet: "genre", value: "horror", conversation: 0 }, ids), false);
  });
});

describe("evaluateTurn", () => {
  it("reports missing and unexpected facets", () => {
    const failures = evaluateTurn(
      {
        facetsPresent: [{ facet: "language", value: "ja", polarity: "prefer" }],
        facetsAbsent: [{ facet: "language", value: "fr", polarity: "prefer" }],
      },
      finished("Actually, Japanese instead of French"),
      [facetRow({ facet: "language", value: "fr", polarity: "prefer" })],
      ["conv-1"],
    );
    assert.deepEqual(failures, ["missing facet prefer language ja", "unexpected facet prefer language fr: prefer saved"]);
  });

  it("passes when the facets match", () => {
    const facets = [facetRow({ facet: "language", value: "ja", polarity: "prefer" }), facetRow({ id: "f-2", facet: "language", value: "fr", polarity: "avoid" })];
    const failures = evaluateTurn(
      { facetsPresent: [{ facet: "language", value: "ja", polarity: "prefer" }], facetsAbsent: [{ facet: "language", value: "fr", polarity: "prefer" }] },
      finished("x"),
      facets,
      [],
    );
    assert.deepEqual(failures, []);
  });

  it("checks status and picks", () => {
    const exchange = finished("x", { status: "answered", picks: [pick("Hereditary", { genres: ["Horror", "Thriller"] }), pick("Se7en")] });
    assert.deepEqual(evaluateTurn({ status: ["picks"], genresNone: ["Horror"] }, exchange, [], []), ["status answered", "Hereditary is Horror"]);
  });

  it("reports only the request failure for a failed run", () => {
    const exchange = finished("x", { status: "failed", error: { message: "Assistant request failed (429)" } });
    assert.deepEqual(evaluateTurn({ status: ["picks"], facetsPresent: [{ facet: "genre", value: "horror" }] }, exchange, [], []), [
      "request failed: Assistant request failed (429)",
    ]);
  });
});

describe("turnPickViolations", () => {
  it("checks the single-turn constraints", () => {
    const p = pick("Shoplifters", { media_type: "movie", original_language: "ja", genres: ["Drama"], runtime: 121, release_year: 2018 });
    assert.deepEqual(turnPickViolations(p, { mediaType: "movie", language: "ja", genresAny: ["Drama"] }), []);
    assert.deepEqual(turnPickViolations(p, { mediaType: "tv", language: "fr", maxRuntime: 100, minYear: 2020, genresAny: ["Comedy"] }), [
      "Shoplifters is movie",
      "Shoplifters runs 121 min",
      "Shoplifters is from 2018",
      "Shoplifters is in ja",
      "Shoplifters lacks Comedy",
    ]);
  });
});

describe("answerFor", () => {
  const clarify = { facet: "media_type", question: "Films or series?", options: [{ value: "movie", label: "Films" }, { value: "tv", label: "Series" }] };

  it("sends the first option's label when the last turn asked", () => {
    assert.deepEqual(answerFor(finished("something good", { status: "answered", clarify }), "A film, please"), {
      text: "Films",
      option: { facet: "media_type", value: "movie" },
    });
  });

  it("sends the fallback when the last turn did not ask", () => {
    assert.deepEqual(answerFor(finished("something good", { status: "answered", message: "What mood are you in?" }), "A film, please"), { text: "A film, please" });
    assert.deepEqual(answerFor(undefined, "A film, please"), { text: "A film, please" });
    assert.deepEqual(answerFor(finished("x", { clarify: { ...clarify, options: [] } }), "A film, please"), { text: "A film, please" });
  });

  it("lets the chip decide the media type", () => {
    const expect = { status: ["picks" as const], mediaType: "movie" as const };
    assert.equal(expectationFor(expect, undefined).mediaType, "movie");
    assert.equal(expectationFor(expect, { facet: "media_type", value: "tv" }).mediaType, "tv");
    assert.equal(expectationFor(expect, { facet: "genre", value: "comedy" }).mediaType, undefined);
  });
});

describe("planTurn", () => {
  it("opens a conversation on the first turn and on newConversation", () => {
    let n = 0;
    const next = () => `conv-${++n}`;
    const first = planTurn({ conversationIds: [], history: [] }, { prompt: "A", expect: {} }, next);
    assert.deepEqual([first.conversationIds, first.conversation], [["conv-1"], 0]);

    const history = [finished("A", { message: "Try these.", picks: [pick("Heat", { release_year: 1995 })] })];
    const same = planTurn({ conversationIds: ["conv-1"], history }, { prompt: "Another one", expect: {} }, next);
    assert.equal(same.conversationId, "conv-1");
    assert.deepEqual(same.turns, [
      { role: "user", content: "A" },
      { role: "assistant", content: "Try these. Picks: Heat (1995)" },
      { role: "user", content: "Another one" },
    ]);

    const fresh = planTurn({ conversationIds: ["conv-1"], history }, { newConversation: true, prompt: "B", expect: {} }, next);
    assert.deepEqual([fresh.conversationIds, fresh.conversation, fresh.history], [["conv-1", "conv-2"], 1, []]);
    assert.deepEqual(fresh.turns, [{ role: "user", content: "B" }]);
  });
});

describe("runConversationCase", () => {
  it("replays history within a conversation and starts empty in a new one", async () => {
    const c: ConversationCase = {
      id: "replay",
      turns: [
        { prompt: "A tense thriller", expect: {} },
        { prompt: "Another one", expect: {} },
        { newConversation: true, prompt: "A comedy", expect: {} },
      ],
    };
    const { deps, requests } = fakeDeps([[picksEvent("Two picks.", [pick("Heat", { release_year: 1995 })]), done()], [done()], [done()]]);
    const result = await runConversationCase(c, deps);

    assert.deepEqual(
      requests.map((r) => r.conversationId),
      ["conv-1", "conv-1", "conv-2"],
    );
    assert.deepEqual(requests[1].turns, [
      { role: "user", content: "A tense thriller" },
      { role: "assistant", content: "Two picks. Picks: Heat (1995)" },
      { role: "user", content: "Another one" },
    ]);
    assert.deepEqual(requests[2].turns, [{ role: "user", content: "A comedy" }]);
    assert.deepEqual(result.conversationIds, ["conv-1", "conv-2"]);
    assert.deepEqual(
      result.turns.map((t) => [t.turn, t.conversation, t.latencyMs]),
      [
        [1, 0, 42],
        [2, 0, 42],
        [3, 1, 42],
      ],
    );
  });

  it("answers a clarify event with its first option", async () => {
    const clarify: AssistantEvent = { type: "clarify", data: { facet: "media_type", question: "Films or series?", options: [{ value: "tv", label: "Series" }, { value: "movie", label: "Films" }] } };
    const c: ConversationCase = {
      id: "clarify",
      turns: [
        { prompt: "something good to watch", expect: {} },
        { answerClarify: { fallback: "A film, please" }, expect: { status: ["picks"], mediaType: "movie" } },
      ],
    };
    const { deps, requests } = fakeDeps([
      [clarify, { type: "message", data: { text: "Films or series?" } }, done("answered")],
      [picksEvent("Here you go.", [pick("Dark", { media_type: "tv" })]), done()],
    ]);
    const result = await runConversationCase(c, deps);
    assert.deepEqual(requests[1].turns, [
      { role: "user", content: "something good to watch" },
      { role: "assistant", content: "Films or series?" },
      { role: "user", content: "Series" },
    ]);
    // The chip asked for series, so a series pick passes the films expectation.
    assert.deepEqual(result.turns[1].failures, []);
  });

  it("clears preferences before and after the case, around every run and check", async () => {
    const c: ConversationCase = {
      id: "order",
      turns: [
        { prompt: "I never watch horror", expect: { facetsPresent: [{ facet: "genre", value: "horror" }], forget: { facet: "genre", value: "horror" } } },
        { newConversation: true, prompt: "A horror movie", expect: { facetsAbsent: [{ facet: "genre", value: "horror" }] } },
      ],
    };
    const { deps, log } = fakeDeps([[{ type: "preference", data: preferenceEvent("f-1", "horror") }, done()], [done()]], [[facetRow()], [], []]);
    const result = await runConversationCase(c, deps);
    assert.deepEqual(log, ["clear", "wait", "run", "facets", "forget f-1", "facets", "wait", "run", "facets", "clear"]);
    assert.deepEqual(
      result.turns.map((t) => t.failures),
      [[], []],
    );
  });

  it("fails a forget that leaves the facet active", async () => {
    const c: ConversationCase = { id: "forget", turns: [{ prompt: "I never watch horror", expect: { forget: { facet: "genre", value: "horror" } } }] };
    const { deps } = fakeDeps([[done()]], [[facetRow()], [facetRow()]]);
    const result = await runConversationCase(c, deps);
    assert.deepEqual(result.turns[0].failures, ["forget left genre horror active"]);
  });

  it("still clears when a check throws", async () => {
    const c: ConversationCase = { id: "throws", turns: [{ prompt: "A thriller", expect: {} }] };
    const { deps, log } = fakeDeps([[done()]]);
    deps.activeFacets = async () => {
      log.push("facets");
      throw new Error("preference_facets: HTTP 500");
    };
    await assert.rejects(runConversationCase(c, deps), /HTTP 500/);
    assert.deepEqual(log, ["clear", "wait", "run", "facets", "clear"]);
  });

  it("records a stream that ends without done as a failed turn", async () => {
    const c: ConversationCase = { id: "cut", turns: [{ prompt: "A thriller", expect: { status: ["picks"] } }] };
    const { deps } = fakeDeps([[picksEvent("Partial.", [])]]);
    const result = await runConversationCase(c, deps);
    assert.deepEqual(result.turns[0].failures, ["request failed: the stream ended before done"]);
  });
});

describe("forgetIds", () => {
  it("takes event IDs newest first, then other active rows with the key", () => {
    const events = [preferenceEvent("f-1", "horror"), preferenceEvent("f-x", "comedy"), preferenceEvent("f-2", "horror")];
    const rows = [facetRow({ id: "f-2" }), facetRow({ id: "f-3", scope: "session", conversation_id: "conv-1" }), facetRow({ id: "f-4", value: "comedy" })];
    assert.deepEqual(forgetIds(events, rows, { facet: "genre", value: "horror" }), ["f-2", "f-1", "f-3"]);
    assert.deepEqual(forgetIds([], [], { facet: "genre", value: "horror" }), []);
  });
});

describe("CASES", () => {
  it("names each case once and only refers to conversations already open", () => {
    assert.equal(new Set(CASES.map((c) => c.id)).size, CASES.length);
    for (const c of CASES) {
      let open = 0;
      for (const turn of c.turns) {
        if (open === 0 || turn.newConversation) open++;
        for (const e of [...(turn.expect.facetsPresent ?? []), ...(turn.expect.facetsAbsent ?? [])]) {
          if (e.conversation !== undefined) assert.ok(e.conversation < open, `${c.id} refers to conversation ${e.conversation}`);
        }
      }
    }
  });
});
