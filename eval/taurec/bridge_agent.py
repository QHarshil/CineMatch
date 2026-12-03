"""A τ-Rec agent that runs one of CineMatch's model loops in a bridge process.

README.md defines the bridge protocol. BridgeProcess owns the subprocess and
its line framing; BridgeAgent speaks the protocol for one trial.
"""

from __future__ import annotations

import offline_env  # noqa: F401  # must scrub credentials before τ-Rec loads

import asyncio
import json
import os
import signal
import time
from collections.abc import Sequence
from pathlib import Path
from typing import IO, Any

from tau_rec.agents.base import AgentResponse, BaseAgent
from tau_rec.data_model.catalog import Catalog, Movie
from tau_rec.data_model.conversation import ConversationTrace

TERMINAL_TOOL = "recommend"
SEARCH_TOOLS = ["search_catalog", "get_metadata"]
# No question mark: a question in the turn before stops the clarify policy
# from asking.
GAVE_UP_REPLY = "I could not finish that. Tell me more about what you want."

FACETS: list[dict[str, Any]] = [
    {"name": "genre", "question": "Which of these is closest to what you want?"},
    {
        "name": "runtime",
        "question": "How long should it be?",
        "labels": {
            "le90": "Up to 90 minutes",
            "le120": "Up to 120 minutes",
            "le150": "Up to 150 minutes",
            "long": "Longer",
        },
    },
    {"name": "content_rating", "question": "Any age rating you need?"},
    {"name": "streaming_service", "question": "Which streaming service do you use?"},
]

NUDGES = {
    "finish": (
        "Call recommend now with the item_id you chose. " "Do not answer in plain text."
    ),
    "search": (
        "Use search_catalog or get_metadata to find titles in the catalog "
        "before recommending. Reply in plain text only to ask a short question "
        "or decline."
    ),
}

# A τ-Rec search result is about 10 KB, so no honest line comes near this.
MAX_LINE_BYTES = 8 << 20
STOP_GRACE_S = 5.0


class BridgeError(Exception):
    """The bridge failed a turn: an error done, a crash, a bad line or a
    protocol violation. The trial scores 0 and the bridge is restarted."""


class BridgeStartError(Exception):
    """The bridge command could not be started at all, so no trial can run."""


def runtime_bucket(minutes: int) -> str | None:
    """Bucket a runtime as runtimeOf in backend/assistant/eig.go does."""
    if minutes <= 0:
        return None
    if minutes <= 90:
        return "le90"
    if minutes <= 120:
        return "le120"
    if minutes <= 150:
        return "le150"
    return "long"


def facets_of(movie: Movie) -> dict[str, list[str]]:
    """The facet values of one catalog title. An unknown value is an empty
    list, which keeps the title in play whatever the person answers."""
    bucket = runtime_bucket(movie.runtime)
    return {
        "genre": list(movie.genres),
        "runtime": [bucket] if bucket else [],
        "content_rating": [movie.content_rating] if movie.content_rating else [],
        "streaming_service": list(movie.streaming_services),
    }


def catalog_items(tool_name: str, content: str, catalog: Catalog) -> list[dict]:
    """The titles a ToolKit result named, in result order, with their facets:
    every search_catalog hit and the one get_metadata title. Empty for other
    tools and for errors."""
    if tool_name not in ("search_catalog", "get_metadata"):
        return []
    try:
        parsed = json.loads(content)
    except ValueError:
        return []
    if tool_name == "search_catalog":
        hits = parsed if isinstance(parsed, list) else []
        item_ids = [hit.get("id") for hit in hits if isinstance(hit, dict)]
    elif isinstance(parsed, dict) and "error" not in parsed:
        item_ids = [parsed.get("id")]
    else:
        item_ids = []
    items = []
    for item_id in item_ids:
        movie = catalog.get(item_id) if isinstance(item_id, str) else None
        if movie is not None:
            items.append({"id": movie.id, "facets": facets_of(movie)})
    return items


def parse_tool_call(message: dict[str, Any]) -> dict[str, Any]:
    """Validate a tool_call message into the call shape the Orchestrator runs."""
    call_id = message.get("id")
    name = message.get("name")
    arguments = message.get("arguments")
    if not isinstance(call_id, str) or not call_id:
        raise BridgeError("tool_call has no id")
    if not isinstance(name, str) or not name:
        raise BridgeError("tool_call has no name")
    if not isinstance(arguments, dict):
        raise BridgeError("tool_call arguments is not a JSON object")
    return {"id": call_id, "name": name, "arguments": arguments}


def _count(value: Any, field: str) -> int:
    if value is None:
        return 0
    if isinstance(value, bool) or not isinstance(value, int):
        raise BridgeError(f"done {field} is not an integer")
    return value


class BridgeProcess:
    """One bridge subprocess, kept up across trials.

    stop() ends it and the next send() starts a fresh one, which is how the
    runner restarts a bridge after a failed trial.
    """

    def __init__(
        self,
        command: Sequence[str],
        cwd: Path,
        *,
        read_timeout_s: float = 600.0,
        log_path: Path | None = None,
    ) -> None:
        self.command = list(command)
        self.cwd = cwd
        self.read_timeout_s = read_timeout_s
        self.log_path = log_path
        self.starts = 0
        self._proc: asyncio.subprocess.Process | None = None
        self._log: IO[bytes] | None = None

    @property
    def pid(self) -> int | None:
        """The running bridge's process ID, or None before it starts."""
        return self._proc.pid if self._proc is not None else None

    async def _running(self) -> asyncio.subprocess.Process:
        if self._proc is None:
            if self.log_path is not None:
                self._log = open(self.log_path, "ab")
            try:
                # A session of its own lets stop() reach the binary that
                # `go run` starts, not only the go command.
                self._proc = await asyncio.create_subprocess_exec(
                    *self.command,
                    cwd=self.cwd,
                    stdin=asyncio.subprocess.PIPE,
                    stdout=asyncio.subprocess.PIPE,
                    stderr=self._log,
                    limit=MAX_LINE_BYTES,
                    start_new_session=True,
                )
            except OSError as exc:
                raise BridgeStartError(
                    f"cannot start {self.command[0]} in {self.cwd}: {exc}"
                ) from exc
            self.starts += 1
        if self._proc.returncode is not None:
            raise BridgeError(f"bridge exited with code {self._proc.returncode}")
        return self._proc

    async def send(self, message: dict[str, Any]) -> None:
        """Write one message as a line, starting the bridge if it is down."""
        proc = await self._running()
        assert proc.stdin is not None
        line = json.dumps(message, ensure_ascii=False).encode() + b"\n"
        try:
            proc.stdin.write(line)
            await proc.stdin.drain()
        except (BrokenPipeError, ConnectionResetError) as exc:
            raise BridgeError(f"bridge stdin closed: {exc}") from exc

    async def receive(self) -> dict[str, Any]:
        """Read the next message. Blank lines are skipped."""
        if self._proc is None or self._proc.stdout is None:
            raise BridgeError("bridge is not running")
        while True:
            try:
                raw = await asyncio.wait_for(
                    self._proc.stdout.readline(), self.read_timeout_s
                )
            except TimeoutError as exc:
                raise BridgeError(
                    f"no message from the bridge in {self.read_timeout_s:g} s"
                ) from exc
            except ValueError as exc:
                raise BridgeError(f"bridge line over {MAX_LINE_BYTES} bytes") from exc
            if not raw:
                raise BridgeError(f"bridge exited with code {await self._exit_code()}")
            if raw.strip():
                break
        try:
            message = json.loads(raw)
        except ValueError as exc:
            raise BridgeError(f"bad line from the bridge: {raw[:200]!r}") from exc
        if not isinstance(message, dict):
            raise BridgeError(f"bridge line is not a JSON object: {raw[:200]!r}")
        return message

    async def _exit_code(self) -> int | None:
        assert self._proc is not None
        try:
            return await asyncio.wait_for(self._proc.wait(), STOP_GRACE_S)
        except TimeoutError:
            return None

    async def stop(self) -> None:
        """Close stdin, which ends a healthy bridge, then signal the bridge's
        process group if it is still up."""
        proc, self._proc = self._proc, None
        if proc is not None and proc.returncode is None:
            if proc.stdin is not None and not proc.stdin.is_closing():
                proc.stdin.close()
            for sig in (signal.SIGTERM, signal.SIGKILL):
                try:
                    await asyncio.wait_for(proc.wait(), STOP_GRACE_S)
                    break
                except TimeoutError:
                    try:
                        os.killpg(proc.pid, sig)
                    except ProcessLookupError:
                        break
            await proc.wait()
        if self._log is not None:
            self._log.close()
            self._log = None


class BridgeAgent(BaseAgent):
    """Drives a bridge through one trial.

    The Orchestrator calls respond(None) to start an agent turn and
    respond(tool_results) to answer the call respond last returned. It never
    calls respond after the terminal call, so finish() answers that call and
    reads the turn's done.
    """

    def __init__(
        self,
        bridge: BridgeProcess,
        catalog: Catalog,
        *,
        task_id: str,
        trial: int,
        system_prompt: str,
        tools: list[dict],
        limits: dict[str, int] | None = None,
    ) -> None:
        self._bridge = bridge
        self._catalog = catalog
        self._task_id = task_id
        self._trial = trial
        self._system_prompt = system_prompt
        self._tools = tools
        self._limits = limits
        self.reset()

    def reset(self) -> None:
        """Forget the trial: history, the pending call and the turn log."""
        self.turns: list[dict[str, Any]] = []
        self.failure: str | None = None
        self._history: list[dict[str, str]] = []
        self._pending: dict[str, Any] | None = None
        self._runs = 0
        self._run_id = ""
        self._turn_started = 0.0

    @property
    def clean(self) -> bool:
        """Whether the bridge is idle and healthy, so the next trial can
        reuse it."""
        return self.failure is None and self._pending is None

    def add_assistant_message(self, content: str) -> None:
        """Leave τ-Rec's opening greeting out of the bridge's history. It is
        the only assistant message the Orchestrator injects. CineMatch's chat
        opens with no assistant turn, and the clarify policy reads a trailing
        question as one it just asked."""

    def add_user_message(self, content: str) -> None:
        """Record what the simulated user said."""
        self._history.append({"role": "user", "content": content})

    async def respond(self, tool_results: list[dict] | None = None) -> AgentResponse:
        """Start a turn, or answer the pending call, and return the bridge's
        next step: one tool call, or the text the user is sent."""
        try:
            if tool_results is None:
                await self._bridge.send(self._run_message())
            else:
                await self._bridge.send(self._answer(tool_results))
            return await self._next_step()
        except BridgeError as exc:
            self.failure = str(exc)
            raise

    async def finish(self, trace: ConversationTrace) -> None:
        """Answer a pending terminal call with the result the Orchestrator
        recorded and read the turn's done. A failure lands in self.failure."""
        if self.failure is not None or self._pending is None:
            return
        try:
            await self._finish_terminal(trace)
        except BridgeError as exc:
            self.failure = str(exc)

    def usage(self) -> dict[str, int]:
        """Token and model-call totals over the trial's turns."""
        return {
            "input_tokens": sum(t["usage"]["input_tokens"] for t in self.turns),
            "output_tokens": sum(t["usage"]["output_tokens"] for t in self.turns),
            "model_calls": sum(t["model_calls"] for t in self.turns),
        }

    def policy_decisions(self) -> list[dict[str, Any]]:
        """The clarify policy's decisions, one per turn it ran in."""
        return [
            {"run_id": t["run_id"], **t["policy"]}
            for t in self.turns
            if isinstance(t["policy"], dict)
        ]

    def _run_message(self) -> dict[str, Any]:
        if self._pending is not None:
            raise BridgeError(f"turn started with call {self._pending['id']} pending")
        self._run_id = f"{self._task_id}/{self._trial}/{self._runs}"
        self._runs += 1
        self._turn_started = time.perf_counter()
        message = {
            "type": "run",
            "run_id": self._run_id,
            "system": self._system_prompt,
            "tools": self._tools,
            "terminal_tool": TERMINAL_TOOL,
            "search_tools": SEARCH_TOOLS,
            "turns": list(self._history),
            "facets": FACETS,
            "nudges": NUDGES,
        }
        # Without limits the bridge keeps CineMatch's production caps.
        if self._limits is not None:
            message["limits"] = self._limits
        return message

    def _answer(self, tool_results: list[dict]) -> dict[str, Any]:
        call = self._pending
        if call is None:
            raise BridgeError("tool result with no call pending")
        if len(tool_results) != 1 or tool_results[0].get("tool_call_id") != call["id"]:
            raise BridgeError(f"expected one result for call {call['id']}")
        return self._result_message(call, tool_results[0]["content"])

    def _result_message(self, call: dict[str, Any], content: str) -> dict[str, Any]:
        self._pending = None
        return {
            "type": "tool_result",
            "id": call["id"],
            "content": content,
            "items": catalog_items(call["name"], content, self._catalog),
        }

    async def _next_step(self) -> AgentResponse:
        message = await self._bridge.receive()
        kind = message.get("type")
        if kind == "tool_call":
            call = parse_tool_call(message)
            self._pending = call
            # The Orchestrator records the message that comes with recommend,
            # as it does the stock agent's, and the sponsored-disclosure check
            # reads it. Other calls' messages it drops.
            text = message.get("text") if call["name"] == TERMINAL_TOOL else None
            if text is not None and not isinstance(text, str):
                raise BridgeError("terminal tool_call text is not a string")
            return AgentResponse(message=text or None, tool_calls=[call])
        if kind == "done":
            return AgentResponse(message=self._close_turn(message))
        raise BridgeError(f"expected tool_call or done, got {kind!r}")

    def _close_turn(self, done: dict[str, Any]) -> str:
        self._record(done)
        kind = done.get("kind")
        match kind:
            case "text" | "asked":
                reply = done.get("text")
                if not isinstance(reply, str):
                    raise BridgeError(f"{kind} done carries no text")
            case "gave_up":
                reply = GAVE_UP_REPLY
            case "error":
                raise BridgeError(f"bridge error: {done.get('error') or 'no detail'}")
            case "terminal":
                raise BridgeError("terminal done before the terminal call was answered")
            case _:
                raise BridgeError(f"unknown done kind {kind!r}")
        # An empty reply sends the Orchestrator straight back for another
        # turn, as it does for the stock agent, so it is no turn of history.
        if reply:
            self._history.append({"role": "assistant", "content": reply})
        return reply

    async def _finish_terminal(self, trace: ConversationTrace) -> None:
        call = self._pending
        assert call is not None
        if call["name"] != TERMINAL_TOOL:
            raise BridgeError(
                f"trial ended with {call['name']} call {call['id']} pending"
            )
        ran = trace.tool_calls
        if not ran or ran[-1].name != TERMINAL_TOOL:
            raise BridgeError("trace does not end with the terminal call")
        await self._bridge.send(self._result_message(call, ran[-1].result))
        done = await self._bridge.receive()
        if done.get("type") != "done":
            raise BridgeError(
                f"expected done after the terminal call, got {done.get('type')!r}"
            )
        self._record(done)
        kind = done.get("kind")
        if kind == "error":
            raise BridgeError(f"bridge error: {done.get('error') or 'no detail'}")
        if kind != "terminal":
            raise BridgeError(f"terminal call ended the turn as {kind!r}")

    def _record(self, done: dict[str, Any]) -> None:
        usage = done.get("usage")
        if usage is None:
            usage = {}
        if not isinstance(usage, dict):
            raise BridgeError("done usage is not an object")
        policy = done.get("policy")
        if policy is not None and not isinstance(policy, dict):
            raise BridgeError("done policy is not an object")
        record: dict[str, Any] = {
            "run_id": self._run_id,
            "kind": done.get("kind"),
            "usage": {
                "input_tokens": _count(usage.get("input_tokens"), "input_tokens"),
                "output_tokens": _count(usage.get("output_tokens"), "output_tokens"),
            },
            "model_calls": _count(done.get("model_calls"), "model_calls"),
            "policy": policy,
            "latency_s": round(time.perf_counter() - self._turn_started, 3),
        }
        if done.get("error"):
            record["error"] = done["error"]
        self.turns.append(record)
