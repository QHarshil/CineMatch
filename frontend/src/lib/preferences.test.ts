import type { SupabaseClient } from "@supabase/supabase-js";
import { describe, expect, it } from "vitest";
import type { PreferenceEvent } from "./assistant-stream";
import {
  facetLabel,
  mergePreference,
  preferenceFromRow,
  preferenceText,
  readKnownPreferences,
  withLiveEvents,
  type KnownPreference,
} from "./preferences";

describe("facetLabel", () => {
  it.each([
    ["genre", "horror", "horror"],
    ["genre", "science fiction", "science fiction"],
    ["language", "en", "English language"],
    ["language", "ko", "Korean language"],
    ["language", "ja", "Japanese language"],
    ["language", "es", "Spanish language"],
    ["language", "fr", "French language"],
    ["language", "it", "Italian language"],
    ["language", "zh", "Chinese language"],
    ["language", "hi", "Hindi language"],
    ["language", "pt", "Portuguese language"],
    ["language", "de", "German language"],
    ["language", "ru", "Russian language"],
    ["language", "sv", "Swedish language"],
    ["language", "no", "Norwegian language"],
    ["language", "da", "Danish language"],
    ["era", "pre1970", "released before 1970"],
    ["era", "1990s", "the 1990s"],
    ["era", "2020s", "the 2020s"],
    ["runtime", "le90", "up to 90 minutes"],
    ["runtime", "le120", "up to 120 minutes"],
    ["runtime", "le150", "up to 150 minutes"],
    ["rating_floor", "6", "rated 6 or higher"],
    ["rating_floor", "7", "rated 7 or higher"],
    ["rating_floor", "8", "rated 8 or higher"],
    ["media_type", "tv", "series"],
    ["media_type", "movie", "films"],
  ])("%s %s is %s", (facet, value, label) => {
    expect(facetLabel(facet, value)).toBe(label);
  });

  it("falls back to the value as Go does", () => {
    expect(facetLabel("language", "xx")).toBe("xx");
    expect(facetLabel("language", "constructor")).toBe("constructor");
    expect(facetLabel("mood", "cozy")).toBe("cozy");
  });

  it.each([
    ["Oldboy", '"Oldboy"'],
    ['The "Burbs', '"The \\"Burbs"'],
    ["AC\\DC", '"AC\\\\DC"'],
    ["  Spirited\n\tAway  ", '"Spirited Away"'],
    ["Amélie", '"Amélie"'],
    ["M*A*S*H", '"M*A*S*H"'],
    ["**Heat**", '"Heat"'],
    ["*Heat* and dust", '"Heat and dust"'],
    [`Zero${String.fromCodePoint(0x200b)}Width`, '"Zero\\u200bWidth"'],
  ])("quotes the title %j as strconv.Quote(cleanText) does", (title, label) => {
    expect(facetLabel("title", "", title)).toBe(label);
  });

  it("cuts a title past 80 characters with an ellipsis", () => {
    const label = facetLabel("title", "", `${"a".repeat(78)} bcd`);
    expect(label).toBe(`"${"a".repeat(78)}…"`);
  });
});

const row = {
  id: "f1",
  scope: "persistent",
  facet: "genre",
  value: "horror",
  movie_id: null,
  polarity: "avoid",
  strength: "strong",
  source: "stated",
  movies: null,
};

describe("preferenceFromRow", () => {
  it("maps the database scope and builds the label", () => {
    expect(preferenceFromRow(row)).toEqual({
      id: "f1",
      facet: "genre",
      value: "horror",
      movieId: undefined,
      label: "horror",
      polarity: "avoid",
      strength: "strong",
      scope: "saved",
      source: "stated",
    });
  });

  it("labels a title facet from the embedded movie", () => {
    const title = {
      ...row,
      scope: "session",
      facet: "title",
      value: null,
      movie_id: "m1",
      movies: { title: "Oldboy" },
    };
    expect(preferenceFromRow(title)).toMatchObject({ scope: "session", movieId: "m1", label: '"Oldboy"' });
  });

  it.each([
    ["an unknown scope", { scope: "saved" }],
    ["an unknown polarity", { polarity: "love" }],
    ["a vocabulary facet without a value", { value: null }],
    ["a title facet without a movie", { facet: "title", value: null }],
  ])("drops a row with %s", (_name, change) => {
    expect(preferenceFromRow({ ...row, ...change })).toBeNull();
  });
});

function known(id: string, changes: Partial<KnownPreference> = {}): KnownPreference {
  return {
    id,
    facet: "genre",
    value: "horror",
    label: "horror",
    polarity: "avoid",
    strength: "strong",
    scope: "session",
    source: "stated",
    ...changes,
  };
}

function event(id: string, changes: Partial<PreferenceEvent> = {}): PreferenceEvent {
  return {
    id,
    facet: "genre",
    value: "horror",
    label: "horror",
    polarity: "avoid",
    strength: "strong",
    scope: "session",
    source: "stated",
    status: "created",
    ...changes,
  };
}

describe("mergePreference", () => {
  it("appends a new preference", () => {
    const merged = mergePreference([known("a")], known("b", { value: "comedy", label: "comedy" }));
    expect(merged.map((p) => p.id)).toEqual(["a", "b"]);
  });

  it("replaces a changed preference in place, though its row ID changed", () => {
    const list = [known("a"), known("b", { facet: "media_type", value: "tv", label: "series" })];
    const merged = mergePreference(list, known("a2", { polarity: "prefer", source: "corrected" }));
    expect(merged.map((p) => [p.id, p.polarity])).toEqual([
      ["a2", "prefer"],
      ["b", "avoid"],
    ]);
  });

  it("keeps a saved and a chat preference with the same value apart", () => {
    const merged = mergePreference([known("a", { scope: "saved" })], known("b"));
    expect(merged.map((p) => p.id)).toEqual(["a", "b"]);
  });
});

describe("withLiveEvents", () => {
  it("applies events over the read and drops removed IDs", () => {
    const base = [known("a", { scope: "saved" }), known("b", { value: "comedy", label: "comedy" })];
    const live = withLiveEvents(
      base,
      [event("c", { facet: "media_type", value: "tv", label: "series" })],
      new Set(["b"]),
    );
    expect(live.map((p) => p.id)).toEqual(["a", "c"]);
    expect(preferenceText(live[1])).toBe("Avoid series");
  });

  it("is a no-op for an event the read already holds", () => {
    const base = [known("a")];
    expect(withLiveEvents(base, [event("a", { status: "unchanged" })], new Set())).toEqual(base);
  });
});

describe("readKnownPreferences", () => {
  function recordingClient(answer: { data: unknown; error: { message: string } | null }) {
    const calls: [string, unknown[]][] = [];
    const builder: object = new Proxy(
      {},
      {
        get(_target, method: string) {
          if (method === "then") {
            return (resolve: (value: unknown) => unknown) => Promise.resolve(answer).then(resolve);
          }
          return (...args: unknown[]) => {
            calls.push([method, args]);
            return builder;
          };
        },
      },
    );
    const client = {
      from: (table: string) => {
        calls.push(["from", [table]]);
        return builder;
      },
    };
    return { client: client as unknown as SupabaseClient, calls };
  }

  it("reads saved preferences and this chat's unexpired ones, with titles", async () => {
    const { client, calls } = recordingClient({ data: [row, { bad: true }], error: null });
    const now = new Date("2026-12-02T10:00:00.000Z");
    const preferences = await readKnownPreferences(client, "6f9619ff-8b86-4d11-b42d-00c04fc964ff", now);

    expect(preferences.map((p) => p.id)).toEqual(["f1"]);
    expect(calls).toEqual([
      ["from", ["preference_facets"]],
      ["select", ["id,scope,facet,value,movie_id,polarity,strength,source,movies(title)"]],
      ["is", ["superseded_by", null]],
      [
        "or",
        [
          'scope.eq.persistent,and(scope.eq.session,conversation_id.eq.6f9619ff-8b86-4d11-b42d-00c04fc964ff,expires_at.gt."2026-12-02T10:00:00.000Z")',
        ],
      ],
      ["order", ["created_at"]],
    ]);
  });

  it("throws when the read fails", async () => {
    const { client } = recordingClient({
      data: null,
      error: { message: 'relation "preference_facets" does not exist' },
    });
    await expect(readKnownPreferences(client, "c1")).rejects.toThrow(/Preference read failed/);
  });
});
