import asyncio
import json
import logging
import socket
from collections.abc import AsyncIterator
from contextlib import asynccontextmanager

import httpx
import httpx2
import mcp.types as types
import pytest
from mcp import MCPError
from mcp.server.lowlevel import Server
from mcp.server.streamable_http_manager import StreamableHTTPSessionManager
from starlette.datastructures import Headers
from starlette.responses import PlainTextResponse, Response

from cinematch_engine.contracts import RoundReply, ToolResult, ToolsUnauthorized
from cinematch_engine.tools import INVALID_ARGUMENTS, McpToolExecutor

TOKEN = "t" * 43
URL = "http://127.0.0.1:8091/"

# Fields a schema normaliser would drop or rewrite: a type list, anyOf, $defs,
# an x- extension, and quoted bounds Go would still accept.
SEARCH_SCHEMA = {
    "type": "object",
    "properties": {
        "query": {"type": "string", "description": "The mood, plot, theme, or title"},
        "limit": {"type": ["integer", "string"], "minimum": 1, "maximum": 10},
        "genres": {
            "anyOf": [
                {"type": "array", "items": {"type": "string"}},
                {"type": "string", "description": "comma-separated"},
            ]
        },
        "era": {"$ref": "#/$defs/era"},
    },
    "required": ["query"],
    "additionalProperties": False,
    "$defs": {"era": {"enum": ["1990s", "pre1970"]}},
    "x-cinematch-lenient": True,
}
PICKS_SCHEMA = {"type": "object", "properties": {}}


class FakeToolServer:
    """A stand-in for backend/assistant/toolserver.go: stateless MCP over
    streamable HTTP at /, POST /round beside it, and a bearer check in front of
    both that answers 401 in plain text, as Go's auth middleware does."""

    def __init__(self) -> None:
        self.tokens = {TOKEN}
        self.calls: list[tuple[str, dict]] = []
        self.call_seconds = 0.0
        self.calls_running = 0
        self.most_calls_running = 0
        self.authorizations: list[str | None] = []
        self.round_status = 200
        self.round_body = b'{"end": false, "grounded": true}'
        server = Server(
            "cinematch-tools",
            on_list_tools=self._list_tools,
            on_call_tool=self._call_tool,
        )
        self._mcp = StreamableHTTPSessionManager(app=server, stateless=True)

    @asynccontextmanager
    async def running(self) -> AsyncIterator["FakeToolServer"]:
        async with self._mcp.run():
            yield self

    def executor(
        self, token: str = TOKEN, url: str = URL, **options
    ) -> McpToolExecutor:
        options.setdefault("mcp_transport", httpx2.ASGITransport(app=self))
        options.setdefault("round_transport", httpx.ASGITransport(app=self))
        return McpToolExecutor(url, token, **options)

    async def __call__(self, scope, receive, send) -> None:
        authorization = Headers(scope=scope).get("authorization")
        self.authorizations.append(authorization)
        if authorization not in {f"Bearer {token}" for token in self.tokens}:
            refusal = PlainTextResponse(
                "unknown run token",
                status_code=401,
                headers={"WWW-Authenticate": 'Bearer error="invalid_token"'},
            )
            await refusal(scope, receive, send)
        elif scope["path"] == "/round" and scope["method"] == "POST":
            reply = Response(
                self.round_body, self.round_status, media_type="application/json"
            )
            await reply(scope, receive, send)
        else:
            await self._mcp.handle_request(scope, receive, send)

    async def _list_tools(self, ctx, params) -> types.ListToolsResult:
        return types.ListToolsResult(
            tools=[
                types.Tool(
                    name="search_catalog",
                    description="Search the catalog by mood, plot, theme, or title.",
                    input_schema=SEARCH_SCHEMA,
                ),
                types.Tool(
                    name="present_picks",
                    description="Show the person the titles you chose.",
                    input_schema=PICKS_SCHEMA,
                ),
            ]
        )

    async def _call_tool(self, ctx, params) -> types.CallToolResult:
        arguments = params.arguments or {}
        self.calls.append((params.name, arguments))
        self.calls_running += 1
        self.most_calls_running = max(self.most_calls_running, self.calls_running)
        await asyncio.sleep(self.call_seconds)
        self.calls_running -= 1
        if params.name == "present_picks":
            text, refused = '{"error":"none of those refs came from a search"}', True
        else:
            text, refused = json.dumps({"echo": arguments}), False
        return types.CallToolResult(
            content=[types.TextContent(type="text", text=text)], is_error=refused
        )


@asynccontextmanager
async def open_server() -> AsyncIterator[FakeToolServer]:
    async with FakeToolServer().running() as server:
        yield server


def closed_port_url() -> str:
    with socket.socket() as probe:
        probe.bind(("127.0.0.1", 0))
        port = probe.getsockname()[1]
    return f"http://127.0.0.1:{port}/"


class Unplugged(httpx2.AsyncBaseTransport):
    """Passes MCP requests to the server until unplugged, then refuses the
    connection, as when the Go API stops mid-run."""

    def __init__(self, inner: httpx2.AsyncBaseTransport) -> None:
        self.inner = inner
        self.unplugged = False

    async def handle_async_request(self, request: httpx2.Request) -> httpx2.Response:
        if self.unplugged:
            raise httpx2.ConnectError("connection refused", request=request)
        return await self.inner.handle_async_request(request)


async def test_lists_tools_in_openai_format_with_schemas_unchanged() -> None:
    async with open_server() as server, server.executor() as tools:
        listed = await tools.list_tools()

    assert listed == [
        {
            "type": "function",
            "function": {
                "name": "search_catalog",
                "description": "Search the catalog by mood, plot, theme, or title.",
                "parameters": SEARCH_SCHEMA,
            },
        },
        {
            "type": "function",
            "function": {
                "name": "present_picks",
                "description": "Show the person the titles you chose.",
                "parameters": PICKS_SCHEMA,
            },
        },
    ]


async def test_call_returns_the_text_block_and_is_error() -> None:
    async with open_server() as server, server.executor() as tools:
        await tools.list_tools()
        found = await tools.call("search_catalog", '{"query": "korean revenge"}')
        refused = await tools.call("present_picks", '{"refs": ["t9"]}')

    assert found == ToolResult('{"echo": {"query": "korean revenge"}}', False)
    assert refused == ToolResult(
        '{"error":"none of those refs came from a search"}', True
    )


async def test_call_passes_arguments_unvalidated() -> None:
    # A quoted number and comma-separated genres break the schema, but Go
    # parses them leniently, so they must reach it as the model wrote them.
    lenient = {"query": "heist", "limit": "3", "genres": "crime,thriller", "x": 1}
    async with open_server() as server, server.executor() as tools:
        await tools.call("search_catalog", json.dumps(lenient))

    assert server.calls == [("search_catalog", lenient)]


@pytest.mark.parametrize("arguments", ["", "   ", "\n\t "])
async def test_empty_arguments_are_an_empty_object(arguments: str) -> None:
    async with open_server() as server, server.executor() as tools:
        result = await tools.call("search_catalog", arguments)

    assert server.calls == [("search_catalog", {})]
    assert result.is_error is False


@pytest.mark.parametrize(
    "arguments",
    [
        '{"query": ',
        "query=heist",
        "[1, 2]",
        '"heist"',
        "null",
        "3",
        pytest.param("[" * 100_000, id="nested-past-the-recursion-limit"),
    ],
)
async def test_arguments_that_are_not_a_json_object_never_reach_go(
    arguments: str,
) -> None:
    async with open_server() as server, server.executor() as tools:
        result = await tools.call("search_catalog", arguments)

    assert result == ToolResult(INVALID_ARGUMENTS, True)
    assert result.text == '{"error":"arguments were not valid JSON"}'
    assert server.calls == []


async def test_calls_arrive_in_order_with_the_token_on_every_request() -> None:
    async with open_server() as server, server.executor() as tools:
        await tools.list_tools()
        await tools.call("search_catalog", '{"query": "first"}')
        await tools.call("present_picks", '{"refs": ["t1"]}')
        await tools.call("search_catalog", '{"query": "third"}')
        await tools.check_round()

    assert server.calls == [
        ("search_catalog", {"query": "first"}),
        ("present_picks", {"refs": ["t1"]}),
        ("search_catalog", {"query": "third"}),
    ]
    assert server.authorizations
    assert set(server.authorizations) == {f"Bearer {TOKEN}"}


async def test_calls_made_together_run_one_at_a_time_in_order() -> None:
    # LangGraph's ToolNode runs a turn's tool calls concurrently, but Go
    # numbers calls in arrival order.
    queries = [f"query {n}" for n in range(6)]
    async with open_server() as server, server.executor() as tools:
        await tools.list_tools()
        server.call_seconds = 0.01
        results = await asyncio.gather(
            *(tools.call("search_catalog", json.dumps({"query": q})) for q in queries)
        )

    assert server.calls == [("search_catalog", {"query": q}) for q in queries]
    assert server.most_calls_running == 1
    assert [json.loads(r.text) for r in results] == [
        {"echo": {"query": q}} for q in queries
    ]


async def test_round_reply_200() -> None:
    async with open_server() as server, server.executor() as tools:
        assert await tools.check_round() == RoundReply(end=False, grounded=True)
        server.round_body = b'{"end": true, "grounded": false}'
        assert await tools.check_round() == RoundReply(end=True, grounded=False)


async def test_round_posts_an_empty_object_to_url_round() -> None:
    seen: list[httpx.Request] = []

    async def record(request: httpx.Request) -> httpx.Response:
        seen.append(request)
        return httpx.Response(200, json={"end": False, "grounded": False})

    async with open_server() as server:
        async with server.executor(
            round_transport=httpx.MockTransport(record)
        ) as tools:
            await tools.check_round()

    assert len(seen) == 1
    assert seen[0].method == "POST"
    assert str(seen[0].url) == URL + "round"
    assert seen[0].headers["authorization"] == f"Bearer {TOKEN}"
    assert json.loads(seen[0].content) == {}


async def test_round_401_raises() -> None:
    async with open_server() as server, server.executor() as tools:
        server.round_status = 401
        with pytest.raises(ToolsUnauthorized):
            await tools.check_round()


@pytest.mark.parametrize(
    ("status", "body"),
    [
        (500, b'{"end": true, "grounded": true}'),
        (404, b"404 page not found"),
        (200, b"<html>"),
        (200, b"[true, true]"),
        (200, b'{"end": true}'),
        (200, b'{"end": "true", "grounded": true}'),
    ],
)
async def test_round_failure_returns_none(status: int, body: bytes) -> None:
    async with open_server() as server, server.executor() as tools:
        server.round_status, server.round_body = status, body
        assert await tools.check_round() is None


async def test_round_returns_none_when_go_is_unreachable() -> None:
    async with open_server() as server:
        # MCP goes to the server in process; the round check goes to the
        # network, where nothing listens on this port.
        async with server.executor(
            url=closed_port_url(), round_transport=None
        ) as tools:
            assert await tools.check_round() is None


async def test_open_fails_with_the_cause_when_go_is_unreachable() -> None:
    tools = McpToolExecutor(closed_port_url(), TOKEN, timeout=5)
    with pytest.raises(httpx2.ConnectError):
        async with tools:
            pass
    assert asyncio.current_task().cancelling() == 0


async def test_calls_fail_without_cancelling_the_caller_when_go_goes_away() -> None:
    async with open_server() as server:
        plug = Unplugged(httpx2.ASGITransport(app=server))
        async with server.executor(mcp_transport=plug) as tools:
            await tools.list_tools()
            plug.unplugged = True
            with pytest.raises((MCPError, httpx2.ConnectError)):
                await tools.call("search_catalog", '{"query": "heist"}')
            with pytest.raises((MCPError, httpx2.ConnectError)):
                await tools.list_tools()
            assert asyncio.current_task().cancelling() == 0
            # The round check is plain HTTP and still reaches the server.
            assert await tools.check_round() == RoundReply(end=False, grounded=True)
    assert server.calls == []


async def test_wrong_token_raises_when_opening() -> None:
    async with open_server() as server:
        with pytest.raises(ToolsUnauthorized):
            async with server.executor(token="w" * 43):
                pass


@pytest.mark.parametrize("operation", ["list", "call", "round"])
async def test_expired_token_raises_on_every_operation(operation: str) -> None:
    # Go revokes the token when the run ends. Opening the session already
    # makes a request, so the token is revoked after it, as Go does.
    async with open_server() as server, server.executor() as tools:
        server.tokens.clear()
        with pytest.raises(ToolsUnauthorized):
            if operation == "list":
                await tools.list_tools()
            elif operation == "call":
                await tools.call("search_catalog", '{"query": "heist"}')
            else:
                await tools.check_round()
    assert server.calls == []


async def test_a_500_from_mcp_is_not_unauthorized() -> None:
    async def broken(request: httpx2.Request) -> httpx2.Response:
        return httpx2.Response(500, text="internal error")

    tools = McpToolExecutor(URL, TOKEN, mcp_transport=httpx2.MockTransport(broken))
    with pytest.raises(MCPError):
        async with tools:
            pass


async def test_token_stays_out_of_repr_and_logs(
    caplog: pytest.LogCaptureFixture,
) -> None:
    caplog.set_level(logging.DEBUG)
    async with open_server() as server, server.executor() as tools:
        await tools.list_tools()
        await tools.call("search_catalog", '{"query": "secret-plot-words"}')
        await tools.check_round()
        assert TOKEN not in repr(tools)

    client_side = [
        record.getMessage()
        for record in caplog.records
        if record.name.startswith(("mcp.client", "httpx", "cinematch_engine"))
    ]
    assert not any(TOKEN in message for message in client_side)
    assert not any("secret-plot-words" in message for message in client_side)
    assert not any("echo" in message for message in client_side)
