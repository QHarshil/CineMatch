"""The τ-Rec bridge against a scripted model and a fake runner over in-memory
streams. Each case follows "Bridge protocol" in eval/taurec/README.md."""

import copy
import json
import subprocess
import sys
from collections import deque
from pathlib import Path

import pytest

from cinematch_engine.contracts import Completion, ModelError, ModelSettings, Usage
from cinematch_engine.graph import (
    TOOL_CAP_RESULT,
    UNKNOWN_TOOL_RESULT,
    tool_message,
)
from cinematch_engine.harness import (
    RUN_FINISHED_RESULT,
    Bridge,
    ReplyRecorder,
    RunMessage,
    TurnTools,
    go_error_result,
    parse_args,
    tool_arguments,
)

ENGINE_DIR = Path(__file__).resolve().parent.parent

SETTINGS = ModelSettings(temperature=0.0, max_tokens=800)
SYSTEM = "τ-Rec's filled-in agent system prompt"
ASK = {"role": "user", "content": "Something light for a family night"}
FINISH = "Call recommend now with the item_id you chose."
SEARCH = "Use search_catalog or get_metadata to find titles first."

TOOLS = [
    {
        "type": "function",
        "function": {
            "name": name,
            "description": f"{name} as τ-Rec describes it",
            "parameters": {"type": "object", "properties": {}},
        },
    }
    for name in ("search_catalog", "get_metadata", "recommend")
]

UNGROUNDED = (
    '{{"error":"item_id {} did not come from a tool result in this turn. Use '
    'search_catalog or get_metadata first, or recommend a title they returned."}}'
)

# Over the 280-character ungrounded cap, with no question mark or decline.
LONG_TEXT = "You will like Paddington 2, Hugo and The Iron Giant. " * 6


def run_message(**fields) -> dict:
    return {
        "type": "run",
        "run_id": "task_001/0/2",
        "system": SYSTEM,
        "tools": TOOLS,
        "terminal_tool": "recommend",
        "search_tools": ["search_catalog", "get_metadata"],
        "turns": [ASK],
        "facets": [{"name": "genre", "question": "Which is closest?"}],
        "nudges": {"finish": FINISH, "search": SEARCH},
    } | fields


def hits(*ids: str, content: str = "matching titles") -> dict:
    return {
        "content": content,
        "items": [{"id": item_id, "facets": {"genre": ["Family"]}} for item_id in ids],
    }


def call(call_id: str, name: str, arguments: str = "{}") -> dict:
    return {
        "id": call_id,
        "type": "function",
        "function": {"name": name, "arguments": arguments},
    }


def tools_turn(
    *calls: dict, text: str = "", input_tokens: int = 100, output_tokens: int = 10
):
    return Completion(
        message={"role": "assistant", "content": text, "tool_calls": list(calls)},
        text=text,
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


def tool_call_line(call_id: str, name: str, arguments: dict) -> dict:
    return {"type": "tool_call", "id": call_id, "name": name, "arguments": arguments}


def terminal_line(call_id: str, arguments: dict, text: str = "") -> dict:
    return tool_call_line(call_id, "recommend", arguments) | {"text": text}


def turn_tools(runner: "FakeRunner", **fields) -> TurnTools:
    return TurnTools(
        RunMessage.model_validate(run_message(**fields)),
        ReplyRecorder(ScriptedModel()),
        runner.read_line,
        runner.write_line,
    )


def done_line(kind: str, calls: int, text: str = "", **extra) -> dict:
    return {
        "type": "done",
        "kind": kind,
        "text": text,
        "usage": {"input_tokens": 100 * calls, "output_tokens": 10 * calls},
        "model_calls": calls,
        "policy": None,
    } | extra


class ScriptedModel:
    """Answers each call with the next step, a Completion or an exception to
    raise, and keeps a copy of the messages each call was sent."""

    def __init__(self, *steps: Completion | Exception) -> None:
        self.steps = list(steps)
        self.calls: list[dict] = []

    async def complete(self, messages, tools, temperature, max_tokens):
        self.calls.append(
            {
                "messages": copy.deepcopy(messages),
                "tools": tools,
                "temperature": temperature,
                "max_tokens": max_tokens,
            }
        )
        step = self.steps.pop(0)
        if isinstance(step, Exception):
            raise step
        return step

    def sent(self, index: int) -> list[dict]:
        return self.calls[index]["messages"]


def encode(message: dict | bytes) -> bytes:
    if isinstance(message, bytes):
        return message
    return json.dumps(message).encode() + b"\n"


class FakeRunner:
    """τ-Rec's runner over in-memory streams. It sends each run once the last
    one is done, answers each tool_call with the next scripted result for its
    tool, and closes the input when it has nothing more to send. A run or a
    scripted result given as bytes is sent as it is, one line at a time. A
    scripted result is otherwise the tool_result fields to send, or None to
    close the input instead of answering."""

    def __init__(
        self, *runs: dict | bytes, results: dict[str, list] | None = None
    ) -> None:
        self.runs = deque(runs)
        self.results = {name: deque(queue) for name, queue in (results or {}).items()}
        self.pending: deque[bytes] = deque()
        self.received: list[dict] = []
        self.closed = False
        self._send_next_run()

    def _send(self, message: dict | bytes) -> None:
        self.pending.extend(encode(message).splitlines(keepends=True))

    def _send_next_run(self) -> None:
        if self.runs:
            self._send(self.runs.popleft())

    async def read_line(self) -> bytes:
        if self.closed or not self.pending:
            return b""
        return self.pending.popleft()

    def write_line(self, line: bytes) -> None:
        assert line.endswith(b"\n") and line.count(b"\n") == 1
        message = json.loads(line)
        self.received.append(message)
        if message["type"] == "done":
            self._send_next_run()
            return
        queue = self.results.get(message["name"])
        scripted = queue.popleft() if queue else hits()
        if scripted is None:
            self.closed = True
        elif isinstance(scripted, bytes):
            self._send(scripted)
        else:
            reply = {"type": "tool_result", "id": message["id"], "content": ""}
            self._send(reply | {"items": []} | scripted)

    def tool_calls(self) -> list[dict]:
        return [line for line in self.received if line["type"] == "tool_call"]


async def serve(model: ScriptedModel, runner: FakeRunner) -> list[dict]:
    await Bridge(model, SETTINGS, runner.read_line, runner.write_line).serve()
    return runner.received


async def test_forwards_calls_and_returns_their_results_to_the_model():
    model = ScriptedModel(
        tools_turn(
            call("a", "search_catalog", '{"query":"family comedy"}'),
            call("b", "get_metadata", "not json"),
        ),
        text_turn("Do you have a streaming service you prefer?"),
    )
    runner = FakeRunner(
        run_message(),
        results={
            "search_catalog": [{"content": "no titles matched"}],
            "get_metadata": [{"content": "unknown item"}],
        },
    )

    received = await serve(model, runner)

    assert received == [
        tool_call_line("call_1", "search_catalog", {"query": "family comedy"}),
        tool_call_line("call_2", "get_metadata", {}),
        done_line("text", 2, "Do you have a streaming service you prefer?"),
    ]
    assert model.sent(1)[-2:] == [
        tool_message("a", "no titles matched"),
        tool_message("b", "unknown item"),
    ]
    assert model.calls[0]["tools"] == TOOLS
    assert model.calls[0]["temperature"] == 0.0
    assert model.calls[0]["max_tokens"] == 800


@pytest.mark.parametrize(
    "arguments, sent",
    [
        ('{"query":"heist","limit":5}', {"query": "heist", "limit": 5}),
        ("", {}),
        ("not json", {}),
        ("[1, 2]", {}),
        ('"heist"', {}),
        ('{"limit": NaN}', {}),
    ],
)
def test_arguments_are_always_an_object(arguments, sent):
    assert tool_arguments(arguments) == sent


async def test_calls_past_four_in_a_model_turn_get_the_cap_error():
    model = ScriptedModel(
        tools_turn(*(call(f"c{i}", "search_catalog") for i in range(5))),
        text_turn("Films or series?"),
    )
    runner = FakeRunner(run_message())

    await serve(model, runner)

    assert [line["id"] for line in runner.tool_calls()] == [
        "call_1",
        "call_2",
        "call_3",
        "call_4",
    ]
    assert model.sent(1)[-1] == tool_message("c4", TOOL_CAP_RESULT)


async def test_calls_past_eight_in_a_turn_get_the_cap_error_but_not_the_terminal():
    model = ScriptedModel(
        *(
            tools_turn(*(call(f"t{turn}c{i}", "search_catalog") for i in range(4)))
            for turn in range(3)
        ),
        tools_turn(call("r", "recommend", '{"item_id":"m042"}')),
    )
    runner = FakeRunner(run_message(), results={"search_catalog": [hits("m042")]})

    received = await serve(model, runner)

    assert [line["name"] for line in runner.tool_calls()] == ["search_catalog"] * 8 + [
        "recommend"
    ]
    assert model.sent(3)[-4:] == [
        tool_message(f"t2c{i}", TOOL_CAP_RESULT) for i in range(4)
    ]
    assert received[-1] == done_line("terminal", 4)


async def test_unknown_tool_is_answered_locally_and_counts_against_the_run_cap():
    model = ScriptedModel(
        tools_turn(
            call("u1", "delete_everything"),
            *(call(f"a{i}", "search_catalog") for i in range(3)),
        ),
        tools_turn(*(call(f"b{i}", "search_catalog") for i in range(4))),
        tools_turn(call("u2", "delete_everything"), call("c", "search_catalog")),
        text_turn("Films or series?"),
    )
    runner = FakeRunner(run_message())

    received = await serve(model, runner)

    assert len(runner.tool_calls()) == 7
    assert "delete_everything" not in {line["name"] for line in runner.tool_calls()}
    assert model.sent(1)[-4] == tool_message("u1", UNKNOWN_TOOL_RESULT)
    # The unknown call used up a call, so the run cap comes first.
    assert model.sent(3)[-2:] == [
        tool_message("u2", TOOL_CAP_RESULT),
        tool_message("c", TOOL_CAP_RESULT),
    ]
    assert received[-1] == done_line("text", 4, "Films or series?")


async def test_grounded_terminal_is_forwarded_and_ends_the_turn():
    model = ScriptedModel(
        tools_turn(call("a", "search_catalog", '{"query":"family"}')),
        tools_turn(
            call("b", "recommend", '{"item_id":"m042","reason":"light"}'),
            call("c", "search_catalog"),
        ),
        text_turn("unused"),
    )
    runner = FakeRunner(
        run_message(),
        results={"search_catalog": [hits("m007", "m042")], "recommend": [hits()]},
    )

    received = await serve(model, runner)

    # The call after the terminal one never reaches the runner.
    assert received == [
        tool_call_line("call_1", "search_catalog", {"query": "family"}),
        terminal_line("call_2", {"item_id": "m042", "reason": "light"}),
        done_line("terminal", 2),
    ]


async def test_terminal_call_carries_the_text_of_the_reply_that_made_it():
    model = ScriptedModel(
        tools_turn(call("a", "search_catalog"), text="Let me look."),
        tools_turn(
            call("b", "recommend", '{"item_id":"m042"}'),
            text="Paddington 2 is **sponsored**, and a gentle pick.",
        ),
    )
    runner = FakeRunner(run_message(), results={"search_catalog": [hits("m042")]})

    received = await serve(model, runner)

    # Only the terminal call carries text, and it is the model's as written.
    assert received == [
        tool_call_line("call_1", "search_catalog", {}),
        terminal_line(
            "call_2",
            {"item_id": "m042"},
            "Paddington 2 is **sponsored**, and a gentle pick.",
        ),
        done_line("terminal", 2),
    ]


async def test_terminal_text_comes_from_the_latest_reply_even_when_empty():
    model = ScriptedModel(
        tools_turn(call("a", "search_catalog"), text="Let me look."),
        tools_turn(call("b", "recommend", '{"item_id":"m042"}')),
    )
    runner = FakeRunner(run_message(), results={"search_catalog": [hits("m042")]})

    received = await serve(model, runner)

    assert received[-2] == terminal_line("call_2", {"item_id": "m042"}, "")


@pytest.mark.parametrize(
    "arguments", ["not json", "[1]", '"m042"', "null", '{"item_id": NaN}']
)
async def test_terminal_arguments_that_are_not_an_object_get_an_error(arguments):
    model = ScriptedModel(
        tools_turn(call("a", "recommend", arguments)),
        tools_turn(call("b", "recommend", "{}")),
    )
    runner = FakeRunner(run_message())

    received = await serve(model, runner)

    assert model.sent(1)[-1] == tool_message(
        "a", '{"error":"recommend arguments were not valid JSON"}'
    )
    # The model tried again with an abstention, which is forwarded.
    assert received == [terminal_line("call_1", {}), done_line("terminal", 2)]


async def test_the_arguments_error_names_the_run_s_terminal_tool():
    tools = turn_tools(FakeRunner(), terminal_tool="get_metadata")

    refused = await tools.call("get_metadata", "oops")

    assert refused.text == '{"error":"get_metadata arguments were not valid JSON"}'


async def test_ungrounded_terminal_gets_the_error_and_the_model_may_retry():
    model = ScriptedModel(
        tools_turn(call("a", "search_catalog")),
        tools_turn(call("b", "recommend", '{"item_id":" m999 "}')),
        tools_turn(call("c", "recommend", '{"item_id":"m042"}')),
    )
    runner = FakeRunner(run_message(), results={"search_catalog": [hits("m042")]})

    received = await serve(model, runner)

    assert model.sent(2)[-1] == tool_message("b", UNGROUNDED.format("m999"))
    assert [line["arguments"] for line in runner.tool_calls()] == [
        {},
        {"item_id": "m042"},
    ]
    assert received[-1] == done_line("terminal", 3)


async def test_items_from_an_earlier_turn_do_not_ground_the_terminal():
    model = ScriptedModel(
        tools_turn(call("a", "search_catalog")),
        text_turn("Is Paddington 2 a good fit?"),
        text_turn("Is Paddington 2 a good fit?"),
        tools_turn(call("b", "recommend", '{"item_id":"m042"}')),
        text_turn("What else do you like?"),
    )
    runner = FakeRunner(
        run_message(),
        run_message(run_id="task_001/0/3"),
        results={"search_catalog": [hits("m042")]},
    )

    received = await serve(model, runner)

    assert len(runner.tool_calls()) == 1
    assert model.sent(4)[-1] == tool_message("b", UNGROUNDED.format("m042"))
    assert [line["kind"] for line in received if line["type"] == "done"] == [
        "text",
        "text",
    ]


@pytest.mark.parametrize(
    "arguments, shown",
    [
        ('{"item_id":4.20}', "4.20"),
        ('{"item_id":true}', "true"),
        ('{"item_id":["m042"]}', '[\\"m042\\"]'),
        ('{"item_id":"<m&1>"}', "\\u003cm\\u00261\\u003e"),
        ('{"item_id":"\\tm999\\n"}', "m999"),
        ('{"ITEM_ID":"m999"}', "m999"),
        ('{"item_id":"m042","Item_Id":"m999"}', "m999"),
    ],
)
async def test_ungrounded_id_is_read_and_quoted_as_go_does(arguments, shown):
    runner = FakeRunner()
    tools = turn_tools(runner)

    refused = await tools.call("recommend", arguments)

    assert refused.text == UNGROUNDED.format(shown)
    assert refused.is_error
    assert runner.received == []


async def test_a_numeric_item_id_matches_the_id_as_written():
    model = ScriptedModel(
        tools_turn(call("a", "search_catalog")),
        tools_turn(call("b", "recommend", '{"item_id": 42}')),
    )
    runner = FakeRunner(run_message(), results={"search_catalog": [hits("42")]})

    received = await serve(model, runner)

    assert received[-2] == terminal_line("call_2", {"item_id": 42})
    assert received[-1] == done_line("terminal", 2)


def test_go_error_result_matches_encode_for_model():
    assert go_error_result("a < b & c > d") == (
        '{"error":"a \\u003c b \\u0026 c \\u003e d"}'
    )
    assert go_error_result('say "hi"\u2028') == '{"error":"say \\"hi\\"\\u2028"}'


@pytest.mark.parametrize(
    "arguments",
    [
        "{}",
        "",
        " \n",
        '{"item_id":null}',
        '{"item_id":""}',
        '{"item_id":"  "}',
        '{"item_id":"NULL"}',
        '{"item_id":" None "}',
        '{"item_id":"N/A"}',
        '{"item_id":"Nil"}',
    ],
)
async def test_abstention_is_forwarded_without_a_search(arguments):
    model = ScriptedModel(tools_turn(call("a", "recommend", arguments)))
    runner = FakeRunner(run_message())

    received = await serve(model, runner)

    assert received == [
        terminal_line("call_1", tool_arguments(arguments)),
        done_line("terminal", 1),
    ]


async def test_calls_after_the_terminal_get_the_run_finished_error():
    runner = FakeRunner(results={"recommend": [hits()]})
    tools = turn_tools(runner)

    accepted = await tools.call("recommend", "{}")
    after = [
        await tools.call("search_catalog", "{}"),
        await tools.call("recommend", '{"item_id":null}'),
        await tools.call("delete_everything", "{}"),
    ]

    assert accepted.text == '{"status":"presented"}'
    assert [result.text for result in after] == [RUN_FINISHED_RESULT] * 3
    assert RUN_FINISHED_RESULT == '{"error":"this run has finished"}'
    assert len(runner.tool_calls()) == 1


async def test_history_keeps_the_system_prompt_and_the_last_8_turns():
    turns = [
        {"role": "assistant" if i % 2 else "user", "content": f"turn {i}"}
        for i in range(10)
    ] + [{"role": "system", "content": "a stray role"}]
    model = ScriptedModel(text_turn("Films or series?"))

    await serve(model, FakeRunner(run_message(turns=turns)))

    assert model.sent(0) == [{"role": "system", "content": SYSTEM}] + [
        {"role": "assistant" if i % 2 else "user", "content": f"turn {i}"}
        for i in range(3, 10)
    ] + [{"role": "user", "content": "a stray role"}]


async def test_nudges_come_from_the_run_message():
    model = ScriptedModel(
        text_turn(LONG_TEXT),
        tools_turn(call("a", "search_catalog")),
        text_turn("Paddington 2 is the one."),
        text_turn("Paddington 2 is the one."),
    )
    runner = FakeRunner(
        run_message(nudges={"finish": "FINISH NOW", "search": "SEARCH FIRST"}),
        results={"search_catalog": [hits("m042")]},
    )

    received = await serve(model, runner)

    assert model.sent(1)[-1] == {"role": "user", "content": "SEARCH FIRST"}
    assert model.sent(3)[-1] == {"role": "user", "content": "FINISH NOW"}
    assert received[-1] == done_line("text", 4, "Paddington 2 is the one.")


async def test_text_answer_replies_text():
    model = ScriptedModel(text_turn("Films or series?"))

    received = await serve(model, FakeRunner(run_message()))

    assert received == [done_line("text", 1, "Films or series?")]


async def test_text_reply_goes_out_as_written_not_as_the_graph_cleaned_it():
    # Over clean_text's 600-rune cut, with markdown it would strip.
    reply = "**Two quick questions.**\n" + "Tell me more. " * 50 + "Films or series?"
    model = ScriptedModel(
        tools_turn(call("a", "search_catalog")),
        text_turn("Paddington 2?"),
        text_turn(reply),
    )
    runner = FakeRunner(run_message(), results={"search_catalog": [hits("m042")]})

    received = await serve(model, runner)

    assert len(reply) > 600
    assert received[-1] == done_line("text", 3, reply)


async def test_a_reply_that_cleans_to_empty_gives_up_whatever_it_said():
    model = ScriptedModel(text_turn("****"))

    received = await serve(model, FakeRunner(run_message()))

    assert received == [done_line("gave_up", 1)]


@pytest.mark.parametrize(
    "steps, calls",
    [
        ([text_turn("")], 1),
        ([text_turn("**")], 1),
        ([tools_turn(call("a", "search_catalog")), ModelError("timeout")], 2),
        ([tools_turn(call(f"c{i}", "search_catalog")) for i in range(5)], 5),
    ],
    ids=["empty_text", "text_that_cleans_to_empty", "model_error", "model_call_cap"],
)
async def test_gave_up(steps, calls):
    model = ScriptedModel(*steps, text_turn("unused"))

    received = await serve(model, FakeRunner(run_message()))

    done = received[-1]
    assert done["kind"] == "gave_up"
    assert done["text"] == ""
    assert done["model_calls"] == calls
    assert done["policy"] is None
    assert len(model.calls) == calls


@pytest.mark.parametrize(
    "output_tokens, kind, calls",
    [(0, "text", 2), (1, "gave_up", 1)],
    ids=["at_cap", "one_over"],
)
async def test_run_token_cap_is_24000(output_tokens, kind, calls):
    # Used so far plus the last call's input: 12000 + output_tokens + 12000.
    model = ScriptedModel(
        tools_turn(
            call("a", "search_catalog"),
            input_tokens=12_000,
            output_tokens=output_tokens,
        ),
        text_turn("Films or series?", input_tokens=0, output_tokens=0),
    )

    received = await serve(model, FakeRunner(run_message()))

    assert received[-1]["kind"] == kind
    assert received[-1]["model_calls"] == calls
    assert received[-1]["usage"] == {
        "input_tokens": 12_000,
        "output_tokens": output_tokens,
    }


def searches(turns: int) -> list[Completion]:
    """Model replies that each search once and never ground, so only a cap
    ends the turn."""
    return [tools_turn(call(f"s{i}", "search_catalog")) for i in range(turns)]


@pytest.mark.parametrize(
    "fields, calls",
    [
        ({}, 5),
        ({"limits": None}, 5),
        ({"limits": {}}, 5),
        ({"limits": {"model_calls": 0}}, 5),
        ({"limits": {"model_calls": None}}, 5),
        ({"limits": {"model_calls": 7}}, 7),
        # Past the old fixed recursion limit of 18 steps, and at the bound.
        ({"limits": {"model_calls": 50, "tool_calls": 200}}, 50),
    ],
    ids=["absent", "null", "empty", "zero", "null_field", "raised", "at_bound"],
)
async def test_model_calls_limit_replaces_the_model_call_cap(fields, calls):
    model = ScriptedModel(*searches(calls), text_turn("unused"))

    received = await serve(model, FakeRunner(run_message(**fields)))

    assert received[-1] == done_line("gave_up", calls)
    assert len(model.calls) == calls


@pytest.mark.parametrize(
    "limits, forwarded",
    [({}, 8), ({"tool_calls": 0}, 8), ({"tool_calls": 10}, 10)],
)
async def test_tool_calls_limit_replaces_the_run_tool_cap(limits, forwarded):
    model = ScriptedModel(
        *(
            tools_turn(*(call(f"t{turn}c{i}", "search_catalog") for i in range(4)))
            for turn in range(3)
        ),
        text_turn("Films or series?"),
    )
    runner = FakeRunner(run_message(limits=limits))

    received = await serve(model, runner)

    assert len(runner.tool_calls()) == forwarded
    assert model.sent(3)[-1] == tool_message("t2c3", TOOL_CAP_RESULT)
    assert received[-1] == done_line("text", 4, "Films or series?")


async def test_raised_limits_keep_four_tool_calls_per_reply():
    model = ScriptedModel(
        tools_turn(*(call(f"c{i}", "search_catalog") for i in range(5))),
        text_turn("Films or series?"),
    )
    runner = FakeRunner(run_message(limits={"tool_calls": 24, "model_calls": 12}))

    await serve(model, runner)

    assert len(runner.tool_calls()) == 4
    assert model.sent(1)[-1] == tool_message("c4", TOOL_CAP_RESULT)


@pytest.mark.parametrize(
    "limits, kind, calls",
    [
        ({}, "gave_up", 1),
        ({"tokens": 0}, "gave_up", 1),
        # 24000 used plus the last call's 24000 input.
        ({"tokens": 48_000}, "text", 2),
        ({"tokens": 47_999}, "gave_up", 1),
    ],
)
async def test_tokens_limit_replaces_the_run_token_cap(limits, kind, calls):
    model = ScriptedModel(
        tools_turn(call("a", "search_catalog"), input_tokens=24_000, output_tokens=0),
        text_turn("Films or series?", input_tokens=0, output_tokens=0),
    )

    received = await serve(model, FakeRunner(run_message(limits=limits)))

    assert received[-1]["kind"] == kind
    assert received[-1]["model_calls"] == calls


@pytest.mark.parametrize(
    "limits, error",
    [
        ({"model_calls": 51}, "limits.model_calls must be 0 to 50"),
        ({"model_calls": -1}, "limits.model_calls must be 0 to 50"),
        ({"tool_calls": 201}, "limits.tool_calls must be 0 to 200"),
        ({"tool_calls": -1}, "limits.tool_calls must be 0 to 200"),
        ({"tokens": 1_000_001}, "limits.tokens must be 0 to 1000000"),
        ({"tokens": -24_000}, "limits.tokens must be 0 to 1000000"),
        # Go checks model_calls, then tool_calls, then tokens.
        ({"tokens": -1, "tool_calls": -1}, "limits.tool_calls must be 0 to 200"),
        ({"tokens": -1, "model_calls": 99}, "limits.model_calls must be 0 to 50"),
        ({"model_calls": "12"}, "bad run message: limits.model_calls int_type"),
        ({"tool_calls": 12.0}, "bad run message: limits.tool_calls int_type"),
        ({"tokens": True}, "bad run message: limits.tokens int_type"),
        ([12], "bad run message: limits model_type"),
    ],
)
async def test_limits_out_of_bounds_reply_error_without_a_model_call(limits, error):
    model = ScriptedModel(text_turn("Films or series?"))

    received = await serve(model, FakeRunner(run_message(limits=limits), run_message()))

    assert received[0] == done_line("error", 0, error=error)
    # The bridge carries on with the next run under production caps.
    assert received[1] == done_line("text", 1, "Films or series?")
    assert len(model.calls) == 1


async def test_limits_at_their_bounds_start_the_turn():
    model = ScriptedModel(text_turn("Films or series?"))
    limits = {"model_calls": 50, "tool_calls": 200, "tokens": 1_000_000}

    received = await serve(model, FakeRunner(run_message(limits=limits)))

    assert received == [done_line("text", 1, "Films or series?")]


@pytest.mark.parametrize(
    "result, error",
    [
        (b"oops\n", "expected a tool_result message, got a line that is not JSON"),
        ({"id": "call_7"}, "tool_result id does not answer call_1"),
        ({"content": 5}, "bad tool_result message: content string_type"),
        ({"items": [{"id": 7}]}, "bad tool_result message: items.0.id string_type"),
        ({"items": {"id": "m042"}}, "bad tool_result message: items list_type"),
        ({"type": "run"}, "bad tool_result message: type literal_error"),
    ],
)
async def test_malformed_tool_result_replies_error_with_the_usage_so_far(result, error):
    model = ScriptedModel(tools_turn(call("a", "search_catalog")), text_turn("unused"))
    runner = FakeRunner(run_message(), results={"search_catalog": [result]})

    received = await serve(model, runner)

    assert received[-1] == done_line("error", 1, error=error)


async def test_null_or_missing_result_fields_are_empty_as_go_reads_them():
    model = ScriptedModel(
        tools_turn(call("a", "search_catalog"), call("b", "get_metadata")),
        text_turn("Films or series?"),
    )
    runner = FakeRunner(
        run_message(),
        results={
            "search_catalog": [b'{"type":"tool_result","id":"call_1"}\n'],
            "get_metadata": [
                {"content": None, "items": [{"facets": {}}, {"id": None}, {"id": ""}]}
            ],
        },
    )

    received = await serve(model, runner)

    assert model.sent(1)[-2:] == [tool_message("a", ""), tool_message("b", "")]
    # Items with no id ground nothing, so the question needs no finish nudge.
    assert received[-1] == done_line("text", 2, "Films or series?")


async def test_unexpected_failure_replies_error():
    model = ScriptedModel(RuntimeError("the prompt was ..."))

    received = await serve(model, FakeRunner(run_message()))

    # The failed call counts, with no usage, as Go counts one.
    assert received == [
        done_line("error", 1, error="bridge failed: RuntimeError")
        | {"usage": {"input_tokens": 0, "output_tokens": 0}}
    ]


@pytest.mark.parametrize(
    "line, error",
    [
        (b"not json\n", "expected a run message, got a line that is not JSON"),
        (b"\xff\xfe{}\n", "expected a run message, got a line that is not JSON"),
        (b"[1]\n", "bad run message: message model_type"),
        (b'{"type":"tool_result"}\n', "bad run message: type literal_error"),
        (
            encode({k: v for k, v in run_message().items() if k != "terminal_tool"}),
            "bad run message: terminal_tool missing",
        ),
        (
            encode(run_message(tools=[{"type": "function"}])),
            "bad run message: tools value_error",
        ),
        (encode(run_message(run_id="")), "bad run message: run_id string_too_short"),
        (
            encode({k: v for k, v in run_message().items() if k != "run_id"}),
            "bad run message: run_id missing",
        ),
        (encode(run_message(tools=[])), "bad run message: tools too_short"),
        (encode(run_message(turns=[])), "bad run message: turns too_short"),
        (
            encode(run_message(turns=[{"role": "user", "content": None}])),
            "bad run message: turns.0.content string_type",
        ),
    ],
)
async def test_malformed_input_line_replies_error_and_the_bridge_carries_on(
    line, error
):
    model = ScriptedModel(text_turn("Films or series?"))

    received = await serve(model, FakeRunner(line, run_message()))

    assert received == [
        {
            "type": "done",
            "kind": "error",
            "text": "",
            "usage": {"input_tokens": 0, "output_tokens": 0},
            "model_calls": 0,
            "policy": None,
            "error": error,
        },
        done_line("text", 1, "Films or series?"),
    ]


async def test_blank_lines_are_skipped():
    model = ScriptedModel(
        tools_turn(call("a", "search_catalog")), text_turn("Films or series?")
    )
    result = {"type": "tool_result", "id": "call_1", "content": "", "items": []}
    runner = FakeRunner(
        b"\n" + encode(run_message()),
        results={"search_catalog": [b" \r\n" + encode(result)]},
    )

    received = await serve(model, runner)

    assert received == [
        tool_call_line("call_1", "search_catalog", {}),
        done_line("text", 2, "Films or series?"),
    ]


async def test_input_closing_mid_turn_ends_without_a_done():
    model = ScriptedModel(tools_turn(call("a", "search_catalog")), text_turn("unused"))
    runner = FakeRunner(run_message(), results={"search_catalog": [None]})

    received = await serve(model, runner)

    assert received == [tool_call_line("call_1", "search_catalog", {})]


def test_model_flags_default_to_the_local_agent_model():
    args = parse_args([])

    assert args.base_url == "http://localhost:11434/v1"
    assert args.model == "qwen3:8b"
    assert args.reasoning_effort == "none"
    assert args.temperature == 0.0
    assert args.max_tokens == 800
    # backend/cmd/taurec-bridge waits 3 minutes per model call.
    assert args.timeout == 180.0


@pytest.mark.parametrize(
    "base_url", ["https://api.openai.com/v1", "http://10.0.0.5:11434/v1", "ollama"]
)
def test_model_off_loopback_is_refused(base_url, capsys):
    with pytest.raises(SystemExit) as exited:
        parse_args(["--base-url", base_url])

    assert exited.value.code == 2
    assert "--base-url must be on loopback" in capsys.readouterr().err


def test_process_writes_only_protocol_lines_and_exits_when_stdin_closes():
    finished = subprocess.run(
        [
            sys.executable,
            "-m",
            "cinematch_engine.harness",
            "--base-url",
            "http://127.0.0.1:9",
        ],
        cwd=ENGINE_DIR,
        input=b"not json\n" + encode(run_message(turns="none")),
        capture_output=True,
        timeout=60,
        check=False,
    )

    assert finished.returncode == 0, finished.stderr.decode()
    lines = finished.stdout.splitlines()
    assert [json.loads(line)["kind"] for line in lines] == ["error", "error"]
    assert b"expected a run message" in finished.stderr
