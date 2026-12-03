"""The Go tool server's client: tools over MCP, and the round check over plain
HTTP. README.md, sections "Tools over MCP" and "Round check", is the contract;
backend/assistant/toolserver.go is the server.
"""

import asyncio
import json
import logging
from collections.abc import Coroutine
from typing import Any, Final, Self

import httpx
import httpx2
from mcp import Client, MCPError
from mcp.client.streamable_http import streamable_http_client
from mcp.types import TextContent

from cinematch_engine.contracts import RoundReply, ToolResult, ToolsUnauthorized

INVALID_ARGUMENTS: Final = '{"error":"arguments were not valid JSON"}'
"""The result for arguments that are not a JSON object. Go never sees them."""

DEFAULT_TIMEOUT: Final = 15.0
"""The HTTP timeout in seconds, for connecting and for each read. Go caps each
tool at 8 seconds (toolTimeout), so a reply slower than this means Go is
stuck."""

# The SDK logs every JSON-RPC message at DEBUG, tool arguments and results
# included.
logging.getLogger("mcp.client.streamable_http").setLevel(logging.INFO)


class McpToolExecutor:
    """The ToolExecutor for one run: an MCP client session on the Go tool
    server, with the run's bearer token on every request.

    The session lives in a task of its own. The SDK sends each HTTP request
    from a task group, and a request that fails there, with a refused
    connection or a timeout, cancels the task that opened the session. Holding
    the session in a separate task keeps that cancellation out of the graph,
    which may call from any task. The caller gets the failure as an exception.

    A 401 reaches the SDK's caller as the same MCPError a 500 does, so a
    response hook watches the status instead. A refused token never works
    again, so once one request is refused, any MCP error raises
    ToolsUnauthorized.

    Both HTTP clients ignore proxy settings in the environment, so the token
    never leaves loopback. mcp_transport and round_transport replace the
    network in tests. The MCP SDK uses httpx2 and the round check uses httpx,
    so each takes its own.
    """

    def __init__(
        self,
        url: str,
        token: str,
        *,
        timeout: float = DEFAULT_TIMEOUT,
        mcp_transport: httpx2.AsyncBaseTransport | None = None,
        round_transport: httpx.AsyncBaseTransport | None = None,
    ) -> None:
        self._url = url
        self._headers = {"Authorization": f"Bearer {token}"}
        self._timeout = timeout
        self._mcp_transport = mcp_transport
        self._round_transport = round_transport
        self._refused = False
        self._client: Client | None = None
        self._rounds: httpx.AsyncClient | None = None
        self._session: asyncio.Task[None] | None = None
        self._release = asyncio.Event()
        # Go numbers tool calls in arrival order. asyncio.Lock wakes waiters
        # first come, first served, so calls made together still arrive in
        # the order they were made.
        self._one_call_at_a_time = asyncio.Lock()

    def __repr__(self) -> str:
        return f"McpToolExecutor(url={self._url!r})"

    async def __aenter__(self) -> Self:
        """Open the MCP session. Raises ToolsUnauthorized on HTTP 401, and
        otherwise the SDK's own exception, such as httpx2.ConnectError when
        nothing listens at url."""
        opened: asyncio.Future[Client] = asyncio.get_running_loop().create_future()
        self._session = asyncio.create_task(self._hold_session(opened))
        self._session.add_done_callback(_retrieve_exception)
        try:
            await asyncio.wait(
                {opened, self._session}, return_when=asyncio.FIRST_COMPLETED
            )
        except BaseException:
            self._session.cancel()
            raise
        if not opened.done():
            raise self._failure()
        self._client = opened.result()
        self._rounds = httpx.AsyncClient(
            headers=self._headers,
            timeout=self._timeout,
            transport=self._round_transport,
            trust_env=False,
        )
        return self

    async def __aexit__(self, *exc_info: object) -> None:
        self._client = None
        if self._rounds is not None:
            await self._rounds.aclose()
            self._rounds = None
        self._release.set()
        if self._session is not None:
            await asyncio.wait({self._session})

    async def list_tools(self) -> list[dict]:
        """Return the tools as OpenAI-format definitions, with Go's input
        schemas as the parameters, unchanged."""
        client = self._connected()
        definitions = []
        cursor: str | None = None
        while True:
            page = await self._request(client.list_tools(cursor=cursor))
            for tool in page.tools:
                definitions.append(
                    {
                        "type": "function",
                        "function": {
                            "name": tool.name,
                            "description": tool.description or "",
                            "parameters": tool.input_schema,
                        },
                    }
                )
            cursor = page.next_cursor
            if cursor is None:
                return definitions

    async def call(self, name: str, arguments: str) -> ToolResult:
        """Call one tool with the model's arguments string. Empty arguments
        mean {}. Anything else that is not a JSON object gets INVALID_ARGUMENTS
        without reaching Go. The values inside are not checked, because Go
        parses them leniently. Calls made at the same time are sent one at a
        time, in the order they were made.

        Raises ToolsUnauthorized on HTTP 401, and MCPError when the server
        rejects the request itself, such as for an unknown tool name.
        """
        client = self._connected()
        if arguments.strip():
            try:
                parsed = json.loads(arguments)
            except (ValueError, RecursionError):
                return ToolResult(INVALID_ARGUMENTS, True)
            if not isinstance(parsed, dict):
                return ToolResult(INVALID_ARGUMENTS, True)
        else:
            parsed = {}
        async with self._one_call_at_a_time:
            outcome = await self._request(client.call_tool(name, parsed))
        # Go always sends one text block.
        text = "".join(
            block.text for block in outcome.content if isinstance(block, TextContent)
        )
        return ToolResult(text, outcome.is_error)

    async def check_round(self) -> RoundReply | None:
        """POST {url}round. Returns None on any failure but HTTP 401, which
        raises ToolsUnauthorized."""
        if self._rounds is None:
            raise RuntimeError("McpToolExecutor is not open")
        try:
            response = await self._rounds.post(self._url + "round", json={})
        except httpx.HTTPError:
            return None
        if response.status_code == 401:
            self._refused = True
            raise _unauthorized()
        if response.status_code != 200:
            return None
        try:
            body = response.json()
        except ValueError:
            return None
        if not isinstance(body, dict):
            return None
        end, grounded = body.get("end"), body.get("grounded")
        if not isinstance(end, bool) or not isinstance(grounded, bool):
            return None
        return RoundReply(end=end, grounded=grounded)

    async def _hold_session(self, opened: asyncio.Future[Client]) -> None:
        http = httpx2.AsyncClient(
            headers=self._headers,
            timeout=self._timeout,
            transport=self._mcp_transport,
            trust_env=False,
            event_hooks={"response": [self._note_status]},
        )
        transport = streamable_http_client(self._url, http_client=http)
        # The response cache is off, since it would answer a repeated
        # tools/list without asking Go, even after the token expired.
        async with http, Client(transport, cache=None) as client:
            opened.set_result(client)
            await self._release.wait()

    async def _note_status(self, response: httpx2.Response) -> None:
        if response.status_code == 401:
            self._refused = True

    async def _request[T](self, request: Coroutine[Any, Any, T]) -> T:
        """Await one MCP request, unless the session task ends first."""
        assert self._session is not None
        if self._session.done():
            request.close()
            raise self._failure()
        pending = asyncio.ensure_future(request)
        pending.add_done_callback(_retrieve_exception)
        try:
            await asyncio.wait(
                {pending, self._session}, return_when=asyncio.FIRST_COMPLETED
            )
        except BaseException:
            pending.cancel()
            raise
        if not pending.done():
            pending.cancel()
            raise self._failure()
        try:
            return pending.result()
        except MCPError:
            if self._refused:
                raise _unauthorized() from None
            raise

    def _connected(self) -> Client:
        if self._client is None:
            raise RuntimeError("McpToolExecutor is not open")
        return self._client

    def _failure(self) -> BaseException:
        """The exception for a session task that has ended: ToolsUnauthorized
        after a 401, else the first exception inside the SDK's task groups."""
        if self._refused:
            return _unauthorized()
        assert self._session is not None
        cause = None if self._session.cancelled() else self._session.exception()
        while isinstance(cause, BaseExceptionGroup) and cause.exceptions:
            cause = cause.exceptions[0]
        return cause or ConnectionError("the MCP session ended")


def _unauthorized() -> ToolsUnauthorized:
    return ToolsUnauthorized("the tool server refused the run token")


def _retrieve_exception(task: asyncio.Future[Any]) -> None:
    """Mark a task's exception as seen, so asyncio does not log it when the
    caller has already handled the failure another way."""
    if not task.cancelled():
        task.exception()
