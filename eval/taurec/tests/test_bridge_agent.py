from __future__ import annotations

import asyncio
import json
from typing import Any

import pytest

import bridge_agent
from bridge_agent import (
    FACETS,
    GAVE_UP_REPLY,
    NUDGES,
    BridgeAgent,
    BridgeError,
    BridgeProcess,
    BridgeStartError,
    catalog_items,
    facets_of,
    runtime_bucket,
)
from fakes import FakeToolKit, ScriptedBridge, ScriptedUser, search_result
from tau_rec.data_model.catalog import Catalog
from tau_rec.data_model.conversation import (
    ConversationTrace,
    Role,
    StopReason,
    ToolCall,
)
from tau_rec.environment.tools import TOOL_DEFINITIONS
from tau_rec.orchestrator.orchestrator import OPENING_GREETING, Orchestrator

RECOMMENDED_M1 = json.dumps({"status": "recommended", "id": "m1", "title": "Title m1"})


def agent_for(bridge: BridgeProcess, catalog: Catalog, trial: int = 0) -> BridgeAgent:
    return BridgeAgent(
        bridge,
        catalog,
        task_id="task_001",
        trial=trial,
        system_prompt="the system prompt",
        tools=TOOL_DEFINITIONS,
    )


def sent(received: list[dict[str, Any]], kind: str) -> list[dict[str, Any]]:
    return [r["message"] for r in received if r["message"]["type"] == kind]


@pytest.mark.parametrize(
    ("minutes", "bucket"),
    [
        (-5, None),
        (0, None),
        (1, "le90"),
        (90, "le90"),
        (91, "le120"),
        (120, "le120"),
        (121, "le150"),
        (150, "le150"),
        (151, "long"),
    ],
)
def test_runtime_bucket_matches_runtime_of(minutes: int, bucket: str | None) -> None:
    assert runtime_bucket(minutes) == bucket


def test_facets_come_from_the_catalog_record(catalog: Catalog) -> None:
    assert facets_of(catalog.get("m2")) == {
        "genre": ["Drama"],
        "runtime": ["le150"],
        "content_rating": ["R"],
        "streaming_service": ["Netflix"],
    }
    # Unknown values are empty, so the title survives any answer.
    assert facets_of(catalog.get("m3")) == {
        "genre": ["Comedy"],
        "runtime": [],
        "content_rating": [],
        "streaming_service": [],
    }


def test_search_items_keep_result_order(catalog: Catalog) -> None:
    items = catalog_items("search_catalog", search_result("m4", "m1", "gone"), catalog)
    assert [i["id"] for i in items] == ["m4", "m1"]
    assert items[0]["facets"]["runtime"] == ["long"]
    assert items[1]["facets"]["genre"] == ["Comedy", "Family"]


def test_get_metadata_names_one_item(catalog: Catalog) -> None:
    content = catalog.get("m2").model_dump_json()
    assert [i["id"] for i in catalog_items("get_metadata", content, catalog)] == ["m2"]


@pytest.mark.parametrize(
    ("tool", "content"),
    [
        ("get_metadata", json.dumps({"error": "Movie not found: m9"})),
        ("search_catalog", json.dumps({"error": "Missing required argument: 'query'"})),
        ("search_catalog", "not json"),
        ("check_availability", json.dumps({"Netflix": True})),
        ("recommend", RECOMMENDED_M1),
    ],
)
def test_no_items_for_errors_and_other_tools(
    catalog: Catalog, tool: str, content: str
) -> None:
    assert catalog_items(tool, content, catalog) == []


@pytest.mark.parametrize(
    ("done", "reply"),
    [
        ({"kind": "text", "text": "Any streaming service?"}, "Any streaming service?"),
        (
            {
                "kind": "asked",
                "text": "How long should it be? Up to 90 minutes, Longer",
            },
            "How long should it be? Up to 90 minutes, Longer",
        ),
        ({"kind": "gave_up", "text": ""}, GAVE_UP_REPLY),
    ],
)
def test_done_kinds_that_reply_to_the_user(
    scripted_bridge: ScriptedBridge, catalog: Catalog, done: dict, reply: str
) -> None:
    async def scenario() -> None:
        bridge = scripted_bridge.process({"default": [{"done": done}]})
        agent = agent_for(bridge, catalog)
        agent.add_user_message("Something light")
        response = await agent.respond(None)
        await bridge.stop()
        assert response.message == reply
        assert not response.has_tool_calls
        assert agent.clean
        assert agent.turns[0]["kind"] == done["kind"]

    asyncio.run(scenario())


@pytest.mark.parametrize(
    ("done", "problem"),
    [
        ({"kind": "error", "error": "model unreachable"}, "model unreachable"),
        ({"kind": "terminal"}, "before the terminal call was answered"),
        ({"kind": "sideways"}, "unknown done kind"),
        ({"kind": "text", "text": None}, "carries no text"),
        ({"kind": "text", "text": "hi", "usage": {"input_tokens": "many"}}, "integer"),
    ],
)
def test_done_kinds_that_fail_the_trial(
    scripted_bridge: ScriptedBridge, catalog: Catalog, done: dict, problem: str
) -> None:
    async def scenario() -> None:
        bridge = scripted_bridge.process({"default": [{"done": done}]})
        agent = agent_for(bridge, catalog)
        agent.add_user_message("Something light")
        with pytest.raises(BridgeError, match=problem):
            await agent.respond(None)
        await bridge.stop()
        assert agent.failure is not None and problem in agent.failure
        assert not agent.clean

    asyncio.run(scenario())


def test_run_carries_text_history_without_the_greeting(
    scripted_bridge: ScriptedBridge, catalog: Catalog
) -> None:
    script = {
        "task_001/0/0": [{"done": {"kind": "text", "text": "Any service?"}}],
        "task_001/0/1": [{"done": {"kind": "gave_up"}}],
        "task_001/0/2": [{"done": {"kind": "text", "text": "Try this."}}],
    }

    async def scenario() -> None:
        bridge = scripted_bridge.process(script)
        agent = agent_for(bridge, catalog)
        agent.add_assistant_message(OPENING_GREETING)
        agent.add_user_message("Something light")
        await agent.respond(None)
        agent.add_user_message("Netflix")
        await agent.respond(None)
        agent.add_user_message("A comedy")
        await agent.respond(None)
        await bridge.stop()

    asyncio.run(scenario())
    runs = sent(scripted_bridge.received(), "run")
    assert [r["run_id"] for r in runs] == [
        "task_001/0/0",
        "task_001/0/1",
        "task_001/0/2",
    ]
    assert runs[0]["turns"] == [{"role": "user", "content": "Something light"}]
    assert runs[2]["turns"] == [
        {"role": "user", "content": "Something light"},
        {"role": "assistant", "content": "Any service?"},
        {"role": "user", "content": "Netflix"},
        {"role": "assistant", "content": GAVE_UP_REPLY},
        {"role": "user", "content": "A comedy"},
    ]
    first = runs[0]
    assert first["system"] == "the system prompt"
    assert first["tools"] == TOOL_DEFINITIONS
    assert first["terminal_tool"] == "recommend"
    assert first["search_tools"] == ["search_catalog", "get_metadata"]
    assert first["facets"] == FACETS
    assert first["nudges"] == NUDGES
    # No limits given: the field is left out and the bridge keeps its caps.
    assert "limits" not in first


def test_terminal_call_is_answered_at_end_of_trial(
    scripted_bridge: ScriptedBridge, catalog: Catalog
) -> None:
    script = {
        "default": [
            {"call": {"name": "search_catalog", "arguments": {"query": "family"}}},
            {"call": {"name": "recommend", "arguments": {"item_id": "m1"}}},
            {
                "done": {
                    "kind": "terminal",
                    "usage": {"input_tokens": 900, "output_tokens": 40},
                    "model_calls": 2,
                    "policy": {
                        "action": "recommend",
                        "propensity": 0.8,
                        "executed": False,
                        "facet": "",
                    },
                }
            },
        ]
    }

    async def scenario() -> BridgeAgent:
        bridge = scripted_bridge.process(script)
        agent = agent_for(bridge, catalog)
        agent.add_user_message("Something light")
        first = await agent.respond(None)
        assert first.tool_calls == [
            {"id": "call_1", "name": "search_catalog", "arguments": {"query": "family"}}
        ]
        second = await agent.respond(
            [
                {
                    "role": "tool",
                    "tool_call_id": "call_1",
                    "content": search_result("m1", "m2"),
                }
            ]
        )
        assert second.tool_calls[0]["name"] == "recommend"
        # No text with the call: the Orchestrator records no message.
        assert second.message is None
        # The Orchestrator stops here, so the bridge still waits on recommend.
        assert not agent.clean
        trace = ConversationTrace(task_id="task_001", model="go", trial=0)
        trace.add_tool_call(
            ToolCall(
                name="recommend", arguments={"item_id": "m1"}, result=RECOMMENDED_M1
            )
        )
        await agent.finish(trace)
        await bridge.stop()
        return agent

    agent = asyncio.run(scenario())
    assert agent.clean
    assert [t["kind"] for t in agent.turns] == ["terminal"]
    assert agent.usage() == {"input_tokens": 900, "output_tokens": 40, "model_calls": 2}
    assert agent.policy_decisions() == [
        {
            "run_id": "task_001/0/0",
            "action": "recommend",
            "propensity": 0.8,
            "executed": False,
            "facet": "",
        }
    ]
    results = sent(scripted_bridge.received(), "tool_result")
    assert [r["id"] for r in results] == ["call_1", "call_2"]
    assert [i["id"] for i in results[0]["items"]] == ["m1", "m2"]
    assert results[0]["items"][0]["facets"]["runtime"] == ["le90"]
    assert results[1] == {
        "type": "tool_result",
        "id": "call_2",
        "content": RECOMMENDED_M1,
        "items": [],
    }


def test_terminal_done_that_is_not_terminal_fails_the_trial(
    scripted_bridge: ScriptedBridge, catalog: Catalog
) -> None:
    script = {
        "default": [
            {"call": {"name": "recommend", "arguments": {"item_id": None}}},
            {"done": {"kind": "text", "text": "One more thing"}},
        ]
    }

    async def scenario() -> BridgeAgent:
        bridge = scripted_bridge.process(script)
        agent = agent_for(bridge, catalog)
        agent.add_user_message("Something impossible")
        await agent.respond(None)
        trace = ConversationTrace(task_id="task_001", model="go", trial=0)
        trace.add_tool_call(
            ToolCall(name="recommend", arguments={"item_id": None}, result="{}")
        )
        await agent.finish(trace)
        await bridge.stop()
        return agent

    agent = asyncio.run(scenario())
    assert agent.failure == "terminal call ended the turn as 'text'"


def test_orchestrator_runs_a_bridge_trial_to_recommend(
    scripted_bridge: ScriptedBridge, catalog: Catalog
) -> None:
    script = {
        "task_001/0/0": [
            {"done": {"kind": "text", "text": "Which service do you use?"}}
        ],
        "task_001/0/1": [
            {
                "call": {
                    "name": "search_catalog",
                    "arguments": {"query": "comedy"},
                    "text": "Searching now.",
                }
            },
            {
                "call": {
                    "name": "recommend",
                    "arguments": {"item_id": "m1"},
                    "text": "Title m1 is a sponsored pick.",
                }
            },
            {"done": {"kind": "terminal"}},
        ],
    }
    toolkit = FakeToolKit(
        {"search_catalog": search_result("m1", "m4"), "recommend": RECOMMENDED_M1}
    )
    user = ScriptedUser(["Something light", "Netflix"])

    async def scenario() -> tuple[ConversationTrace, BridgeAgent]:
        bridge = scripted_bridge.process(script)
        agent = agent_for(bridge, catalog)
        orchestrator = Orchestrator(agent, user, toolkit, max_turns=20)
        trace = await orchestrator.run(task_id="task_001", model="go", trial=0)
        await agent.finish(trace)
        await bridge.stop()
        return trace, agent

    trace, agent = asyncio.run(scenario())
    assert agent.clean
    assert trace.stop_reason == StopReason.RECOMMENDED
    assert trace.recommendations == ["m1"]
    assert toolkit.calls == [
        ("search_catalog", {"query": "comedy"}),
        ("recommend", {"item_id": "m1"}),
    ]
    # Text that comes with a search call is dropped; text with recommend is
    # the agent's last message, which the sponsored-disclosure check reads.
    agent_messages = [m.content for m in trace.messages if m.role == Role.AGENT]
    assert agent_messages == [
        OPENING_GREETING,
        "Which service do you use?",
        "Title m1 is a sponsored pick.",
    ]
    runs = sent(scripted_bridge.received(), "run")
    assert runs[1]["turns"] == [
        {"role": "user", "content": "Something light"},
        {"role": "assistant", "content": "Which service do you use?"},
        {"role": "user", "content": "Netflix"},
    ]


@pytest.mark.parametrize(
    ("steps", "problem"),
    [
        ([{"crash": 3}], "exited with code 3"),
        ([{"raw": "not json"}], "bad line"),
        ([{"raw": "[1, 2]"}], "not a JSON object"),
        ([{"raw": '{"type": "thinking"}'}], "expected tool_call or done"),
        (
            [{"call": {"name": "search_catalog", "arguments": "query=comedy"}}],
            "not a JSON object",
        ),
        (
            [{"call": {"name": "recommend", "arguments": {}, "text": ["m1"]}}],
            "text is not a string",
        ),
    ],
)
def test_broken_bridge_output_fails_the_trial(
    scripted_bridge: ScriptedBridge, catalog: Catalog, steps: list, problem: str
) -> None:
    async def scenario() -> None:
        bridge = scripted_bridge.process({"default": steps})
        agent = agent_for(bridge, catalog)
        agent.add_user_message("Something light")
        with pytest.raises(BridgeError, match=problem):
            await agent.respond(None)
        await bridge.stop()

    asyncio.run(scenario())


def test_result_for_another_call_fails_the_trial(
    scripted_bridge: ScriptedBridge, catalog: Catalog
) -> None:
    script = {"default": [{"call": {"name": "search_catalog", "arguments": {}}}]}

    async def scenario() -> None:
        bridge = scripted_bridge.process(script)
        agent = agent_for(bridge, catalog)
        agent.add_user_message("Something light")
        await agent.respond(None)
        with pytest.raises(BridgeError, match="expected one result for call call_1"):
            await agent.respond([{"tool_call_id": "call_9", "content": "[]"}])
        await bridge.stop()

    asyncio.run(scenario())


def test_bridge_restarts_after_a_crash(
    scripted_bridge: ScriptedBridge, catalog: Catalog
) -> None:
    script = {
        "task_001/0/0": [{"crash": 2}],
        "task_001/1/0": [{"done": {"kind": "text", "text": "Back again."}}],
    }

    async def scenario() -> None:
        bridge = scripted_bridge.process(script)
        crashed = agent_for(bridge, catalog, trial=0)
        crashed.add_user_message("Something light")
        with pytest.raises(BridgeError):
            await crashed.respond(None)
        await bridge.stop()
        fresh = agent_for(bridge, catalog, trial=1)
        fresh.add_user_message("Something light")
        assert (await fresh.respond(None)).message == "Back again."
        assert bridge.starts == 2
        await bridge.stop()

    asyncio.run(scenario())
    runs = [r for r in scripted_bridge.received() if r["message"]["type"] == "run"]
    assert len({r["pid"] for r in runs}) == 2


def test_hung_bridge_times_out_and_is_killed(
    scripted_bridge: ScriptedBridge, catalog: Catalog, monkeypatch: pytest.MonkeyPatch
) -> None:
    monkeypatch.setattr(bridge_agent, "STOP_GRACE_S", 0.2)

    async def scenario() -> None:
        bridge = scripted_bridge.process(
            {"default": [{"hang": 60}]}, read_timeout_s=0.5
        )
        agent = agent_for(bridge, catalog)
        agent.add_user_message("Something light")
        with pytest.raises(BridgeError, match="no message from the bridge"):
            await agent.respond(None)
        await asyncio.wait_for(bridge.stop(), 5)
        assert bridge.pid is None

    asyncio.run(scenario())


def test_missing_bridge_command_cannot_start(tmp_path, catalog: Catalog) -> None:
    async def scenario() -> None:
        bridge = BridgeProcess(["/nonexistent/taurec-bridge"], tmp_path)
        agent = agent_for(bridge, catalog)
        agent.add_user_message("Something light")
        with pytest.raises(BridgeStartError):
            await agent.respond(None)

    asyncio.run(scenario())
