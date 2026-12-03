"""The LangGraph loop against scripted fakes of the model and the Go tool
server. Each case follows what Agent.Run in backend/assistant/agent.go does in
the same situation."""

import asyncio
import copy
import json
import os
import subprocess
import sys
from collections.abc import Awaitable, Callable
from dataclasses import dataclass
from pathlib import Path

import pytest
from langgraph.checkpoint.memory import InMemorySaver
from opentelemetry.sdk.trace import TracerProvider
from opentelemetry.sdk.trace.export import SimpleSpanProcessor
from opentelemetry.sdk.trace.export.in_memory_span_exporter import (
    InMemorySpanExporter,
)

from cinematch_engine import graph as engine_graph
from cinematch_engine.contracts import (
    ENDED,
    ERROR,
    GAVE_UP,
    PICKS,
    TEXT,
    Completion,
    ModelError,
    RoundReply,
    RunReply,
    RunRequest,
    ToolResult,
    ToolsUnauthorized,
    Usage,
)
from cinematch_engine.graph import (
    TOOLS_NODE,
    build_graph,
    initial_state,
    reply_from_state,
    run_engine,
    tool_message,
)

ENGINE_DIR = Path(__file__).resolve().parent.parent

SYSTEM = {"role": "system", "content": "dated instructions, PromptVersion"}
USER = {"role": "user", "content": "a korean revenge thriller"}
# finishNudge and searchNudge in backend/assistant/agent.go.
FINISH = (
    "Call present_picks now with the refs of the titles you chose. "
    "Do not answer in plain text."
)
SEARCH = (
    "Use search_catalog or find_similar to find titles in the catalog before "
    "recommending. Reply in plain text only to ask a short question or decline."
)
CAP_RESULT = (
    '{"error":"tool call limit reached; present picks from the results you have"}'
)

DEFINITIONS = [
    {
        "type": "function",
        "function": {
            "name": name,
            "description": f"{name} as Go describes it",
            "parameters": {"type": "object", "properties": {}},
        },
    }
    for name in ("search_catalog", "find_similar", "get_taste_profile", "present_picks")
]

DEFAULT_RESULT = ToolResult('{"titles":[]}', False)
SEARCH_RESULT = ToolResult('{"titles":[{"ref":"t1","title":"Oldboy"}]}', False)
PRESENTED = ToolResult('{"status":"presented"}', False)
NOT_GROUNDED = ToolResult('{"error":"none of those refs came from a tool"}', True)

# Over the 280-character ungrounded cap, with no question mark or decline.
LONG_TEXT = "You will like Oldboy, Memories of Murder and The Chaser. " * 6


def make_request(deadline_ms: int = 60000, **limits: int) -> RunRequest:
    return RunRequest.model_validate(
        {
            "messages": [SYSTEM, USER],
            "nudges": {"finish": FINISH, "search": SEARCH},
            "limits": {
                "max_model_calls": 5,
                "max_tool_calls_per_turn": 4,
                "max_tool_calls_per_run": 8,
                "max_run_tokens": 24000,
                "max_ungrounded_reply": 280,
            }
            | limits,
            "model": {"temperature": 0.3, "max_tokens": 800},
            "tools": {"url": "http://127.0.0.1:8091/", "token": "t" * 43},
            "deadline_ms": deadline_ms,
        }
    )


def tool_call(call_id: str, name: str, arguments: str = "{}") -> dict:
    return {
        "id": call_id,
        "type": "function",
        "function": {"name": name, "arguments": arguments},
    }


def tools_turn(*calls: dict, input_tokens: int = 100, output_tokens: int = 10):
    return Completion(
        message={"role": "assistant", "content": None, "tool_calls": list(calls)},
        text="",
        tool_calls=list(calls),
        finish_reason="tool_calls",
        usage=Usage(input_tokens, output_tokens),
    )


def text_turn(text: str, input_tokens: int = 100, output_tokens: int = 10):
    return Completion(
        message={"role": "assistant", "content": text},
        text=text,
        tool_calls=[],
        finish_reason="stop",
        usage=Usage(input_tokens, output_tokens),
    )


@dataclass
class ModelCall:
    messages: list[dict]
    tools: list[dict]
    temperature: float
    max_tokens: int


Step = Completion | Exception | Callable[[], Awaitable[Completion]]


class ScriptedModel:
    """Answers each call with the next step: a Completion, an exception to
    raise, or an async function to await. It keeps a copy of what each call
    was sent."""

    def __init__(self, *steps: Step) -> None:
        self.steps = list(steps)
        self.calls: list[ModelCall] = []

    async def complete(self, messages, tools, temperature, max_tokens):
        self.calls.append(
            ModelCall(copy.deepcopy(messages), tools, temperature, max_tokens)
        )
        step = self.steps.pop(0)
        if isinstance(step, Exception):
            raise step
        if callable(step):
            return await step()
        return step


class ScriptedTools:
    """The Go tool server. results maps a tool name to its replies in order,
    each a ToolResult, an exception or an async function; rounds are the round
    check replies in order. Unscripted calls get DEFAULT_RESULT and unscripted
    rounds are grounded."""

    def __init__(
        self,
        results: dict[str, list] | None = None,
        rounds: list | None = None,
        list_error: Exception | None = None,
    ) -> None:
        self.results = results or {}
        self.rounds = list(rounds or [])
        self.list_error = list_error
        self.list_calls = 0
        self.round_calls = 0
        self.calls: list[tuple[str, str]] = []

    async def list_tools(self):
        self.list_calls += 1
        if self.list_error is not None:
            raise self.list_error
        return DEFINITIONS

    async def call(self, name, arguments):
        self.calls.append((name, arguments))
        queue = self.results.get(name, [])
        outcome = queue.pop(0) if queue else DEFAULT_RESULT
        if isinstance(outcome, Exception):
            raise outcome
        if callable(outcome):
            return await outcome()
        return outcome

    async def check_round(self):
        self.round_calls += 1
        outcome = self.rounds.pop(0) if self.rounds else RoundReply(False, True)
        if isinstance(outcome, Exception):
            raise outcome
        return outcome


async def run_traced(
    request: RunRequest, model: ScriptedModel, tools: ScriptedTools
) -> tuple[RunReply, list[tuple[str, dict]]]:
    """Run under a recording span and return the reply and the span's
    events."""
    exporter = InMemorySpanExporter()
    provider = TracerProvider()
    provider.add_span_processor(SimpleSpanProcessor(exporter))
    with provider.get_tracer(__name__).start_as_current_span("run"):
        reply = await run_engine(request, model, tools)
    (span,) = exporter.get_finished_spans()
    return reply, [(event.name, dict(event.attributes)) for event in span.events]


def nudge(kind: str) -> tuple[str, dict]:
    return ("cinematch.nudge", {"cinematch.nudge.kind": kind})


async def test_accepted_present_picks_replies_picks():
    model = ScriptedModel(
        tools_turn(tool_call("c1", "search_catalog", '{"query":"revenge"}')),
        tools_turn(
            tool_call("c2", "present_picks", '{"refs":["t1"]}'),
            tool_call("c3", "search_catalog"),
        ),
        text_turn("unused"),
    )
    tools = ScriptedTools(
        results={"search_catalog": [SEARCH_RESULT], "present_picks": [PRESENTED]}
    )

    reply, events = await run_traced(make_request(), model, tools)

    assert reply.kind == PICKS
    assert reply.text == ""
    assert reply.model_calls == 2
    # Accepted picks end the turn, so c3 never reaches Go.
    assert tools.calls == [
        ("search_catalog", '{"query":"revenge"}'),
        ("present_picks", '{"refs":["t1"]}'),
    ]
    # No round check follows accepted picks.
    assert tools.round_calls == 1
    assert tools.list_calls == 1
    assert events == []


async def test_finish_nudge_then_text():
    answer = text_turn("Oldboy is the one to watch.")
    model = ScriptedModel(
        tools_turn(tool_call("c1", "search_catalog")),
        answer,
        text_turn("Oldboy, again."),
    )

    reply, events = await run_traced(make_request(), model, ScriptedTools())

    assert reply.kind == TEXT
    assert reply.text == "Oldboy, again."
    assert reply.model_calls == 3
    assert events == [nudge("finish")]
    assert model.calls[2].messages[-2:] == [
        answer.message,
        {"role": "user", "content": FINISH},
    ]


async def test_long_text_before_tools_gets_the_search_nudge_once():
    first = text_turn(LONG_TEXT)
    model = ScriptedModel(first, text_turn(LONG_TEXT + "Really."))
    tools = ScriptedTools()

    reply, events = await run_traced(make_request(), model, tools)

    assert reply.kind == TEXT
    assert reply.text == LONG_TEXT + "Really."
    assert reply.model_calls == 2
    assert events == [nudge("search")]
    assert model.calls[1].messages == [
        SYSTEM,
        USER,
        first.message,
        {"role": "user", "content": SEARCH},
    ]
    assert tools.calls == []
    assert tools.round_calls == 0


@pytest.mark.parametrize(
    "text",
    [
        "Do you want a film or a series?",
        "Sorry, I can only help you find something to watch.",
        "",
    ],
)
async def test_short_question_decline_or_empty_text_needs_no_nudge(text):
    model = ScriptedModel(text_turn(text))

    reply, events = await run_traced(make_request(), model, ScriptedTools())

    assert reply.kind == TEXT
    assert reply.text == text
    assert reply.model_calls == 1
    assert events == []


async def test_text_is_cleaned_before_the_nudge_check():
    # Over the ungrounded cap as the model wrote it, under it once cleaned.
    question = "Do you want **a film**" + "\n" * 300 + "or a *series*?"
    model = ScriptedModel(text_turn(question))

    reply, events = await run_traced(make_request(), model, ScriptedTools())

    assert reply.kind == TEXT
    assert reply.text == "Do you want a film or a series?"
    assert events == []


async def test_text_of_only_markers_cleans_to_empty_and_needs_no_nudge():
    model = ScriptedModel(text_turn("****"))

    reply, events = await run_traced(make_request(), model, ScriptedTools())

    assert reply.kind == TEXT
    assert reply.text == ""
    assert events == []


async def test_text_reply_is_cut_to_600_runes():
    model = ScriptedModel(
        tools_turn(tool_call("c1", "search_catalog")),
        text_turn("Oldboy."),
        text_turn("🎬" * 700),
    )

    reply, _ = await run_traced(make_request(), model, ScriptedTools())

    assert reply.kind == TEXT
    assert reply.text == "🎬" * 599 + "…"


async def test_per_turn_cap_refuses_calls_but_spares_present_picks():
    turn = tools_turn(
        tool_call("c1", "search_catalog", '{"query":"a"}'),
        tool_call("c2", "find_similar", '{"ref":"t1"}'),
        tool_call("c3", "search_catalog", '{"query":"b"}'),
        tool_call("c4", "present_picks", '{"refs":["t9"]}'),
        tool_call("c5", "find_similar", '{"ref":"t2"}'),
    )
    model = ScriptedModel(
        turn,
        tools_turn(tool_call("c6", "present_picks", '{"refs":["t1"]}')),
    )
    tools = ScriptedTools(
        results={
            "search_catalog": [SEARCH_RESULT],
            "present_picks": [NOT_GROUNDED, PRESENTED],
        }
    )

    reply, _ = await run_traced(make_request(max_tool_calls_per_turn=2), model, tools)

    assert reply.kind == PICKS
    assert tools.calls == [
        ("search_catalog", '{"query":"a"}'),
        ("find_similar", '{"ref":"t1"}'),
        ("present_picks", '{"refs":["t9"]}'),
        ("present_picks", '{"refs":["t1"]}'),
    ]
    assert model.calls[1].messages[2:] == [
        turn.message,
        {"role": "tool", "tool_call_id": "c1", "content": SEARCH_RESULT.text},
        {"role": "tool", "tool_call_id": "c2", "content": DEFAULT_RESULT.text},
        {"role": "tool", "tool_call_id": "c3", "content": CAP_RESULT},
        {"role": "tool", "tool_call_id": "c4", "content": NOT_GROUNDED.text},
        {"role": "tool", "tool_call_id": "c5", "content": CAP_RESULT},
    ]


@pytest.mark.parametrize(
    "refused",
    [
        NOT_GROUNDED,
        ToolResult('{"status":"presented"}', True),
        ToolResult('{"status":"pending"}', False),
    ],
)
async def test_refused_present_picks_lets_the_model_try_again(refused):
    model = ScriptedModel(
        tools_turn(tool_call("c1", "search_catalog")),
        tools_turn(tool_call("c2", "present_picks", '{"refs":["t9"]}')),
        tools_turn(tool_call("c3", "present_picks", '{"refs":["t1"]}')),
    )
    tools = ScriptedTools(results={"present_picks": [refused, PRESENTED]})

    reply, _ = await run_traced(make_request(), model, tools)

    assert reply.kind == PICKS
    assert reply.model_calls == 3
    assert model.calls[2].messages[-1] == {
        "role": "tool",
        "tool_call_id": "c2",
        "content": refused.text,
    }
    assert tools.round_calls == 2


async def test_round_end_replies_ended():
    model = ScriptedModel(
        tools_turn(tool_call("c1", "search_catalog")), text_turn("unused")
    )
    tools = ScriptedTools(rounds=[RoundReply(end=True, grounded=True)])

    reply, _ = await run_traced(make_request(), model, tools)

    assert reply.kind == ENDED
    assert reply.text == ""
    assert reply.model_calls == 1
    assert len(model.calls) == 1


async def test_round_grounded_switches_the_nudge():
    model = ScriptedModel(
        tools_turn(tool_call("c1", "get_taste_profile")),
        text_turn(LONG_TEXT),
        tools_turn(tool_call("c2", "search_catalog")),
        text_turn(LONG_TEXT),
        text_turn("Oldboy."),
    )
    tools = ScriptedTools(
        rounds=[RoundReply(end=False, grounded=False), RoundReply(False, True)]
    )

    reply, events = await run_traced(make_request(), model, tools)

    assert reply.kind == TEXT
    assert reply.text == "Oldboy."
    assert events == [nudge("search"), nudge("finish")]
    assert model.calls[2].messages[-1] == {"role": "user", "content": SEARCH}
    assert model.calls[4].messages[-1] == {"role": "user", "content": FINISH}


@pytest.mark.parametrize(
    "rounds, kind",
    [
        # grounded starts false, so the failed first check leaves it false.
        ([None], "search"),
        ([RoundReply(end=False, grounded=True), None], "finish"),
    ],
)
async def test_failed_round_check_keeps_grounded(rounds, kind):
    turns = [
        tools_turn(tool_call(f"c{i}", "search_catalog")) for i in range(len(rounds))
    ]
    model = ScriptedModel(*turns, text_turn(LONG_TEXT), text_turn("Oldboy."))
    tools = ScriptedTools(rounds=rounds)

    reply, events = await run_traced(make_request(), model, tools)

    assert reply.kind == TEXT
    assert events == [("cinematch.round_check_failed", {}), nudge(kind)]


async def test_model_call_cap_gives_up():
    # Nine rounds take more graph steps than LangGraph's default limit of 25.
    turns = [tools_turn(tool_call(f"c{i}", "search_catalog")) for i in range(9)]
    model = ScriptedModel(*turns, text_turn("unused"))
    tools = ScriptedTools()

    reply, events = await run_traced(make_request(max_model_calls=9), model, tools)

    assert reply.kind == GAVE_UP
    assert reply.text == ""
    assert reply.model_calls == 9
    assert len(model.calls) == 9
    assert tools.round_calls == 9
    assert events == [("cinematch.model_call_cap", {})]


async def test_model_call_cap_after_a_nudge_gives_up():
    model = ScriptedModel(text_turn(LONG_TEXT), text_turn("unused"))

    reply, events = await run_traced(
        make_request(max_model_calls=1), model, ScriptedTools()
    )

    assert reply.kind == GAVE_UP
    assert reply.model_calls == 1
    assert events == [nudge("search"), ("cinematch.model_call_cap", {})]


@pytest.mark.parametrize(
    "max_run_tokens, kind, calls, events",
    [
        # 1100 used plus 1000 last input equals the cap: the call goes ahead.
        (2100, PICKS, 2, []),
        (2099, GAVE_UP, 1, [("cinematch.run_token_cap", {})]),
    ],
)
async def test_token_cap_boundary(max_run_tokens, kind, calls, events):
    model = ScriptedModel(
        tools_turn(
            tool_call("c1", "search_catalog"), input_tokens=1000, output_tokens=100
        ),
        tools_turn(tool_call("c2", "present_picks", '{"refs":["t1"]}')),
    )
    tools = ScriptedTools(results={"present_picks": [PRESENTED]})

    reply, got_events = await run_traced(
        make_request(max_run_tokens=max_run_tokens), model, tools
    )

    assert reply.kind == kind
    assert reply.model_calls == calls
    assert got_events == events


@pytest.mark.parametrize("hang_in", ["model", "tool"])
async def test_deadline_gives_up_with_the_usage_so_far(hang_in):
    cancelled = asyncio.Event()

    async def hang():
        try:
            await asyncio.sleep(30)
        except asyncio.CancelledError:
            cancelled.set()
            raise

    first = tools_turn(
        tool_call("c1", "search_catalog"), input_tokens=500, output_tokens=50
    )
    if hang_in == "model":
        model = ScriptedModel(first, hang)
        tools = ScriptedTools()
    else:
        model = ScriptedModel(first)
        tools = ScriptedTools(results={"search_catalog": [hang]})

    started = asyncio.get_running_loop().time()
    reply, events = await run_traced(make_request(deadline_ms=200), model, tools)
    elapsed = asyncio.get_running_loop().time() - started

    assert reply.kind == GAVE_UP
    assert reply.usage == Usage(500, 50)
    assert events == [("cinematch.deadline", {})]
    assert cancelled.is_set()
    assert elapsed < 5
    if hang_in == "model":
        # Go counts a call the deadline cancelled, with the time it took.
        assert reply.model_calls == 2
        assert reply.model_ms >= 100
    else:
        assert reply.model_calls == 1


def failing_model() -> ScriptedModel:
    return ScriptedModel(
        tools_turn(
            tool_call("c1", "search_catalog"), input_tokens=300, output_tokens=30
        ),
        ModelError("rate_limited"),
        text_turn("unused"),
    )


async def test_unknown_tool_gets_go_s_error_without_reaching_go():
    model = ScriptedModel(
        tools_turn(
            tool_call("c1", "delete_everything"),
            tool_call("c2", "search_catalog", '{"query":"revenge"}'),
        ),
        text_turn("Films or series?"),
    )
    tools = ScriptedTools(rounds=[RoundReply(False, False)])

    reply, _ = await run_traced(make_request(), model, tools)

    assert reply.kind == TEXT
    assert tools.calls == [("search_catalog", '{"query":"revenge"}')]
    sent = model.calls[1].messages
    assert sent[-2] == tool_message(
        "c1", '{"error":"unknown tool; use one of the tools provided"}'
    )


async def test_tool_server_failure_replies_error_with_the_usage_so_far():
    model = ScriptedModel(
        tools_turn(tool_call("c1", "search_catalog"), input_tokens=500),
    )
    tools = ScriptedTools(results={"search_catalog": [ConnectionError("gone")]})

    reply, events = await run_traced(make_request(), model, tools)

    assert reply.kind == ERROR
    assert reply.error_code == "engine_error"
    assert reply.usage == Usage(500, 10)
    assert reply.model_calls == 1
    assert ("cinematch.engine_error", {"error.type": "ConnectionError"}) in events


async def test_model_error_replies_its_code_without_retrying():
    model = failing_model()

    reply, _ = await run_traced(make_request(), model, ScriptedTools())

    assert reply.kind == ERROR
    assert reply.error_code == "rate_limited"
    assert reply.text == ""
    assert reply.usage == Usage(300, 30)
    # Go counts the failed call too.
    assert reply.model_calls == 2
    assert len(model.calls) == 2


async def test_graph_state_counts_match_the_reply():
    request = make_request()
    reply, _ = await run_traced(request, failing_model(), ScriptedTools())

    graph = build_graph(failing_model(), ScriptedTools())
    final = await graph.ainvoke(initial_state(request))

    assert reply_from_state(final) == reply


@pytest.mark.parametrize(
    "refused_at, model_calls",
    [("list_tools", 0), ("call", 1), ("present_picks", 1), ("check_round", 1)],
)
async def test_tools_unauthorized_replies_error(refused_at, model_calls):
    if refused_at == "present_picks":
        turn = tools_turn(tool_call("c1", "present_picks", '{"refs":["t1"]}'))
    else:
        turn = tools_turn(
            tool_call("c1", "search_catalog"), tool_call("c2", "find_similar")
        )
    model = ScriptedModel(turn, text_turn("unused"))
    tools = ScriptedTools(
        results={
            "search_catalog": [ToolsUnauthorized()] if refused_at == "call" else [],
            "present_picks": [ToolsUnauthorized()],
        },
        rounds=[ToolsUnauthorized()] if refused_at == "check_round" else [],
        list_error=ToolsUnauthorized() if refused_at == "list_tools" else None,
    )

    reply, _ = await run_traced(make_request(), model, tools)

    assert reply.kind == ERROR
    assert reply.error_code == "tools_unauthorized"
    assert reply.model_calls == model_calls
    assert len(model.calls) == model_calls
    if refused_at == "call":
        assert tools.calls == [("search_catalog", "{}")]
        assert tools.round_calls == 0


class FakeClock:
    def __init__(self) -> None:
        self.now = 0.0

    def __call__(self) -> float:
        return self.now


async def test_reply_sums_usage_calls_and_whole_milliseconds(monkeypatch):
    clock = FakeClock()
    monkeypatch.setattr(engine_graph, "perf_counter", clock)

    def taking(seconds: float, completion: Completion):
        async def step():
            clock.now += seconds
            return completion

        return step

    model = ScriptedModel(
        taking(
            0.0305,
            tools_turn(
                tool_call("c1", "search_catalog"), input_tokens=1200, output_tokens=40
            ),
        ),
        taking(0.0129, text_turn("Oldboy.", input_tokens=1500, output_tokens=25)),
        taking(
            0.0071,
            tools_turn(
                tool_call("c2", "present_picks", '{"refs":["t1"]}'),
                input_tokens=1700,
                output_tokens=15,
            ),
        ),
    )
    tools = ScriptedTools(results={"present_picks": [PRESENTED]})

    reply, _ = await run_traced(make_request(), model, tools)

    assert reply.kind == PICKS
    assert reply.usage == Usage(4400, 80)
    assert reply.model_calls == 3
    # Each call is truncated before summing, as Go does: 30 + 12 + 7.
    assert reply.model_ms == 49


async def test_messages_sent_on_each_call():
    ungrounded = text_turn(LONG_TEXT)
    searching = tools_turn(
        tool_call("c1", "search_catalog", '{"query":"korean revenge"}'),
        tool_call("c2", "present_picks", '{"refs":["t9"]}'),
    )
    answer = text_turn("Oldboy is the one.")
    model = ScriptedModel(
        ungrounded,
        searching,
        answer,
        tools_turn(tool_call("c3", "present_picks", '{"refs":["t1"]}')),
    )
    tools = ScriptedTools(
        results={
            "search_catalog": [SEARCH_RESULT],
            "present_picks": [NOT_GROUNDED, PRESENTED],
        }
    )

    reply, _ = await run_traced(make_request(), model, tools)

    first = [SYSTEM, USER]
    second = first + [ungrounded.message, {"role": "user", "content": SEARCH}]
    third = second + [
        searching.message,
        {"role": "tool", "tool_call_id": "c1", "content": SEARCH_RESULT.text},
        {"role": "tool", "tool_call_id": "c2", "content": NOT_GROUNDED.text},
    ]
    fourth = third + [answer.message, {"role": "user", "content": FINISH}]
    assert reply.kind == PICKS
    assert [call.messages for call in model.calls] == [first, second, third, fourth]
    for call in model.calls:
        assert call.tools == DEFINITIONS
        assert call.temperature == 0.3
        assert call.max_tokens == 800
    assert tools.list_calls == 1


async def test_harness_supplies_tool_results_through_interrupts():
    first = tools_turn(tool_call("c1", "search_catalog", '{"query":"revenge"}'))
    picks = tools_turn(tool_call("c2", "present_picks", '{"refs":["t1"]}'))
    model = ScriptedModel(first, text_turn("Oldboy."), picks)
    tools = ScriptedTools()
    graph = build_graph(
        model, tools, interrupt_before_tools=True, checkpointer=InMemorySaver()
    )
    config = {"configurable": {"thread_id": "harness"}}

    await graph.ainvoke(initial_state(make_request()), config)
    paused = await graph.aget_state(config)
    assert paused.next == (TOOLS_NODE,)
    assert paused.values["pending_calls"] == first.tool_calls

    recorded = tool_message("c1", SEARCH_RESULT.text)
    await graph.aupdate_state(config, {"messages": [recorded]}, as_node=TOOLS_NODE)
    await graph.ainvoke(None, config)
    paused = await graph.aget_state(config)
    # The round check came back grounded, so the text got the finish nudge
    # and the model then asked for present_picks.
    assert paused.next == (TOOLS_NODE,)
    assert paused.values["pending_calls"] == picks.tool_calls
    assert model.calls[1].messages[-2:] == [first.message, recorded]
    assert model.calls[2].messages[-1] == {"role": "user", "content": FINISH}

    await graph.aupdate_state(config, {"kind": PICKS}, as_node=TOOLS_NODE)
    await graph.ainvoke(None, config)
    finished = await graph.aget_state(config)
    assert finished.next == ()

    reply = reply_from_state(finished.values)
    assert reply.kind == PICKS
    assert reply.model_calls == 3
    assert reply.usage == Usage(300, 30)
    # The harness answered every tool call; only the round check reached Go.
    assert tools.calls == []
    assert tools.round_calls == 1
    assert tools.list_calls == 1


def test_interrupting_needs_a_checkpointer():
    with pytest.raises(ValueError, match="checkpointer"):
        build_graph(ScriptedModel(), ScriptedTools(), interrupt_before_tools=True)


@pytest.mark.parametrize(
    "preset",
    [{}]
    + [
        {name: "true"}
        for name in (
            "LANGSMITH_TRACING_V2",
            "LANGCHAIN_TRACING_V2",
            "LANGSMITH_TRACING",
            "LANGCHAIN_TRACING",
        )
    ],
)
def test_package_turns_langsmith_tracing_off_before_langgraph_loads(preset):
    env = {
        key: value
        for key, value in os.environ.items()
        if not key.startswith(("LANGSMITH_", "LANGCHAIN_"))
    } | preset
    script = (
        "import json, os, sys\n"
        "import cinematch_engine\n"
        "loaded = 'langgraph' in sys.modules\n"
        "import cinematch_engine.graph\n"
        "from langsmith.utils import tracing_is_enabled\n"
        "print(json.dumps([loaded, tracing_is_enabled()]))\n"
    )
    out = subprocess.run(
        [sys.executable, "-c", script],
        cwd=ENGINE_DIR,
        env=env,
        capture_output=True,
        text=True,
        check=True,
    )
    assert json.loads(out.stdout) == [False, False]
