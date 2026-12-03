"""The engine's HTTP server: POST /run as README.md describes it and
backend/assistant/remote.go calls it. One request is one assistant run, and a
valid request always gets HTTP 200 with a RunReply, because Go charges any
failed call the run's whole token share.

Nothing here logs or records message text, tool arguments or results, the run
token or the API key. Request errors get fixed messages that never quote the
body.
"""

import asyncio
import logging
from collections.abc import AsyncIterator, Callable
from contextlib import AbstractAsyncContextManager, asynccontextmanager
from typing import Final

from opentelemetry import trace
from opentelemetry.trace import SpanKind
from opentelemetry.trace.propagation.tracecontext import (
    TraceContextTextMapPropagator,
)
from pydantic import ValidationError
from starlette.applications import Starlette
from starlette.requests import Request
from starlette.responses import JSONResponse, Response
from starlette.routing import Route

from cinematch_engine.config import EngineConfig, is_loopback_url
from cinematch_engine.contracts import (
    ERROR,
    GAVE_UP,
    ChatModel,
    RunReply,
    RunRequest,
    ToolExecutor,
    ToolsUnauthorized,
)
from cinematch_engine.graph import ENGINE_ERROR, TOOLS_UNAUTHORIZED, run_engine
from cinematch_engine.model import OpenAIChatModel
from cinematch_engine.tools import McpToolExecutor

logger = logging.getLogger(__name__)

MAX_BODY_BYTES: Final = 256 << 10
"""The largest POST /run body read. Go sends the system prompt and at most 8
turns, well under this."""

MAX_DEADLINE_MS: Final = 120_000

AGENT_NAME: Final = "cinematch-langgraph"
"""gen_ai.agent.name on the run span. Go's own loop is cinematch-assistant."""

ToolsFactory = Callable[[str, str], AbstractAsyncContextManager[ToolExecutor]]
"""Opens the tool server session for one run from tools.url and tools.token."""

_tracer = trace.get_tracer("cinematch-engine")
# Go injects W3C trace context only. The global propagator would also read
# baggage, which can carry anything.
_trace_context = TraceContextTextMapPropagator()


def create_app(
    config: EngineConfig,
    *,
    model: ChatModel | None = None,
    tools_factory: ToolsFactory | None = None,
) -> Starlette:
    """Return the engine's ASGI app, serving POST /run only. model defaults
    to the OpenAI-compatible client config describes, closed when the app
    shuts down. tools_factory defaults to McpToolExecutor."""
    owned_model: OpenAIChatModel | None = None
    if model is None:
        owned_model = OpenAIChatModel(
            config.llm_base_url,
            config.llm_model,
            api_key=config.llm_api_key,
            reasoning_effort=config.llm_reasoning_effort,
        )
        model = owned_model
    chat_model: ChatModel = model
    open_tools: ToolsFactory = tools_factory or McpToolExecutor

    async def run(request: Request) -> Response:
        received = asyncio.get_running_loop().time()
        body = await _read_body(request)
        if body is None:
            return _refuse(413, "request body over 256 KB")
        try:
            run_request = RunRequest.model_validate_json(body)
        except ValidationError:
            return _refuse(400, "request body is not a valid run request")
        if not is_loopback_url(run_request.tools.url):
            return _refuse(400, "tools.url must be a loopback URL")
        if not 1 <= run_request.deadline_ms <= MAX_DEADLINE_MS:
            return _refuse(400, "deadline_ms must be between 1 and 120000")

        deadline = received + run_request.deadline_ms / 1000
        with _tracer.start_as_current_span(
            f"invoke_agent {AGENT_NAME}",
            context=_trace_context.extract(request.headers),
            kind=SpanKind.SERVER,
            attributes={
                "gen_ai.operation.name": "invoke_agent",
                "gen_ai.agent.name": AGENT_NAME,
                "gen_ai.request.model": config.llm_model,
            },
            # Both would copy the exception's message, which can quote a
            # tool result.
            record_exception=False,
            set_status_on_exception=False,
        ) as span:
            reply = await _run(run_request, deadline, chat_model, open_tools)
            span.set_attribute("cinematch.reply.kind", reply.kind)
            span.set_attribute("gen_ai.usage.input_tokens", reply.usage.input_tokens)
            span.set_attribute("gen_ai.usage.output_tokens", reply.usage.output_tokens)
            if reply.error_code:
                span.set_attribute("error.type", reply.error_code)
        return Response(reply.model_dump_json(), media_type="application/json")

    @asynccontextmanager
    async def lifespan(app: Starlette) -> AsyncIterator[None]:
        try:
            yield
        finally:
            if owned_model is not None:
                await owned_model.aclose()

    return Starlette(routes=[Route("/run", run, methods=["POST"])], lifespan=lifespan)


async def _read_body(request: Request) -> bytes | None:
    """Read the body, or return None once it passes MAX_BODY_BYTES."""
    declared = request.headers.get("content-length", "")
    if declared.isascii() and declared.isdigit() and int(declared) > MAX_BODY_BYTES:
        return None
    body = bytearray()
    async for chunk in request.stream():
        body += chunk
        if len(body) > MAX_BODY_BYTES:
            return None
    return bytes(body)


def _refuse(status: int, message: str) -> Response:
    return JSONResponse({"error": message}, status_code=status)


async def _run(
    run_request: RunRequest,
    deadline: float,
    model: ChatModel,
    open_tools: ToolsFactory,
) -> RunReply:
    """Open the tool server session and run the loop, both before deadline,
    a loop.time() value."""
    span = trace.get_current_span()
    opening = asyncio.timeout_at(deadline)
    try:
        async with opening:
            session = open_tools(run_request.tools.url, run_request.tools.token)
            tools = await session.__aenter__()
    except ToolsUnauthorized:
        return RunReply(kind=ERROR, error_code=TOOLS_UNAUTHORIZED)
    except Exception as err:
        if opening.expired():
            span.add_event("cinematch.deadline")
            return RunReply(kind=GAVE_UP)
        return _engine_error("tools session did not open", err)

    try:
        loop = asyncio.get_running_loop()
        # Truncated, so the loop never gets more time than is left.
        remaining_ms = int((deadline - loop.time()) * 1000)
        if remaining_ms < 1:
            span.add_event("cinematch.deadline")
            return RunReply(kind=GAVE_UP)
        remaining = run_request.model_copy(update={"deadline_ms": remaining_ms})
        return await run_engine(remaining, model, tools)
    except Exception as err:
        return _engine_error("engine run failed", err)
    finally:
        try:
            await session.__aexit__(None, None, None)
        except Exception as err:
            logger.warning("tools session did not close: %s", type(err).__name__)


def _engine_error(what: str, err: Exception) -> RunReply:
    # Only the class is logged or recorded: the message can quote a tool
    # result or the request.
    logger.warning("%s: %s", what, type(err).__name__)
    trace.get_current_span().add_event(
        "cinematch.engine_error", {"error.type": type(err).__name__}
    )
    return RunReply(kind=ERROR, error_code=ENGINE_ERROR)
