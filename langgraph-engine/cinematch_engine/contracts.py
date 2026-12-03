"""Types shared across the engine.

The pydantic models are the POST /run wire contract in README.md, sent and
read by backend/assistant/remote.go. The dataclasses, exceptions and protocols
sit between the graph and its two clients: the OpenAI-compatible model and the
Go tool server over MCP.
"""

from dataclasses import dataclass
from typing import Final, Literal, Protocol

from pydantic import BaseModel, ConfigDict, Field

PICKS: Final = "picks"
"""present_picks was accepted; the tool server's result said presented."""

TEXT: Final = "text"
"""The model finished with text, after any nudges."""

GAVE_UP: Final = "gave_up"
"""A model-call, token or deadline cap ended the run."""

ERROR: Final = "error"
"""A model call failed; error_code says how."""

ENDED: Final = "ended"
"""The round check replied end: Go ended the run with the clarify policy's
question or slate."""

Kind = Literal["picks", "text", "gave_up", "error", "ended"]


class Message(BaseModel):
    """One chat message as Go sends it. The content stays out of repr because
    prompts are never logged."""

    model_config = ConfigDict(frozen=True)

    role: str
    content: str = Field(repr=False)


class Nudges(BaseModel):
    """The Go loop's nudge texts, each sent at most once per run as a user
    message."""

    model_config = ConfigDict(frozen=True)

    finish: str
    search: str


class Limits(BaseModel):
    """The caps only the engine can see. Go also enforces
    max_tool_calls_per_run inside the tool server."""

    model_config = ConfigDict(frozen=True)

    max_model_calls: int
    max_tool_calls_per_turn: int
    max_tool_calls_per_run: int
    max_run_tokens: int
    max_ungrounded_reply: int


class ModelSettings(BaseModel):
    """Sampling settings. The model name, base URL and key come from the
    engine's environment, never from the request."""

    model_config = ConfigDict(frozen=True)

    temperature: float
    max_tokens: int


class ToolsEndpoint(BaseModel):
    """Where the run's MCP tool server listens, and the bearer token that is
    valid for this run only. The token stays out of repr."""

    model_config = ConfigDict(frozen=True)

    url: str
    token: str = Field(repr=False)


class RunRequest(BaseModel):
    """The body of POST /run: one assistant run. deadline_ms is the engine's
    whole budget, counted from receipt."""

    model_config = ConfigDict(frozen=True)

    messages: list[Message]
    nudges: Nudges
    limits: Limits
    model: ModelSettings
    tools: ToolsEndpoint
    deadline_ms: int


@dataclass(frozen=True)
class Usage:
    """Token counts for one model call, or the sum over a run."""

    input_tokens: int = 0
    output_tokens: int = 0


class RunReply(BaseModel):
    """The JSON reply to POST /run. usage is summed over every model call and
    charged to the shared daily budget; model_calls and model_ms go to the done
    event's timing."""

    kind: Kind
    text: str = ""
    usage: Usage = Usage()
    model_calls: int = 0
    model_ms: int = 0
    error_code: str = ""


@dataclass(frozen=True)
class Completion:
    """One model reply. message is the assistant message to send back verbatim
    on the next call. text is its content with <think>...</think> blocks
    removed and trimmed. tool_calls are the raw dicts, with function.arguments
    always a string."""

    message: dict
    text: str
    tool_calls: list[dict]
    finish_reason: str
    usage: Usage


@dataclass(frozen=True)
class ToolResult:
    """One tool result: the JSON text the Go loop would put in its tool
    message. is_error is true when the tool failed or refused the call; the
    text goes to the model either way."""

    text: str
    is_error: bool


@dataclass(frozen=True)
class RoundReply:
    """The tool server's view of the run after a round of tool calls. end is
    true once Go has ended the run, with the clarify policy's question or slate
    or otherwise; the engine then stops and replies ENDED. grounded is true once
    a tool returned catalog titles, which picks the finish nudge over the search
    nudge."""

    end: bool
    grounded: bool


class ModelError(Exception):
    """A model call failed. code is "rate_limited" for HTTP 429,
    "http_<status>" for another non-200 status, "timeout", "request_failed"
    when the provider could not be reached, or "bad_response" when the body is
    not a usable completion. The run then replies ERROR with
    this code; the call is never retried."""

    def __init__(self, code: str) -> None:
        super().__init__(code)
        self.code = code


class ToolsUnauthorized(Exception):
    """The tool server refused the run token with HTTP 401, because the token
    is unknown or has expired. The engine stops and replies ERROR with
    error_code "tools_unauthorized"."""


class ChatModel(Protocol):
    """An OpenAI-compatible chat model."""

    async def complete(
        self,
        messages: list[dict],
        tools: list[dict],
        temperature: float,
        max_tokens: int,
    ) -> Completion:
        """Run one chat completion. Raises ModelError on failure."""
        ...


class ToolExecutor(Protocol):
    """The Go tool server for one run, reached over MCP with the run's bearer
    token. Every method raises ToolsUnauthorized on HTTP 401."""

    async def list_tools(self) -> list[dict]:
        """Return the tools as OpenAI-format definitions, with Go's raw JSON
        schemas as the parameters."""
        ...

    async def call(self, name: str, arguments: str) -> ToolResult:
        """Call one tool with the model's arguments string, unvalidated, since
        Go parses it leniently."""
        ...

    async def check_round(self) -> RoundReply | None:
        """Ask where the run stands after a round of tool calls. Returns None
        when the check failed for a reason other than HTTP 401."""
        ...
