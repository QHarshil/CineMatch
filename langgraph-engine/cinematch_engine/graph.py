"""The LangGraph model loop. It makes the decisions Agent.Run makes in
backend/assistant/agent.go: the same caps, nudges and per-turn tool rule, with
the clarify policy and grounding reached through the Go tool server's round
check.

The graph has three nodes. "model" checks the caps, calls the model and picks
a nudge; "tools" runs one turn's tool calls; "round_check" asks Go where the
run stands. A harness can compile it with interrupt_before_tools, read
pending_calls at each pause, write the tool messages itself with
update_state(config, {"messages": [...]}, as_node="tools") and resume. Setting
"kind" to PICKS in that update ends the run as accepted picks would.
"""

import asyncio
import logging
import operator
from time import perf_counter
from typing import Annotated, Any, TypedDict

from langgraph.checkpoint.base import BaseCheckpointSaver
from langgraph.graph import END, START, StateGraph
from langgraph.graph.state import CompiledStateGraph
from opentelemetry import trace

from cinematch_engine.contracts import (
    ENDED,
    ERROR,
    GAVE_UP,
    PICKS,
    TEXT,
    ChatModel,
    Completion,
    Limits,
    ModelError,
    ModelSettings,
    Nudges,
    RunReply,
    RunRequest,
    ToolExecutor,
    ToolsUnauthorized,
    Usage,
)
from cinematch_engine.rules import clean_text, is_question_or_decline

logger = logging.getLogger(__name__)

MODEL_NODE = "model"
TOOLS_NODE = "tools"
ROUND_NODE = "round_check"

PRESENT_PICKS = "present_picks"
# What the tool server returns when it accepted the picks, encoded as Go's
# encodeForModel writes it.
PRESENTED_RESULT = '{"status":"presented"}'
# refusedResult(toolCapMessage) in backend/assistant/run.go.
TOOL_CAP_RESULT = (
    '{"error":"tool call limit reached; present picks from the results you have"}'
)
# errorResult("unknown tool; use one of the tools provided") in run.go. Go's
# MCP layer refuses an unlisted name before that code runs, so the engine
# answers it; unlike the Go loop, the call does not count against the run cap.
UNKNOWN_TOOL_RESULT = '{"error":"unknown tool; use one of the tools provided"}'
TOOLS_UNAUTHORIZED = "tools_unauthorized"
# A failure the loop does not model, such as the tool server going away.
ENGINE_ERROR = "engine_error"
# agent.go cleans a text answer with cleanText(content, 600) before it picks a
# nudge or replies.
MAX_TEXT_RUNES = 600


class EngineState(TypedDict):
    """One run's state. Everything is plain JSON so a checkpointer stores it
    without custom types. kind stays empty until the run ends."""

    messages: Annotated[list[dict], operator.add]
    nudges: dict[str, str]
    limits: dict[str, int]
    temperature: float
    max_tokens: int
    # None until the first model call lists the tools.
    tool_definitions: list[dict] | None
    pending_calls: list[dict]
    model_calls: int
    model_ms: int
    input_tokens: int
    output_tokens: int
    last_input_tokens: int
    finish_nudged: bool
    search_nudged: bool
    # The last grounded value from a round check. False until the first one,
    # and kept when a check fails.
    grounded: bool
    kind: str
    text: str
    error_code: str


def initial_state(request: RunRequest) -> EngineState:
    """Return the state a run starts from: the request's messages unchanged,
    its nudges, caps and sampling settings, and zeroed counters."""
    return start_state(
        [message.model_dump() for message in request.messages],
        request.nudges,
        request.limits,
        request.model,
    )


def start_state(
    messages: list[dict],
    nudges: Nudges,
    limits: Limits,
    model: ModelSettings,
) -> EngineState:
    """Return the state a run starts from with zeroed counters, for a caller
    that builds the messages itself."""
    return EngineState(
        messages=list(messages),
        nudges=nudges.model_dump(),
        limits=limits.model_dump(),
        temperature=model.temperature,
        max_tokens=model.max_tokens,
        tool_definitions=None,
        pending_calls=[],
        model_calls=0,
        model_ms=0,
        input_tokens=0,
        output_tokens=0,
        last_input_tokens=0,
        finish_nudged=False,
        search_nudged=False,
        grounded=False,
        kind="",
        text="",
        error_code="",
    )


def reply_from_state(state: EngineState) -> RunReply:
    """Build the POST /run reply from a finished run's state."""
    return RunReply(
        kind=state["kind"],
        text=state["text"],
        usage=Usage(state["input_tokens"], state["output_tokens"]),
        model_calls=state["model_calls"],
        model_ms=state["model_ms"],
        error_code=state["error_code"],
    )


def tool_message(call_id: str, content: str) -> dict:
    """Return the tool message that answers one tool call."""
    return {"role": "tool", "tool_call_id": call_id, "content": content}


def _elapsed_ms(started: float) -> int:
    # Go adds int(took.Milliseconds()) per call, so each call is truncated
    # before summing.
    return int((perf_counter() - started) * 1000)


def _unauthorized() -> dict[str, Any]:
    return {"kind": ERROR, "error_code": TOOLS_UNAUTHORIZED}


def build_graph(
    model: ChatModel,
    tools: ToolExecutor,
    *,
    terminal_tool: str = PRESENT_PICKS,
    answer_unknown_tools: bool = True,
    interrupt_before_tools: bool = False,
    checkpointer: BaseCheckpointSaver | None = None,
) -> CompiledStateGraph:
    """Compile the model loop for one run's model and tool server.

    terminal_tool names the call that ends the run with PICKS when the
    executor answers it with PRESENTED_RESULT. With answer_unknown_tools the
    graph refuses a name list_tools did not return without calling the
    executor; without it the executor gets the call and answers it. With
    interrupt_before_tools the graph pauses before every tools step, which
    needs a checkpointer to resume from."""
    if interrupt_before_tools and checkpointer is None:
        raise ValueError("interrupt_before_tools needs a checkpointer")

    async def call_model(state: EngineState) -> dict[str, Any]:
        limits = state["limits"]
        span = trace.get_current_span()
        if state["model_calls"] >= limits["max_model_calls"]:
            span.add_event("cinematch.model_call_cap")
            return {"kind": GAVE_UP}
        # The next call resends the whole conversation, so it costs at least
        # as many input tokens as the last one.
        used = state["input_tokens"] + state["output_tokens"]
        if used + state["last_input_tokens"] > limits["max_run_tokens"]:
            span.add_event("cinematch.run_token_cap")
            return {"kind": GAVE_UP}

        update: dict[str, Any] = {}
        definitions = state["tool_definitions"]
        if definitions is None:
            try:
                definitions = await tools.list_tools()
            except ToolsUnauthorized:
                return _unauthorized()
            update["tool_definitions"] = definitions

        started = perf_counter()
        try:
            completion = await model.complete(
                list(state["messages"]),
                definitions,
                state["temperature"],
                state["max_tokens"],
            )
        except ModelError as err:
            # Go records the failed call's time and count but no usage, and
            # never retries.
            update.update(
                model_calls=state["model_calls"] + 1,
                model_ms=state["model_ms"] + _elapsed_ms(started),
                kind=ERROR,
                error_code=err.code,
            )
            return update
        update.update(
            model_calls=state["model_calls"] + 1,
            model_ms=state["model_ms"] + _elapsed_ms(started),
            input_tokens=state["input_tokens"] + completion.usage.input_tokens,
            output_tokens=state["output_tokens"] + completion.usage.output_tokens,
            last_input_tokens=completion.usage.input_tokens,
            pending_calls=list(completion.tool_calls),
        )
        if completion.tool_calls:
            update["messages"] = [completion.message]
            return update
        update.update(_answer_text(state, completion, span))
        return update

    async def run_tools(state: EngineState) -> dict[str, Any]:
        per_turn = state["limits"]["max_tool_calls_per_turn"]
        known = {
            definition["function"]["name"]
            for definition in state["tool_definitions"] or []
        }
        replies: list[dict] = []
        try:
            for i, call in enumerate(state["pending_calls"]):
                call_id = call.get("id", "")
                function = call.get("function", {})
                name = function.get("name", "")
                if name == terminal_tool:
                    # The terminal call is not capped per turn.
                    result = await tools.call(name, function.get("arguments", ""))
                    if not result.is_error and result.text == PRESENTED_RESULT:
                        return {"messages": replies, "pending_calls": [], "kind": PICKS}
                    # Nothing grounded: the result says why, and the model
                    # may try again.
                    replies.append(tool_message(call_id, result.text))
                    continue
                # Every call needs a reply, so calls past the per-turn cap get
                # the cap error without reaching Go.
                if i >= per_turn:
                    replies.append(tool_message(call_id, TOOL_CAP_RESULT))
                    continue
                if answer_unknown_tools and name not in known:
                    replies.append(tool_message(call_id, UNKNOWN_TOOL_RESULT))
                    continue
                result = await tools.call(name, function.get("arguments", ""))
                replies.append(tool_message(call_id, result.text))
        except ToolsUnauthorized:
            return _unauthorized()
        return {"messages": replies, "pending_calls": []}

    async def check_round(state: EngineState) -> dict[str, Any]:
        try:
            reply = await tools.check_round()
        except ToolsUnauthorized:
            return _unauthorized()
        if reply is None:
            trace.get_current_span().add_event("cinematch.round_check_failed")
            return {}
        if reply.end:
            return {"kind": ENDED, "grounded": reply.grounded}
        return {"grounded": reply.grounded}

    def after_model(state: EngineState) -> str:
        if state["kind"]:
            return END
        return TOOLS_NODE if state["pending_calls"] else MODEL_NODE

    def after_tools(state: EngineState) -> str:
        return END if state["kind"] else ROUND_NODE

    def after_round(state: EngineState) -> str:
        return END if state["kind"] else MODEL_NODE

    builder = StateGraph(EngineState)
    builder.add_node(MODEL_NODE, call_model)
    builder.add_node(TOOLS_NODE, run_tools)
    builder.add_node(ROUND_NODE, check_round)
    builder.add_edge(START, MODEL_NODE)
    builder.add_conditional_edges(
        MODEL_NODE, after_model, [MODEL_NODE, TOOLS_NODE, END]
    )
    builder.add_conditional_edges(TOOLS_NODE, after_tools, [ROUND_NODE, END])
    builder.add_conditional_edges(ROUND_NODE, after_round, [MODEL_NODE, END])
    return builder.compile(
        checkpointer=checkpointer,
        interrupt_before=[TOOLS_NODE] if interrupt_before_tools else None,
    )


def _answer_text(
    state: EngineState, completion: Completion, span: trace.Span
) -> dict[str, Any]:
    """Decide what a text answer does: send one nudge and loop, or end the
    run with the text."""
    text = clean_text(completion.text, MAX_TEXT_RUNES)
    nudges = state["nudges"]
    # Text after tools usually lists titles, which would skip the grounding
    # check, so ask once for present_picks.
    if state["grounded"]:
        if not state["finish_nudged"]:
            span.add_event("cinematch.nudge", {"cinematch.nudge.kind": "finish"})
            return {
                "messages": [
                    completion.message,
                    {"role": "user", "content": nudges["finish"]},
                ],
                "finish_nudged": True,
            }
        return {"kind": TEXT, "text": text}
    # With no tool results, only a short question or decline may go out as
    # text; ask once to search first.
    if (
        text
        and not is_question_or_decline(text, state["limits"]["max_ungrounded_reply"])
        and not state["search_nudged"]
    ):
        span.add_event("cinematch.nudge", {"cinematch.nudge.kind": "search"})
        return {
            "messages": [
                completion.message,
                {"role": "user", "content": nudges["search"]},
            ],
            "search_nudged": True,
        }
    return {"kind": TEXT, "text": text}


class MeteredModel:
    """Counts calls, time and usage outside the graph state, so a run cut off
    by its deadline still reports what it spent. A cancelled call counts with
    the time it took, as Go records a call the deadline cancelled."""

    def __init__(self, model: ChatModel) -> None:
        self._model = model
        self.calls = 0
        self.ms = 0
        self.input_tokens = 0
        self.output_tokens = 0

    async def complete(
        self,
        messages: list[dict],
        tools: list[dict],
        temperature: float,
        max_tokens: int,
    ) -> Completion:
        started = perf_counter()
        try:
            completion = await self._model.complete(
                messages, tools, temperature, max_tokens
            )
        finally:
            self.calls += 1
            self.ms += _elapsed_ms(started)
        self.input_tokens += completion.usage.input_tokens
        self.output_tokens += completion.usage.output_tokens
        return completion

    def reply(self, kind: str, text: str = "", error_code: str = "") -> RunReply:
        return RunReply(
            kind=kind,
            text=text,
            usage=Usage(self.input_tokens, self.output_tokens),
            model_calls=self.calls,
            model_ms=self.ms,
            error_code=error_code,
        )


async def run_engine(
    request: RunRequest, model: ChatModel, tools: ToolExecutor
) -> RunReply:
    """Run one POST /run request to its reply. deadline_ms bounds the whole
    run from this call; on expiry the work in flight is cancelled and the
    reply is GAVE_UP with the usage counted so far."""
    deadline = asyncio.get_running_loop().time() + request.deadline_ms / 1000
    meter = MeteredModel(model)
    graph = build_graph(meter, tools)
    # A model call takes at most three steps (model, tools, round check), and
    # the step that hits a cap is one more. The graph's own caps end the run
    # first.
    config = {"recursion_limit": 3 * max(request.limits.max_model_calls, 0) + 3}
    timeout = asyncio.timeout_at(deadline)
    try:
        async with timeout:
            final = await graph.ainvoke(initial_state(request), config)
    except TimeoutError:
        if not timeout.expired():
            raise
        trace.get_current_span().add_event("cinematch.deadline")
        return meter.reply(GAVE_UP)
    except Exception as err:
        # Replying beats failing the request: Go charges a failed request the
        # run's whole token share, and this reply says what was spent. Only the
        # class is logged; the message can quote a tool result.
        logger.warning("engine run failed: %s", type(err).__name__)
        trace.get_current_span().add_event(
            "cinematch.engine_error", {"error.type": type(err).__name__}
        )
        return meter.reply(ERROR, error_code=ENGINE_ERROR)
    return meter.reply(final["kind"], final["text"], final["error_code"])
