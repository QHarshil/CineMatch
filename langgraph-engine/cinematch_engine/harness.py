"""The τ-Rec bridge: python -m cinematch_engine.harness runs the LangGraph loop
for the τ-Rec runner, speaking "Bridge protocol" in eval/taurec/README.md over
stdin and stdout.

Each run message is one agent turn. The graph runs it with TurnTools as its
tool executor: calls the loop allows go to the runner as tool_call lines, and
the calls it refuses are answered here with CineMatch's messages, so the
runner's trace holds exactly the calls the loop made. The caps are the Go
loop's.

stdout carries protocol lines only. Logs go to stderr and never hold message
text, tool arguments or results.
"""

import argparse
import asyncio
import json
import logging
import sys
import threading
from collections.abc import Awaitable, Callable
from typing import Any, BinaryIO, ClassVar, Final, Literal, TypeVar

from pydantic import (
    BaseModel,
    ConfigDict,
    Field,
    ValidationError,
    ValidationInfo,
    field_validator,
)

from cinematch_engine.config import is_loopback_url
from cinematch_engine.contracts import (
    ERROR,
    GAVE_UP,
    PICKS,
    TEXT,
    ChatModel,
    Completion,
    Limits,
    Message,
    ModelSettings,
    Nudges,
    RoundReply,
    ToolResult,
)
from cinematch_engine.graph import (
    PRESENTED_RESULT,
    TOOL_CAP_RESULT,
    UNKNOWN_TOOL_RESULT,
    EngineState,
    MeteredModel,
    build_graph,
    start_state,
)
from cinematch_engine.model import OpenAIChatModel

# Under python -m this module is __main__, which would name the logger that.
logger = logging.getLogger("cinematch_engine.harness")

PRODUCTION_LIMITS: Final = Limits(
    max_model_calls=5,
    max_tool_calls_per_turn=4,
    max_tool_calls_per_run=8,
    max_run_tokens=24_000,
    max_ungrounded_reply=280,
)
"""maxModelCalls, maxToolCallsPerTurn, maxToolCallsPerRun, MaxRunTokens and
maxUngroundedReply in backend/assistant/agent.go. A run's limits may replace
the model call, run tool call and token caps."""

LIMIT_BOUNDS: Final = {"model_calls": 50, "tool_calls": 200, "tokens": 1_000_000}
"""The largest value each run limit may take, as maxLimitModelCalls,
maxLimitToolCalls and maxLimitTokens in backend/cmd/taurec-bridge/bridge.go
bound them, in the order Go checks them."""

HISTORY_TURNS: Final = 8
"""historyTurns in backend/assistant/agent.go."""

RUN_FINISHED_RESULT: Final = '{"error":"this run has finished"}'
"""refusedResult(runFinishedMessage) in backend/assistant/run.go."""

UNGROUNDED_TERMINAL: Final = (
    "item_id {} did not come from a tool result in this turn. Use "
    "search_catalog or get_metadata first, or recommend a title they returned."
)

ABSTENTIONS: Final = frozenset({"", "null", "none", "n/a", "nil"})
"""Lowercased item_id values that τ-Rec reads as declining to recommend."""

DONE_TEXT: Final = "text"
DONE_TERMINAL: Final = "terminal"
DONE_GAVE_UP: Final = "gave_up"
DONE_ERROR: Final = "error"

LineReader = Callable[[], Awaitable[bytes]]
"""Returns the next input line, or b"" once the input has closed."""

LineWriter = Callable[[bytes], None]
"""Writes one output line, newline included."""

# json.Marshal escapes these inside strings; json.dumps with ensure_ascii off
# leaves them as they are.
_GO_STRING_ESCAPES = str.maketrans(
    {
        "<": "\\u003c",
        ">": "\\u003e",
        "&": "\\u0026",
        "\u2028": "\\u2028",
        "\u2029": "\\u2029",
    }
)


class ProtocolError(Exception):
    """A line from the runner broke the protocol. The message is short, never
    quotes the line, and goes out as the done message's error."""


class InputClosed(Exception):
    """stdin closed in the middle of a turn, so no one is left to answer."""


class RunLimits(BaseModel):
    """The run message's limits, caps for this turn in place of CineMatch's.
    A field that is 0, null or absent keeps the production value. Strict ints,
    because Go's decoder rejects a float, string or boolean for an int."""

    model_config = ConfigDict(frozen=True, strict=True)

    model_calls: int = 0
    tool_calls: int = 0
    tokens: int = 0

    @field_validator("model_calls", "tool_calls", "tokens", mode="before")
    @classmethod
    def _null_is_zero(cls, value: object) -> object:
        return 0 if value is None else value

    def problem(self) -> str | None:
        """Return Go's error for the first limit out of its bounds, or None."""
        for name, bound in LIMIT_BOUNDS.items():
            if not 0 <= getattr(self, name) <= bound:
                return f"limits.{name} must be 0 to {bound}"
        return None

    def caps(self) -> Limits:
        """Return the turn's caps: each limit that is set, else production's.
        The per-reply tool cap and the ungrounded reply length stay."""
        base = PRODUCTION_LIMITS
        return Limits(
            max_model_calls=self.model_calls or base.max_model_calls,
            max_tool_calls_per_turn=base.max_tool_calls_per_turn,
            max_tool_calls_per_run=self.tool_calls or base.max_tool_calls_per_run,
            max_run_tokens=self.tokens or base.max_run_tokens,
            max_ungrounded_reply=base.max_ungrounded_reply,
        )


class RunMessage(BaseModel):
    """A run message. search_tools and facets feed the clarify policy, which
    this arm does not run, so they are not read."""

    model_config = ConfigDict(frozen=True)
    label: ClassVar[str] = "run"

    type: Literal["run"]
    # Required by the protocol, since it seeds the clarify policy's draw.
    run_id: str = Field(min_length=1)
    system: str = Field(repr=False)
    tools: list[dict[str, Any]] = Field(min_length=1)
    terminal_tool: str = Field(min_length=1)
    turns: list[Message] = Field(min_length=1)
    nudges: Nudges
    limits: RunLimits = RunLimits()

    @field_validator("limits", mode="before")
    @classmethod
    def _null_limits(cls, value: object) -> object:
        # Go's decoder leaves a null limits object at its zero value.
        return {} if value is None else value

    @field_validator("tools")
    @classmethod
    def _tools_are_named(cls, tools: list[dict[str, Any]]) -> list[dict[str, Any]]:
        # The graph reads every definition's function.name to spot unknown
        # calls.
        for definition in tools:
            function = definition.get("function")
            if not isinstance(function, dict) or not isinstance(
                function.get("name"), str
            ):
                raise ValueError("every tool needs a function.name")
        return tools


class CatalogItem(BaseModel):
    """A title a tool result named. Its facets are for the clarify policy
    only. An item with no id grounds nothing, as in Go's harnessRun."""

    id: str = ""

    @field_validator("id", mode="before")
    @classmethod
    def _null_id(cls, value: object) -> object:
        return "" if value is None else value


class ToolResultMessage(BaseModel):
    """A tool_result message, answering the last tool_call. A missing or null
    content or items is empty, as Go's decoder leaves it, so both bridges
    fail on the same lines."""

    model_config = ConfigDict(frozen=True)
    label: ClassVar[str] = "tool_result"

    type: Literal["tool_result"]
    id: str
    content: str = Field("", repr=False)
    items: list[CatalogItem] = []

    @field_validator("content", "items", mode="before")
    @classmethod
    def _null_is_empty(cls, value: object, info: ValidationInfo) -> object:
        if value is None:
            return "" if info.field_name == "content" else []
        return value


_Incoming = TypeVar("_Incoming", RunMessage, ToolResultMessage)


def parse_line(line: bytes, schema: type[_Incoming]) -> _Incoming:
    """Decode one input line as schema. Raises ProtocolError naming the first
    bad field, without its value."""
    try:
        document = json.loads(line.decode("utf-8"))
    except (ValueError, RecursionError):
        raise ProtocolError(
            f"expected a {schema.label} message, got a line that is not JSON"
        ) from None
    try:
        return schema.model_validate(document)
    except ValidationError as err:
        first = err.errors(include_url=False, include_input=False)[0]
        where = ".".join(str(part) for part in first["loc"]) or "message"
        raise ProtocolError(
            f"bad {schema.label} message: {where} {first['type']}"
        ) from None


def encode_line(message: dict) -> bytes:
    """Encode one output line. ASCII escapes keep the line valid UTF-8 even
    when the model's arguments decode to a lone surrogate."""
    return json.dumps(message, separators=(",", ":"), allow_nan=False).encode() + b"\n"


def go_error_result(message: str) -> str:
    """Return {"error": message} as Go's encodeForModel encodes it."""
    encoded = json.dumps({"error": message}, ensure_ascii=False, separators=(",", ":"))
    return encoded.translate(_GO_STRING_ESCAPES)


def argument_object(arguments: str) -> dict | None:
    """Decode the model's arguments string as a JSON object, or return None
    when it is not one. Blank arguments are the model calling with none,
    which is {}. Ports argumentObject in backend/assistant/harness.go."""
    if not arguments.strip():
        return {}
    try:
        parsed = json.loads(arguments, parse_constant=_reject_constant)
    except (ValueError, RecursionError):
        return None
    return parsed if isinstance(parsed, dict) else None


def tool_arguments(arguments: str) -> dict:
    """Decode the model's arguments string to the object a tool_call carries.
    Anything that is not a JSON object is sent as {}."""
    parsed = argument_object(arguments)
    return {} if parsed is None else parsed


def terminal_item(arguments: str) -> str | None:
    """Return the trimmed item_id of a terminal call, or None for τ-Rec's
    abstention: a missing or null item_id, or one of ABSTENTIONS. Ports
    terminalItem in backend/assistant/harness.go, where a number is the id as
    written and the key matches in any case, as Go's decoder matches it."""
    try:
        parsed = json.loads(
            arguments,
            parse_float=str,
            parse_constant=_reject_constant,
        )
    except (ValueError, RecursionError):
        return None
    if not isinstance(parsed, dict):
        return None
    # Go's decoder assigns each matching key in turn, so the last one wins.
    named = [value for key, value in parsed.items() if key.lower() == "item_id"]
    if not named or named[-1] is None:
        return None
    value = named[-1]
    item_id = value if isinstance(value, str) else json.dumps(value)
    item_id = item_id.strip()
    return None if item_id.lower() in ABSTENTIONS else item_id


def _reject_constant(name: str) -> None:
    # json.loads accepts NaN and Infinity; Go's json.Valid does not.
    raise ValueError(f"invalid JSON value {name}")


def recursion_limit(max_model_calls: int) -> int:
    """Return the graph steps a turn may take. As in run_engine, a model call
    takes at most three steps, and the step that hits a cap is one more; the
    graph's own caps end the turn first."""
    return 3 * max_model_calls + 3


def conversation(run: RunMessage) -> list[dict]:
    """Return the model input: the run's system prompt, then its last
    HISTORY_TURNS turns with roles mapped as Agent.conversation maps them."""
    messages = [{"role": "system", "content": run.system}]
    for turn in run.turns[-HISTORY_TURNS:]:
        role = "assistant" if turn.role == "assistant" else "user"
        messages.append({"role": role, "content": turn.content})
    return messages


class ReplyRecorder:
    """Wraps the turn's model to keep the latest reply's own text. The graph
    decides on that text after clean_text cuts it for CineMatch's UI; the
    runner gets it whole, as Go's noteModelText keeps it. Completion.text is
    already trimmed as Go's harness trims it. A failed call keeps the last
    reply's text, as Go notes text only from a reply."""

    def __init__(self, model: ChatModel) -> None:
        self._model = model
        self.text = ""

    async def complete(
        self,
        messages: list[dict],
        tools: list[dict],
        temperature: float,
        max_tokens: int,
    ) -> Completion:
        completion = await self._model.complete(
            messages, tools, temperature, max_tokens
        )
        self.text = completion.text
        return completion


class TurnTools:
    """The ToolExecutor for one turn. It answers the calls the protocol says
    a bridge answers itself and forwards the rest to the runner. The graph
    passes it unknown names too, because Go's execute counts them against the
    run cap before it checks the name. The run cap is the run's tool_calls
    limit, or production's. replies supplies the text a terminal call
    carries."""

    def __init__(
        self,
        run: RunMessage,
        replies: ReplyRecorder,
        next_line: LineReader,
        write_line: LineWriter,
    ) -> None:
        self._definitions = run.tools
        self._known = {definition["function"]["name"] for definition in run.tools}
        self._terminal = run.terminal_tool
        self._max_run_calls = run.limits.caps().max_tool_calls_per_run
        self._replies = replies
        self._next_line = next_line
        self._write_line = write_line
        self._items: set[str] = set()
        self._run_calls = 0
        self._sent = 0
        self._finished = False

    async def list_tools(self) -> list[dict]:
        return self._definitions

    async def call(self, name: str, arguments: str) -> ToolResult:
        """Answer one call in Go's order: once the terminal call has run,
        every call gets runFinishedMessage. A terminal call needs object
        arguments and a grounded item_id or an abstention, then goes to the
        runner with the model's text. Any other call counts against the run
        cap, then an unknown name is refused and a known one forwarded."""
        if self._finished:
            return ToolResult(RUN_FINISHED_RESULT, True)
        if name == self._terminal:
            return await self._terminal_call(arguments)
        if self._run_calls >= self._max_run_calls:
            return ToolResult(TOOL_CAP_RESULT, True)
        self._run_calls += 1
        if name not in self._known:
            return ToolResult(UNKNOWN_TOOL_RESULT, True)
        reply = await self._forward(name, tool_arguments(arguments))
        self._items.update(item.id for item in reply.items if item.id)
        return ToolResult(reply.content, False)

    async def check_round(self) -> RoundReply:
        return RoundReply(end=False, grounded=bool(self._items))

    async def _terminal_call(self, arguments: str) -> ToolResult:
        parsed = argument_object(arguments)
        if parsed is None:
            refusal = f"{self._terminal} arguments were not valid JSON"
            return ToolResult(go_error_result(refusal), True)
        item_id = terminal_item(arguments)
        if item_id is not None and item_id not in self._items:
            refusal = UNGROUNDED_TERMINAL.format(item_id)
            return ToolResult(go_error_result(refusal), True)
        await self._forward(self._terminal, parsed, self._replies.text)
        self._finished = True
        return ToolResult(PRESENTED_RESULT, False)

    async def _forward(
        self, name: str, arguments: dict, text: str | None = None
    ) -> ToolResultMessage:
        """Send one tool_call and return its tool_result. Only the terminal
        call passes text."""
        self._sent += 1
        call_id = f"call_{self._sent}"
        request: dict[str, Any] = {
            "type": "tool_call",
            "id": call_id,
            "name": name,
            "arguments": arguments,
        }
        if text is not None:
            request["text"] = text
        self._write_line(encode_line(request))
        line = await self._next_line()
        if not line:
            raise InputClosed
        reply = parse_line(line, ToolResultMessage)
        if reply.id != call_id:
            raise ProtocolError(f"tool_result id does not answer {call_id}")
        return reply


def done_message(
    kind: str, meter: MeteredModel, text: str = "", error: str = ""
) -> dict:
    """Return the done message for a turn that spent what meter counted."""
    done: dict[str, Any] = {
        "type": "done",
        "kind": kind,
        "text": text,
        "usage": {
            "input_tokens": meter.input_tokens,
            "output_tokens": meter.output_tokens,
        },
        "model_calls": meter.calls,
        "policy": None,
    }
    if kind == DONE_ERROR:
        done["error"] = error
    return done


class Bridge:
    """Runs one turn per run message until the input closes."""

    def __init__(
        self,
        model: ChatModel,
        settings: ModelSettings,
        read_line: LineReader,
        write_line: LineWriter,
    ) -> None:
        self._model = model
        self._settings = settings
        self._read_line = read_line
        self._write_line = write_line

    async def serve(self) -> None:
        """Answer each run message with its tool calls and one done line.
        Returns when the input closes, even in the middle of a turn."""
        while line := await self._next_line():
            try:
                done = await self.run_turn(line)
            except InputClosed:
                return
            self._write_line(encode_line(done))

    async def run_turn(self, line: bytes) -> dict:
        """Run the turn line starts and return its done message. Raises
        InputClosed when the input closes before the turn ends."""
        meter = MeteredModel(self._model)
        replies = ReplyRecorder(meter)
        run_id = ""
        try:
            run = parse_line(line, RunMessage)
            run_id = run.run_id
            if problem := run.limits.problem():
                raise ProtocolError(problem)
            caps = run.limits.caps()
            graph = build_graph(
                replies,
                TurnTools(run, replies, self._next_line, self._write_line),
                terminal_tool=run.terminal_tool,
                answer_unknown_tools=False,
            )
            state = start_state(conversation(run), run.nudges, caps, self._settings)
            final = await graph.ainvoke(
                state, {"recursion_limit": recursion_limit(caps.max_model_calls)}
            )
        except InputClosed:
            raise
        except ProtocolError as err:
            logger.warning("run %r: %s", run_id, err)
            return done_message(DONE_ERROR, meter, error=str(err))
        except Exception as err:
            # Only the class is logged; the message can quote a tool result.
            logger.warning("run %r failed: %s", run_id, type(err).__name__)
            return done_message(
                DONE_ERROR, meter, error=f"bridge failed: {type(err).__name__}"
            )
        if final["kind"] == ERROR:
            logger.warning("run %r: model call failed: %s", run_id, final["error_code"])
        done = _done_for(final, meter, replies.text)
        logger.info(
            "run %r: %s after %d model calls", run_id, done["kind"], meter.calls
        )
        return done

    async def _next_line(self) -> bytes:
        # A blank line carries no message, so it is skipped rather than
        # failing the turn.
        while (line := await self._read_line()) and not line.strip():
            pass
        return line


def _done_for(final: EngineState, meter: MeteredModel, reply_text: str) -> dict:
    kind = final["kind"]
    if kind == PICKS:
        return done_message(DONE_TERMINAL, meter)
    # The graph ended on the cleaned text, but the runner gets the final
    # reply as written, as Go's finishText sends it.
    if kind == TEXT and final["text"]:
        return done_message(DONE_TEXT, meter, reply_text)
    # TurnTools never raises ToolsUnauthorized, so ERROR is a failed model
    # call, which the Go loop also ends by giving up.
    if kind in (TEXT, GAVE_UP, ERROR):
        return done_message(DONE_GAVE_UP, meter)
    # ENDED needs a round check that ends the run, which TurnTools never
    # gives.
    return done_message(DONE_ERROR, meter, error=f"unexpected run kind {kind}")


def _stdin_lines() -> LineReader:
    """Read stdin on a daemon thread. asyncio's pipe transport refuses a file
    on stdin and makes a shared terminal non-blocking, and a daemon thread
    blocked in a read never holds up exit."""
    loop = asyncio.get_running_loop()
    lines: asyncio.Queue[bytes] = asyncio.Queue()

    def pump() -> None:
        for line in iter(sys.stdin.buffer.readline, b""):
            loop.call_soon_threadsafe(lines.put_nowait, line)
        loop.call_soon_threadsafe(lines.put_nowait, b"")

    threading.Thread(target=pump, name="stdin-lines", daemon=True).start()
    return lines.get


def _stdout_lines(stream: BinaryIO) -> LineWriter:
    def write(line: bytes) -> None:
        stream.write(line)
        # The runner waits on each line before it answers.
        stream.flush()

    return write


def parse_args(argv: list[str] | None = None) -> argparse.Namespace:
    """Read the model flags. The defaults are the τ-Rec runs' agent model on
    a local Ollama, with backend/cmd/taurec-bridge's timeout. The model must
    be on loopback, as taurec-bridge requires, so benchmark prompts never
    leave the machine."""
    parser = argparse.ArgumentParser(
        prog="python -m cinematch_engine.harness",
        description=(
            "Run the LangGraph loop for the τ-Rec runner over stdin and stdout, "
            'as "Bridge protocol" in eval/taurec/README.md specifies.'
        ),
    )
    parser.add_argument(
        "--base-url",
        default="http://localhost:11434/v1",
        help="OpenAI-compatible endpoint on loopback, with an explicit port",
    )
    parser.add_argument("--model", default="qwen3:8b")
    parser.add_argument(
        "--reasoning-effort",
        default="none",
        help='sent as reasoning_effort; "none" turns thinking off, and an empty '
        "value leaves the field out",
    )
    parser.add_argument("--temperature", type=float, default=0.0)
    parser.add_argument("--max-tokens", type=int, default=800)
    parser.add_argument(
        "--timeout", type=float, default=180.0, help="seconds per model call"
    )
    args = parser.parse_args(argv)
    if not is_loopback_url(args.base_url):
        parser.error(f"--base-url must be on loopback, got {args.base_url!r}")
    return args


async def _serve_stdio(args: argparse.Namespace, protocol_out: BinaryIO) -> None:
    # Ollama needs no key, and the runner never sends one.
    model = OpenAIChatModel(
        args.base_url,
        args.model,
        reasoning_effort=args.reasoning_effort,
        timeout=args.timeout,
    )
    settings = ModelSettings(temperature=args.temperature, max_tokens=args.max_tokens)
    try:
        await Bridge(
            model, settings, _stdin_lines(), _stdout_lines(protocol_out)
        ).serve()
    finally:
        await model.aclose()


def main(argv: list[str] | None = None) -> None:
    """Serve run messages from stdin until it closes."""
    args = parse_args(argv)
    protocol_out = sys.stdout.buffer
    # A stray print from any library would corrupt the protocol stream, so
    # everything but protocol lines goes to stderr.
    sys.stdout = sys.stderr
    logging.basicConfig(
        level=logging.INFO,
        stream=sys.stderr,
        format="%(asctime)s %(levelname)s %(name)s: %(message)s",
    )
    try:
        asyncio.run(_serve_stdio(args, protocol_out))
    except KeyboardInterrupt:
        pass


if __name__ == "__main__":
    main()
