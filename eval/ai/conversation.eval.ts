/**
 * Multi-turn eval for POST /assistant: preferences kept across turns and
 * conversations, revised, scoped to one chat or saved, and deleted through
 * the API, plus answering a clarifying question.
 *
 * Each turn is built the way the browser builds it (applyEvent and toTurns
 * from frontend/src/lib/assistant-session.ts), with one random conversation ID
 * per conversation. After each turn the eval reads the eval user's active
 * facets from preference_facets with the secret key. Preferences are cleared
 * before and after every case, so cases never see each other's facets.
 *
 * Usage: node conversation.eval.ts [case id ...]   (no id runs every case)
 * Needs what assistant.eval.ts needs: a running backend (EVAL_API_URL) that
 * shares this repo's JWT_SECRET, plus SUPABASE_URL and SUPABASE_SECRET_KEY.
 */

import { randomUUID } from "node:crypto";
import {
  AssistantRequestError,
  streamAssistant,
  type AssistantEvent,
  type AssistantPick,
  type ChatTurn,
  type PreferenceEvent,
  type PreferencePolarity,
  type RunStatus,
} from "../../frontend/src/lib/assistant-stream.ts";
import { applyEvent, newExchange, toTurns, type Exchange } from "../../frontend/src/lib/assistant-session.ts";
import { mintToken, writeReport } from "./env.ts";
import {
  API,
  MIN_SPACING_MS,
  activeFacets,
  clearPreferences,
  ensureEvalUser,
  ensureLikes,
  ensureQuota,
  forgetPreference,
  type ActiveFacet,
} from "./harness.ts";
import { mean, percentile, round } from "./metrics.ts";

/** A facet by its vocabulary key, as stored in preference_facets. */
export interface FacetTarget {
  facet: string;
  value: string;
}

export interface FacetExpectation extends FacetTarget {
  polarity?: PreferencePolarity;
  scope?: "saved" | "session";
  /** The case's conversation the facet must belong to, counted from 0. */
  conversation?: number;
}

export interface TurnExpectation {
  status?: RunStatus[];
  mediaType?: "movie" | "tv";
  maxRuntime?: number;
  minYear?: number;
  maxYear?: number;
  language?: string;
  genresAny?: string[];
  genresNone?: string[];
  excludeTitles?: string[];
  /** Checked against the active facets after the turn. */
  facetsPresent?: FacetExpectation[];
  facetsAbsent?: FacetExpectation[];
  /** Deleted through the API after the checks, then checked gone. */
  forget?: FacetTarget;
}

export type Turn = (
  | { prompt: string }
  /**
   * Sends the label of the first option when the previous turn emitted a
   * clarify event, as clicking that chip does, and the fallback text
   * otherwise.
   */
  | { answerClarify: { fallback: string } }
) & {
  /** Starts a new conversation ID with empty history. */
  newConversation?: true;
  expect: TurnExpectation;
};

export interface ConversationCase {
  id: string;
  turns: Turn[];
}

const HORROR = ["Horror"];
const AVOID_HORROR = { facet: "genre", value: "horror", polarity: "avoid" } as const;

export const CASES: ConversationCase[] = [
  {
    id: "retention",
    turns: [
      { prompt: "A tense thriller movie, but I want to avoid horror", expect: { status: ["picks"], genresNone: HORROR, facetsPresent: [AVOID_HORROR] } },
      { prompt: "Another one", expect: { status: ["picks"], genresNone: HORROR, facetsPresent: [AVOID_HORROR] } },
    ],
  },
  {
    id: "revision",
    turns: [
      { prompt: "I prefer French films. Recommend one.", expect: { status: ["picks"], facetsPresent: [{ facet: "language", value: "fr", polarity: "prefer" }] } },
      {
        // The message names French: Go saves a facet as stated only when the
        // latest message names it, and only a stated write can replace one.
        prompt: "Actually, Japanese instead of French",
        expect: {
          status: ["picks"],
          language: "ja",
          facetsPresent: [{ facet: "language", value: "ja", polarity: "prefer" }],
          facetsAbsent: [{ facet: "language", value: "fr", polarity: "prefer" }],
        },
      },
    ],
  },
  {
    id: "scope",
    turns: [
      { prompt: "From now on, always avoid horror. Recommend a mystery movie.", expect: { status: ["picks"], genresNone: HORROR, facetsPresent: [{ ...AVOID_HORROR, scope: "saved" }] } },
      {
        prompt: "Just for tonight, I'm in the mood for a comedy",
        expect: {
          status: ["picks"],
          genresNone: HORROR,
          facetsPresent: [{ facet: "genre", value: "comedy", polarity: "prefer", scope: "session", conversation: 0 }],
          facetsAbsent: [{ facet: "genre", value: "comedy", scope: "saved" }],
        },
      },
      {
        newConversation: true,
        prompt: "A thriller movie",
        expect: {
          status: ["picks"],
          genresNone: HORROR,
          facetsPresent: [
            { ...AVOID_HORROR, scope: "saved" },
            { facet: "genre", value: "comedy", scope: "session", conversation: 0 },
          ],
          facetsAbsent: [{ facet: "genre", value: "comedy", scope: "saved" }],
        },
      },
    ],
  },
  {
    id: "deletion",
    turns: [
      { prompt: "I never watch horror. Recommend a mystery movie.", expect: { status: ["picks"], facetsPresent: [AVOID_HORROR], forget: { facet: "genre", value: "horror" } } },
      { newConversation: true, prompt: "Recommend a horror movie", expect: { status: ["picks"], genresAny: HORROR, facetsAbsent: [AVOID_HORROR] } },
    ],
  },
  {
    id: "clarify-answer",
    turns: [
      { prompt: "something good to watch", expect: { status: ["answered", "picks"] } },
      { answerClarify: { fallback: "A film, please" }, expect: { status: ["picks"], mediaType: "movie" } },
    ],
  },
];

/** The clarify option a turn sent, if it answered with one. */
export interface ClarifyAnswer {
  facet: string;
  value: string;
}

/** Picks the chip a person would click: the first option of the last turn's question. */
export function answerFor(last: Exchange | undefined, fallback: string): { text: string; option?: ClarifyAnswer } {
  const first = last?.clarify?.options[0];
  if (!last?.clarify || !first) return { text: fallback };
  return { text: first.label, option: { facet: last.clarify.facet, value: first.value } };
}

/**
 * A chip says what the person wants, so it replaces what the case expected
 * from the fallback text: a films-or-series chip sets the media type, and a
 * chip for any other facet leaves the media type open.
 */
export function expectationFor(expect: TurnExpectation, option: ClarifyAnswer | undefined): TurnExpectation {
  if (!option || !expect.mediaType) return expect;
  if (option.facet === "media_type" && (option.value === "movie" || option.value === "tv")) {
    return { ...expect, mediaType: option.value };
  }
  return { ...expect, mediaType: undefined };
}

/** Conversation IDs so far and the current conversation's finished exchanges. */
export interface ConversationState {
  conversationIds: string[];
  history: Exchange[];
}

export interface TurnPlan {
  /** Every conversation ID of the case so far, this turn's last. */
  conversationIds: string[];
  conversation: number;
  conversationId: string;
  prompt: string;
  option?: ClarifyAnswer;
  /** The request body's messages. */
  turns: ChatTurn[];
  /** The history the request was built from. */
  history: Exchange[];
}

/** Builds the next request as useAssistant does; a case's first turn always opens a conversation. */
export function planTurn(state: ConversationState, turn: Turn, newConversationId: () => string): TurnPlan {
  const fresh = state.conversationIds.length === 0 || turn.newConversation === true;
  const conversationIds = fresh ? [...state.conversationIds, newConversationId()] : state.conversationIds;
  const history = fresh ? [] : state.history;
  const answer = "prompt" in turn ? { text: turn.prompt } : answerFor(history.at(-1), turn.answerClarify.fallback);
  return {
    conversationIds,
    conversation: conversationIds.length - 1,
    conversationId: conversationIds[conversationIds.length - 1],
    prompt: answer.text,
    option: answer.option,
    turns: toTurns(history, answer.text),
    history,
  };
}

export function matchesFacet(row: ActiveFacet, e: FacetExpectation, conversationIds: string[]): boolean {
  return (
    row.facet === e.facet &&
    row.value === e.value &&
    (e.polarity === undefined || row.polarity === e.polarity) &&
    (e.scope === undefined || row.scope === e.scope) &&
    (e.conversation === undefined || row.conversation_id === conversationIds[e.conversation])
  );
}

function describeFacet(e: FacetExpectation): string {
  const where = [e.scope, e.conversation === undefined ? "" : `conversation ${e.conversation + 1}`].filter(Boolean).join(", ");
  return `${e.polarity ?? "any"} ${e.facet} ${e.value}${where ? ` (${where})` : ""}`;
}

/** Returns the reasons a pick breaks the turn's stated constraints. */
export function turnPickViolations(pick: AssistantPick, e: TurnExpectation): string[] {
  const m = pick.movie;
  const issues: string[] = [];
  if (e.mediaType && m.media_type !== e.mediaType) issues.push(`${m.title} is ${m.media_type}`);
  if (e.maxRuntime && !(m.runtime > 0 && m.runtime <= e.maxRuntime)) issues.push(`${m.title} runs ${m.runtime} min`);
  if (e.minYear && m.release_year < e.minYear) issues.push(`${m.title} is from ${m.release_year}`);
  if (e.maxYear && m.release_year > e.maxYear) issues.push(`${m.title} is from ${m.release_year}`);
  if (e.language && m.original_language !== e.language) issues.push(`${m.title} is in ${m.original_language ?? "unknown"}`);
  if (e.genresAny && !m.genres.some((g) => e.genresAny?.includes(g))) issues.push(`${m.title} lacks ${e.genresAny.join("/")}`);
  const banned = m.genres.filter((g) => e.genresNone?.includes(g));
  if (banned.length > 0) issues.push(`${m.title} is ${banned.join("/")}`);
  if (e.excludeTitles?.some((t) => t.toLowerCase() === m.title.toLowerCase())) issues.push(`${m.title} was excluded`);
  return issues;
}

function requestFailed(exchange: Exchange): boolean {
  return exchange.status === "failed" || exchange.status === "streaming";
}

/** Checks one finished turn against its expectation and the active facets after it. */
export function evaluateTurn(e: TurnExpectation, exchange: Exchange, facets: ActiveFacet[], conversationIds: string[]): string[] {
  if (requestFailed(exchange)) return [`request failed: ${exchange.error?.message ?? "no done event"}`];
  const failures: string[] = [];
  if (e.status && !e.status.includes(exchange.status as RunStatus)) failures.push(`status ${exchange.status}`);
  for (const pick of exchange.picks) failures.push(...turnPickViolations(pick, e));
  for (const want of e.facetsPresent ?? []) {
    if (!facets.some((row) => matchesFacet(row, want, conversationIds))) failures.push(`missing facet ${describeFacet(want)}`);
  }
  for (const unwanted of e.facetsAbsent ?? []) {
    const found = facets.filter((row) => matchesFacet(row, unwanted, conversationIds));
    if (found.length > 0) failures.push(`unexpected facet ${describeFacet(unwanted)}: ${found.map((f) => `${f.polarity} ${f.scope}`).join(", ")}`);
  }
  return failures;
}

/**
 * The facet IDs to delete for a target: those the turn's preference events
 * named, newest first, then any other active row with the same key, so a
 * facet the run saved twice (once per scope) is deleted in full.
 */
export function forgetIds(events: PreferenceEvent[], facets: ActiveFacet[], target: FacetTarget): string[] {
  const fromEvents = events.filter((p) => p.facet === target.facet && p.value === target.value).map((p) => p.id).reverse();
  const fromRows = facets.filter((f) => f.facet === target.facet && f.value === target.value).map((f) => f.id);
  return [...new Set([...fromEvents, ...fromRows])];
}

export interface TurnResult {
  turn: number;
  conversation: number;
  prompt: string;
  exchange: Exchange;
  latencyMs: number;
  facets: ActiveFacet[];
  forgotten: string[];
  failures: string[];
}

export interface CaseResult {
  case: ConversationCase;
  conversationIds: string[];
  turns: TurnResult[];
}

/** What a case needs from the outside world, so tests can pass fakes. */
export interface CaseDeps {
  clearPreferences(): Promise<void>;
  stream(turns: ChatTurn[], conversationId: string): AsyncIterable<AssistantEvent>;
  activeFacets(): Promise<ActiveFacet[]>;
  /** False when the facet was already gone. */
  forget(id: string): Promise<boolean>;
  /** Spaces runs to stay under the endpoint's rate limit. */
  beforeRun(): Promise<void>;
  newConversationId(): string;
  onTurn?(c: ConversationCase, t: TurnResult): void;
}

/** Streams one run into an exchange the way useAssistant does. */
async function runExchange(deps: CaseDeps, plan: TurnPlan): Promise<Exchange> {
  let exchange = newExchange(randomUUID(), plan.prompt);
  try {
    for await (const event of deps.stream(plan.turns, plan.conversationId)) exchange = applyEvent(exchange, event);
    if (exchange.status === "streaming") exchange = { ...exchange, status: "failed", error: { message: "the stream ended before done" } };
  } catch (err) {
    const status = err instanceof AssistantRequestError ? err.status : undefined;
    exchange = { ...exchange, status: "failed", error: { message: (err as Error).message, status } };
  }
  return exchange;
}

async function forgetTarget(deps: CaseDeps, exchange: Exchange, facets: ActiveFacet[], target: FacetTarget): Promise<{ ids: string[]; failures: string[] }> {
  const ids = forgetIds(exchange.preferences, facets, target);
  if (ids.length === 0) return { ids, failures: [`no ${target.facet} ${target.value} facet to forget`] };
  try {
    for (const id of ids) await deps.forget(id);
  } catch (err) {
    return { ids, failures: [(err as Error).message] };
  }
  const left = (await deps.activeFacets()).filter((f) => matchesFacet(f, target, []));
  return { ids, failures: left.length > 0 ? [`forget left ${target.facet} ${target.value} active`] : [] };
}

/** Runs every turn of a case between two preference clears. */
export async function runConversationCase(c: ConversationCase, deps: CaseDeps): Promise<CaseResult> {
  const result: CaseResult = { case: c, conversationIds: [], turns: [] };
  await deps.clearPreferences();
  try {
    let state: ConversationState = { conversationIds: [], history: [] };
    for (const [index, turn] of c.turns.entries()) {
      const plan = planTurn(state, turn, deps.newConversationId);
      result.conversationIds = plan.conversationIds;
      await deps.beforeRun();
      const started = Date.now();
      const exchange = await runExchange(deps, plan);
      const latencyMs = exchange.run?.latency_ms ?? Date.now() - started;
      state = { conversationIds: plan.conversationIds, history: [...plan.history, exchange] };

      const expect = expectationFor(turn.expect, plan.option);
      const facets = await deps.activeFacets();
      const failures = evaluateTurn(expect, exchange, facets, state.conversationIds);
      let forgotten: string[] = [];
      if (expect.forget && !requestFailed(exchange)) {
        const outcome = await forgetTarget(deps, exchange, facets, expect.forget);
        forgotten = outcome.ids;
        failures.push(...outcome.failures);
      }
      const record: TurnResult = { turn: index + 1, conversation: plan.conversation, prompt: plan.prompt, exchange, latencyMs, facets, forgotten, failures };
      result.turns.push(record);
      deps.onTurn?.(c, record);
    }
  } finally {
    await deps.clearPreferences();
  }
  return result;
}

/** Returns a function that waits until minMs have passed since its last call. */
function runSpacer(minMs: number): () => Promise<void> {
  let lastStart = 0;
  return async () => {
    const wait = lastStart + minMs - Date.now();
    if (wait > 0) await new Promise((resolve) => setTimeout(resolve, wait));
    lastStart = Date.now();
  };
}

function printTurn(c: ConversationCase, t: TurnResult): void {
  const mark = t.failures.length === 0 ? "pass" : "FAIL";
  console.log(`${mark}  ${c.id.padEnd(15)} turn ${t.turn}  ${t.exchange.status.padEnd(8)} ${String(t.latencyMs).padStart(6)} ms  ${t.failures.join("; ")}`);
}

async function main(): Promise<void> {
  const only = new Set(process.argv.slice(2));
  const unknown = [...only].filter((id) => !CASES.some((c) => c.id === id));
  if (unknown.length > 0) throw new Error(`unknown case ${unknown.join(", ")}; cases are ${CASES.map((c) => c.id).join(", ")}`);
  const selected = only.size > 0 ? CASES.filter((c) => only.has(c.id)) : CASES;

  const userId = await ensureEvalUser();
  const token = mintToken(userId);
  await ensureQuota(token, selected.reduce((n, c) => n + c.turns.length, 0));
  await ensureLikes(token);

  const deps: CaseDeps = {
    clearPreferences: async () => {
      await clearPreferences(token);
    },
    stream: (turns, conversationId) => streamAssistant({ apiBase: API, token, turns, conversationId }),
    activeFacets: () => activeFacets(userId),
    forget: (id) => forgetPreference(token, id),
    beforeRun: runSpacer(MIN_SPACING_MS),
    newConversationId: randomUUID,
    onTurn: printTurn,
  };
  const results: CaseResult[] = [];
  for (const c of selected) results.push(await runConversationCase(c, deps));

  const turns = results.flatMap((r) => r.turns);
  const runs = turns.map((t) => t.exchange);
  const casePassed = (r: CaseResult) => r.turns.every((t) => t.failures.length === 0);
  const latencies = turns.map((t) => t.latencyMs);
  const summary = {
    model: runs.find((ex) => ex.model)?.model ?? "unknown",
    cases: results.length,
    turns: turns.length,
    case_pass_rate: round(results.filter(casePassed).length / results.length),
    turn_pass_rate: round(turns.filter((t) => t.failures.length === 0).length / turns.length),
    picks_shown: runs.reduce((n, ex) => n + ex.picks.length, 0),
    ungrounded_picks_caught: runs.reduce((n, ex) => n + ex.dropped, 0),
    preference_events: runs.reduce((n, ex) => n + ex.preferences.length, 0),
    clarify_questions: runs.filter((ex) => ex.clarify).length,
    fallback_runs: runs.filter((ex) => ex.status === "fallback").length,
    mean_tool_calls: round(mean(runs.map((ex) => ex.steps.length)), 2),
    latency_p50_ms: percentile(latencies, 50),
    latency_p95_ms: percentile(latencies, 95),
    mean_tokens_per_run: Math.round(mean(runs.map((ex) => (ex.run ? ex.run.usage.input_tokens + ex.run.usage.output_tokens : 0)))),
  };

  console.log("\n| Case | Turns passed |");
  console.log("|------|--------------|");
  for (const r of results) console.log(`| ${r.case.id} | ${r.turns.filter((t) => t.failures.length === 0).length}/${r.turns.length} |`);
  console.log("");
  for (const [key, value] of Object.entries(summary)) console.log(`${key}: ${value}`);

  const path = writeReport("conversation", {
    ran_at: new Date().toISOString(),
    api: API,
    summary,
    cases: results.map((r) => ({
      id: r.case.id,
      passed: casePassed(r),
      turns: r.turns.map((t) => ({
        turn: t.turn,
        conversation: t.conversation + 1,
        prompt: t.prompt,
        status: t.exchange.status,
        tools: t.exchange.steps.map((s) => s.tool),
        picks: t.exchange.picks.map((p) => p.movie.title),
        preferences: t.exchange.preferences.map((p) => ({ facet: p.facet, value: p.value ?? p.movie_id, polarity: p.polarity, strength: p.strength, scope: p.scope, source: p.source, status: p.status })),
        clarify: t.exchange.clarify && { facet: t.exchange.clarify.facet, options: t.exchange.clarify.options.map((o) => o.label) },
        facets_after: t.facets.map((f) => ({ facet: f.facet, value: f.value, polarity: f.polarity, strength: f.strength, scope: f.scope, conversation: f.conversation_id ? r.conversationIds.indexOf(f.conversation_id) + 1 : null })),
        forgotten: t.forgotten.length,
        failures: t.failures,
        latency_ms: t.latencyMs,
      })),
    })),
  });
  console.log(`\nReport: ${path}`);
}

if (import.meta.main) {
  main().catch((err: Error) => {
    console.error(err.message);
    process.exit(1);
  });
}
