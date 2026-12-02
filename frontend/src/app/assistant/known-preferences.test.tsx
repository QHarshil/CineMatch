import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { SAVED_FULL_NOTICE, useKnownPreferences } from "@/hooks/use-known-preferences";
import type { PreferenceEvent } from "@/lib/assistant-stream";
import { KnownPreferences } from "./known-preferences";

type ReadAnswer = { data: unknown; error: { message: string } | null };

const supabase = vi.hoisted(() => {
  const state = { answers: [] as ReadAnswer[], reads: 0 };
  const query = (answer: ReadAnswer) => {
    const builder: object = new Proxy(
      {},
      {
        get(_target, method: string) {
          if (method === "then") {
            return (resolve: (value: unknown) => unknown) => Promise.resolve(answer).then(resolve);
          }
          return () => builder;
        },
      },
    );
    return builder;
  };
  // Each read takes the next answer; the last one repeats.
  const client = {
    from: () => {
      state.reads++;
      return query((state.answers.length > 1 ? state.answers.shift() : state.answers[0]) as ReadAnswer);
    },
  };
  return { client, state };
});

vi.mock("@/lib/supabase-browser", () => ({ createSupabaseBrowserClient: () => supabase.client }));

const CHAT = "6f9619ff-8b86-4d11-b42d-00c04fc964ff";

const horrorThisChat = {
  id: "11111111-1111-4111-8111-111111111111",
  scope: "session",
  facet: "genre",
  value: "horror",
  movie_id: null,
  polarity: "avoid",
  strength: "mild",
  source: "inferred",
  movies: null,
};
const filmsSaved = {
  id: "22222222-2222-4222-8222-222222222222",
  scope: "persistent",
  facet: "media_type",
  value: "movie",
  movie_id: null,
  polarity: "prefer",
  strength: "must",
  source: "stated",
  movies: null,
};
const horrorSaved = {
  ...horrorThisChat,
  id: "33333333-3333-4333-8333-333333333333",
  scope: "persistent",
  source: "stated",
};

function Panel({ events = [] }: { events?: PreferenceEvent[] }) {
  const known = useKnownPreferences({ userId: "u1", token: "t", conversationId: CHAT, events });
  return <KnownPreferences known={known} variant="aside" />;
}

/** Answers POSTs to the preference endpoints with the given statuses, and records them. */
function stubApi(statuses: Record<string, number> = {}) {
  const posts: { path: string; body: unknown }[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn(async (url: string, init?: RequestInit) => {
      const path = new URL(url).pathname;
      posts.push({ path, body: JSON.parse(String(init?.body)) });
      const status = statuses[path] ?? 200;
      const body =
        status === 200
          ? path.endsWith("/keep")
            ? { id: horrorSaved.id, status: "created" }
            : { deleted: 1 }
          : { error: "refused" };
      return Response.json(body, { status });
    }),
  );
  return posts;
}

function readsReturn(...answers: unknown[][]) {
  supabase.state.answers = answers.map((data) => ({ data, error: null }));
}

describe("KnownPreferences", () => {
  beforeEach(() => {
    supabase.state.reads = 0;
  });
  afterEach(() => vi.unstubAllGlobals());

  it("groups this chat's preferences apart from saved ones", async () => {
    readsReturn([horrorThisChat, filmsSaved]);
    render(<Panel />);

    const thisChat = await screen.findByRole("list", { name: "This chat" });
    expect(within(thisChat).getByRole("listitem")).toHaveTextContent(/^Avoid horrormildguess/);
    expect(within(screen.getByRole("list", { name: "Saved" })).getByRole("listitem")).toHaveTextContent(
      /^Prefer filmsmust/,
    );
    expect(screen.getByRole("button", { name: "Keep Avoid horror for later chats" })).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Delete Avoid horror" })).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Delete Prefer films" })).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: /Keep Prefer films/ })).not.toBeInTheDocument();
  });

  it("hides an empty group", async () => {
    readsReturn([filmsSaved]);
    render(<Panel />);

    expect(await screen.findByRole("list", { name: "Saved" })).toBeInTheDocument();
    expect(screen.queryByRole("list", { name: "This chat" })).not.toBeInTheDocument();
  });

  it("says what the assistant notes when it knows nothing yet", async () => {
    readsReturn([]);
    render(<Panel />);

    expect(await screen.findByText(/notes preferences you state, such as “no horror”/)).toBeInTheDocument();
    expect(screen.queryByRole("list")).not.toBeInTheDocument();
  });

  it("deletes a preference through the API", async () => {
    readsReturn([horrorThisChat, filmsSaved]);
    const posts = stubApi();
    render(<Panel />);

    fireEvent.click(await screen.findByRole("button", { name: "Delete Prefer films" }));

    await waitFor(() => expect(screen.queryByRole("list", { name: "Saved" })).not.toBeInTheDocument());
    expect(posts).toEqual([{ path: "/assistant/preferences/forget", body: { id: filmsSaved.id } }]);
  });

  it("treats a 404 on delete as already gone", async () => {
    readsReturn([filmsSaved]);
    stubApi({ "/assistant/preferences/forget": 404 });
    render(<Panel />);

    fireEvent.click(await screen.findByRole("button", { name: "Delete Prefer films" }));

    await waitFor(() => expect(screen.queryByRole("list", { name: "Saved" })).not.toBeInTheDocument());
    expect(screen.getByRole("status")).toBeEmptyDOMElement();
  });

  it("keeps a chat preference, then reads again", async () => {
    readsReturn([horrorThisChat, filmsSaved], [filmsSaved, horrorSaved]);
    const posts = stubApi();
    render(<Panel />);

    fireEvent.click(await screen.findByRole("button", { name: "Keep Avoid horror for later chats" }));

    await waitFor(() => expect(screen.queryByRole("list", { name: "This chat" })).not.toBeInTheDocument());
    expect(posts).toEqual([{ path: "/assistant/preferences/keep", body: { id: horrorThisChat.id } }]);
    expect(supabase.state.reads).toBe(2);
    const saved = within(screen.getByRole("list", { name: "Saved" })).getAllByRole("listitem");
    expect(saved.map((chip) => chip.textContent)).toEqual(["Prefer filmsmust", "Avoid horrormild"]);
  });

  it("shows the cap message when 30 preferences are saved", async () => {
    readsReturn([horrorThisChat]);
    stubApi({ "/assistant/preferences/keep": 409 });
    render(<Panel />);

    fireEvent.click(await screen.findByRole("button", { name: "Keep Avoid horror for later chats" }));

    expect(await screen.findByText(SAVED_FULL_NOTICE)).toBeInTheDocument();
    expect(screen.getByRole("list", { name: "This chat" })).toBeInTheDocument();
    expect(supabase.state.reads).toBe(1);
  });

  it("adds what a running chat learns", async () => {
    readsReturn([]);
    const { rerender } = render(<Panel />);
    await screen.findByText(/notes preferences you state/);

    const learned: PreferenceEvent = {
      id: "44444444-4444-4444-8444-444444444444",
      facet: "language",
      value: "ko",
      label: "Korean language",
      polarity: "prefer",
      strength: "strong",
      scope: "session",
      source: "stated",
      status: "created",
    };
    rerender(<Panel events={[learned]} />);

    expect(within(screen.getByRole("list", { name: "This chat" })).getByRole("listitem")).toHaveTextContent(
      "Prefer Korean languagestrong",
    );
  });

  it("renders nothing, quietly, when the read fails", async () => {
    supabase.state.answers = [{ data: null, error: { message: 'relation "public.preference_facets" does not exist' } }];
    const logged = [vi.spyOn(console, "error"), vi.spyOn(console, "warn"), vi.spyOn(console, "log")];
    const { container } = render(<Panel />);

    await waitFor(() => expect(supabase.state.reads).toBe(1));
    await act(async () => {});

    expect(container).toBeEmptyDOMElement();
    for (const spy of logged) expect(spy).not.toHaveBeenCalled();
    for (const spy of logged) spy.mockRestore();
  });
});
