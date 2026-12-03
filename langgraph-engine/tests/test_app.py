"""POST /run over the ASGI transport, with scripted fakes of the model and the
Go tool server, and the entry point's settings and server."""

import asyncio
import json
import logging
from pathlib import Path

import httpx
import pytest
from opentelemetry import trace
from opentelemetry.sdk.trace import TracerProvider
from opentelemetry.sdk.trace.export import SimpleSpanProcessor
from opentelemetry.sdk.trace.export.in_memory_span_exporter import (
    InMemorySpanExporter,
)
from opentelemetry.trace import SpanKind

from cinematch_engine import app as engine_app
from cinematch_engine.__main__ import (
    ENV_KEYS,
    build_server,
    engine_environ,
    listen_address,
    main,
)
from cinematch_engine.app import MAX_BODY_BYTES, create_app
from cinematch_engine.config import EngineConfig
from cinematch_engine.contracts import (
    Completion,
    RoundReply,
    RunReply,
    RunRequest,
    ToolResult,
    ToolsUnauthorized,
    Usage,
)

EXPORTER = InMemorySpanExporter()


def _install_exporter() -> None:
    # With no conftest, another test module may set the global provider
    # first, so add the exporter to whichever SDK provider is in place.
    provider = trace.get_tracer_provider()
    if not isinstance(provider, TracerProvider):
        provider = TracerProvider()
        trace.set_tracer_provider(provider)
    provider.add_span_processor(SimpleSpanProcessor(EXPORTER))


_install_exporter()


@pytest.fixture(autouse=True)
def clear_spans():
    EXPORTER.clear()


API_KEY = "sk-engine-key-4471"
CONFIG = EngineConfig(
    llm_base_url="http://127.0.0.1:11434/v1", llm_model="qwen3:8b", llm_api_key=API_KEY
)
PROMPT = "a korean revenge thriller my sister would like"
TOKEN = "run-token-" + "q" * 33
FINISH = "Call present_picks now with the refs of the titles you chose."
SEARCH = "Use search_catalog or find_similar to find titles in the catalog."
ARGUMENTS = '{"query":"sister-revenge-words"}'
SEARCH_TEXT = '{"titles":[{"ref":"t1","title":"Lady Vengeance"}]}'
PICKS_ARGUMENTS = '{"refs":["t1"]}'
PRESENTED = ToolResult('{"status":"presented"}', False)

DEFINITIONS = [
    {
        "type": "function",
        "function": {
            "name": name,
            "description": f"{name} as Go describes it",
            "parameters": {"type": "object", "properties": {}},
        },
    }
    for name in ("search_catalog", "present_picks")
]

TRACE_ID = "0af7651916cd43dd8448eb211c80319c"
PARENT_SPAN_ID = "b7ad6b7169203331"


def run_body(**overrides) -> dict:
    body = {
        "messages": [
            {"role": "system", "content": "dated instructions, PromptVersion"},
            {"role": "user", "content": PROMPT},
        ],
        "nudges": {"finish": FINISH, "search": SEARCH},
        "limits": {
            "max_model_calls": 5,
            "max_tool_calls_per_turn": 4,
            "max_tool_calls_per_run": 8,
            "max_run_tokens": 24000,
            "max_ungrounded_reply": 280,
        },
        "model": {"temperature": 0.3, "max_tokens": 800},
        "tools": {"url": "http://127.0.0.1:8091/", "token": TOKEN},
        "deadline_ms": 60000,
    }
    body.update(overrides)
    return body


def tool_call(call_id: str, name: str, arguments: str) -> dict:
    return {
        "id": call_id,
        "type": "function",
        "function": {"name": name, "arguments": arguments},
    }


def tools_turn(*calls: dict) -> Completion:
    return Completion(
        message={"role": "assistant", "content": "", "tool_calls": list(calls)},
        text="",
        tool_calls=list(calls),
        finish_reason="tool_calls",
        usage=Usage(100, 10),
    )


def text_turn(text: str) -> Completion:
    return Completion(
        message={"role": "assistant", "content": text},
        text=text,
        tool_calls=[],
        finish_reason="stop",
        usage=Usage(120, 20),
    )


class ScriptedModel:
    """Answers each call with the next Completion and keeps what it was
    sent."""

    def __init__(self, *turns: Completion) -> None:
        self.turns = list(turns)
        self.calls: list[tuple[list[dict], float, int]] = []

    async def complete(self, messages, tools, temperature, max_tokens):
        self.calls.append((list(messages), temperature, max_tokens))
        return self.turns.pop(0)


class FakeTools:
    """The Go tool server session for one run. Opening it waits open_delay
    seconds, then raises open_error if one is set."""

    def __init__(self, url, token, *, results, open_error, open_delay):
        self.url = url
        self.token = token
        self.results = results
        self.open_error = open_error
        self.open_delay = open_delay
        self.opened = False
        self.open_cancelled = False
        self.closed = False
        self.calls: list[tuple[str, str]] = []

    async def __aenter__(self):
        try:
            await asyncio.sleep(self.open_delay)
        except asyncio.CancelledError:
            self.open_cancelled = True
            raise
        if self.open_error is not None:
            raise self.open_error
        self.opened = True
        return self

    async def __aexit__(self, *exc_info):
        self.closed = True

    async def list_tools(self):
        return DEFINITIONS

    async def call(self, name, arguments):
        self.calls.append((name, arguments))
        outcome = self.results[name]
        if isinstance(outcome, Exception):
            raise outcome
        return outcome

    async def check_round(self):
        return RoundReply(end=False, grounded=True)


class ToolsFactory:
    """Stands in for McpToolExecutor and keeps every session it opened."""

    def __init__(self, results=None, open_error=None, open_delay=0.0):
        self.results = results or {}
        self.open_error = open_error
        self.open_delay = open_delay
        self.sessions: list[FakeTools] = []

    def __call__(self, url, token):
        session = FakeTools(
            url,
            token,
            results=self.results,
            open_error=self.open_error,
            open_delay=self.open_delay,
        )
        self.sessions.append(session)
        return session


def picks_run() -> tuple[ScriptedModel, ToolsFactory]:
    model = ScriptedModel(
        tools_turn(tool_call("c1", "search_catalog", ARGUMENTS)),
        tools_turn(tool_call("c2", "present_picks", PICKS_ARGUMENTS)),
    )
    factory = ToolsFactory(
        results={
            "search_catalog": ToolResult(SEARCH_TEXT, False),
            "present_picks": PRESENTED,
        }
    )
    return model, factory


async def post_run(
    app, body: dict | bytes, headers: dict[str, str] | None = None
) -> httpx.Response:
    content = body if isinstance(body, bytes) else json.dumps(body).encode()
    transport = httpx.ASGITransport(app=app)
    async with httpx.AsyncClient(
        transport=transport, base_url="http://127.0.0.1:8090"
    ) as client:
        return await client.post(
            "/run",
            content=content,
            headers={"Content-Type": "application/json", **(headers or {})},
        )


async def test_full_run_replies_picks():
    model, factory = picks_run()
    app = create_app(CONFIG, model=model, tools_factory=factory)

    response = await post_run(app, run_body())

    assert response.status_code == 200
    assert response.headers["content-type"] == "application/json"
    reply = response.json()
    assert isinstance(reply.pop("model_ms"), int)
    assert reply == {
        "kind": "picks",
        "text": "",
        "usage": {"input_tokens": 200, "output_tokens": 20},
        "model_calls": 2,
        "error_code": "",
    }
    (session,) = factory.sessions
    assert (session.url, session.token) == ("http://127.0.0.1:8091/", TOKEN)
    assert session.calls == [
        ("search_catalog", ARGUMENTS),
        ("present_picks", PICKS_ARGUMENTS),
    ]
    assert session.closed
    sent, temperature, max_tokens = model.calls[0]
    assert sent == run_body()["messages"]
    assert (temperature, max_tokens) == (0.3, 800)


async def test_other_methods_and_paths_are_not_served():
    app = create_app(CONFIG, model=ScriptedModel(), tools_factory=ToolsFactory())
    transport = httpx.ASGITransport(app=app)
    async with httpx.AsyncClient(
        transport=transport, base_url="http://127.0.0.1:8090"
    ) as client:
        assert (await client.get("/run")).status_code == 405
        assert (await client.post("/", json=run_body())).status_code == 404


async def test_body_over_256_kb_is_413():
    factory = ToolsFactory()
    app = create_app(CONFIG, model=ScriptedModel(), tools_factory=factory)
    body = json.dumps(run_body()).encode()
    padded = body + b" " * (MAX_BODY_BYTES + 1 - len(body))

    response = await post_run(app, padded)

    assert response.status_code == 413
    assert factory.sessions == []


async def test_chunked_body_over_256_kb_is_413():
    factory = ToolsFactory()
    app = create_app(CONFIG, model=ScriptedModel(), tools_factory=factory)
    body = json.dumps(run_body()).encode()
    padded = body + b" " * (MAX_BODY_BYTES + 1 - len(body))

    async def chunks():
        for start in range(0, len(padded), 1000):
            yield padded[start : start + 1000]

    transport = httpx.ASGITransport(app=app)
    async with httpx.AsyncClient(
        transport=transport, base_url="http://127.0.0.1:8090"
    ) as client:
        response = await client.post("/run", content=chunks())

    assert "content-length" not in response.request.headers
    assert response.status_code == 413
    assert factory.sessions == []


async def test_body_of_exactly_256_kb_is_read():
    model, factory = picks_run()
    app = create_app(CONFIG, model=model, tools_factory=factory)
    body = json.dumps(run_body()).encode()
    padded = body + b" " * (MAX_BODY_BYTES - len(body))

    response = await post_run(app, padded)

    assert response.status_code == 200
    assert response.json()["kind"] == "picks"


@pytest.mark.parametrize(
    "body",
    [
        pytest.param(b"", id="empty"),
        pytest.param(f'{{"messages": [{{"content": "{PROMPT}"'.encode(), id="cut"),
        pytest.param(f"[{PROMPT!r}]".encode(), id="not json"),
        pytest.param(b"\xff\xfe" + PROMPT.encode(), id="not utf-8"),
        pytest.param(json.dumps([run_body()]).encode(), id="array"),
        pytest.param(
            json.dumps({k: v for k, v in run_body().items() if k != "tools"}).encode(),
            id="missing tools",
        ),
        pytest.param(
            json.dumps(run_body(messages=[{"role": "user", "content": 7}])).encode(),
            id="content not a string",
        ),
        pytest.param(
            json.dumps(run_body(deadline_ms=PROMPT)).encode(),
            id="deadline not a number",
        ),
        pytest.param(
            json.dumps(run_body(tools={"url": "http://127.0.0.1:8091/"})).encode(),
            id="missing token",
        ),
    ],
)
async def test_invalid_body_is_400_without_echo(body: bytes):
    factory = ToolsFactory()
    model = ScriptedModel()
    app = create_app(CONFIG, model=model, tools_factory=factory)

    response = await post_run(app, body)

    assert response.status_code == 400
    assert response.json() == {"error": "request body is not a valid run request"}
    assert factory.sessions == [] and model.calls == []


@pytest.mark.parametrize(
    "url",
    [
        "http://10.0.0.5:8091/",
        "http://0.0.0.0:8091/",
        "https://cinematch.harshilc.com:443/",
        "http://127.0.0.1/",
        "ftp://127.0.0.1:8091/",
        "http://127.0.0.1.example.com:8091/",
    ],
)
async def test_non_loopback_tools_url_is_400(url: str):
    factory = ToolsFactory()
    app = create_app(CONFIG, model=ScriptedModel(), tools_factory=factory)

    response = await post_run(app, run_body(tools={"url": url, "token": TOKEN}))

    assert response.status_code == 400
    assert response.json() == {"error": "tools.url must be a loopback URL"}
    assert TOKEN not in response.text
    assert factory.sessions == []


@pytest.mark.parametrize("deadline_ms", [0, -1, 120001, 10**12])
async def test_deadline_out_of_range_is_400(deadline_ms: int):
    factory = ToolsFactory()
    app = create_app(CONFIG, model=ScriptedModel(), tools_factory=factory)

    response = await post_run(app, run_body(deadline_ms=deadline_ms))

    assert response.status_code == 400
    assert response.json() == {"error": "deadline_ms must be between 1 and 120000"}
    assert factory.sessions == []


async def test_deadline_of_120000_is_accepted():
    model, factory = picks_run()
    app = create_app(CONFIG, model=model, tools_factory=factory)

    response = await post_run(app, run_body(deadline_ms=120000))

    assert response.status_code == 200
    assert response.json()["kind"] == "picks"


async def test_traceparent_parents_the_run_span():
    model, factory = picks_run()
    app = create_app(CONFIG, model=model, tools_factory=factory)

    response = await post_run(
        app,
        run_body(),
        headers={
            "traceparent": f"00-{TRACE_ID}-{PARENT_SPAN_ID}-01",
            "tracestate": "cinematch=go",
        },
    )

    assert response.status_code == 200
    (span,) = EXPORTER.get_finished_spans()
    assert span.name == "invoke_agent cinematch-langgraph"
    assert span.kind is SpanKind.SERVER
    assert span.context.trace_id == int(TRACE_ID, 16)
    assert span.parent is not None and span.parent.is_remote
    assert span.parent.span_id == int(PARENT_SPAN_ID, 16)
    assert span.context.trace_state.get("cinematch") == "go"
    assert dict(span.attributes) == {
        "gen_ai.operation.name": "invoke_agent",
        "gen_ai.agent.name": "cinematch-langgraph",
        "gen_ai.request.model": "qwen3:8b",
        "cinematch.reply.kind": "picks",
        "gen_ai.usage.input_tokens": 200,
        "gen_ai.usage.output_tokens": 20,
    }


async def test_run_span_without_traceparent_is_a_root():
    model, factory = picks_run()
    app = create_app(CONFIG, model=model, tools_factory=factory)

    await post_run(app, run_body())

    (span,) = EXPORTER.get_finished_spans()
    assert span.parent is None


async def test_unauthorized_on_open_replies_tools_unauthorized():
    model = ScriptedModel()
    factory = ToolsFactory(open_error=ToolsUnauthorized("refused"))
    app = create_app(CONFIG, model=model, tools_factory=factory)

    response = await post_run(app, run_body())

    assert response.status_code == 200
    assert response.json() == {
        "kind": "error",
        "text": "",
        "usage": {"input_tokens": 0, "output_tokens": 0},
        "model_calls": 0,
        "model_ms": 0,
        "error_code": "tools_unauthorized",
    }
    assert model.calls == []
    (span,) = EXPORTER.get_finished_spans()
    assert span.attributes["cinematch.reply.kind"] == "error"
    assert span.attributes["error.type"] == "tools_unauthorized"


async def test_other_failure_on_open_replies_engine_error(caplog):
    caplog.set_level(logging.DEBUG)
    model = ScriptedModel()
    factory = ToolsFactory(open_error=ConnectionError(f"refused {TOKEN} {PROMPT}"))
    app = create_app(CONFIG, model=model, tools_factory=factory)

    response = await post_run(app, run_body())

    assert response.status_code == 200
    assert response.json()["kind"] == "error"
    assert response.json()["error_code"] == "engine_error"
    assert model.calls == []
    assert "ConnectionError" in caplog.text
    assert TOKEN not in caplog.text and PROMPT not in caplog.text


async def test_failing_tools_factory_replies_engine_error():
    def broken_factory(url, token):
        raise ValueError(token)

    app = create_app(CONFIG, model=ScriptedModel(), tools_factory=broken_factory)

    response = await post_run(app, run_body())

    assert response.status_code == 200
    assert response.json()["error_code"] == "engine_error"


async def test_deadline_expiring_while_opening_gives_up():
    model = ScriptedModel()
    factory = ToolsFactory(open_delay=30)
    app = create_app(CONFIG, model=model, tools_factory=factory)
    loop = asyncio.get_running_loop()
    started = loop.time()

    response = await post_run(app, run_body(deadline_ms=50))

    assert loop.time() - started < 5
    assert response.status_code == 200
    assert response.json()["kind"] == "gave_up"
    assert response.json()["model_calls"] == 0
    (session,) = factory.sessions
    assert session.open_cancelled and not session.opened
    assert model.calls == []
    (span,) = EXPORTER.get_finished_spans()
    assert [event.name for event in span.events] == ["cinematch.deadline"]
    assert span.attributes["cinematch.reply.kind"] == "gave_up"


async def test_run_engine_gets_the_time_left_after_opening(monkeypatch):
    received: list[RunRequest] = []

    async def recording_run_engine(request, model, tools):
        received.append(request)
        return RunReply(kind="text", text="Which decade?")

    monkeypatch.setattr(engine_app, "run_engine", recording_run_engine)
    factory = ToolsFactory(open_delay=0.3)
    app = create_app(CONFIG, model=ScriptedModel(), tools_factory=factory)

    response = await post_run(app, run_body(deadline_ms=2000))

    assert response.json()["kind"] == "text"
    (request,) = received
    assert 0 < request.deadline_ms <= 1700
    expected = RunRequest.model_validate(run_body())
    assert request.model_dump(exclude={"deadline_ms"}) == expected.model_dump(
        exclude={"deadline_ms"}
    )
    assert factory.sessions[0].closed


async def test_spans_and_logs_hold_no_text_token_arguments_or_results(caplog):
    caplog.set_level(logging.DEBUG)
    reply_text = "Lady Vengeance suits a revenge night with your sister."
    grounded_text = ScriptedModel(
        tools_turn(tool_call("c1", "search_catalog", ARGUMENTS)),
        text_turn(reply_text),
        text_turn(reply_text),
    )
    texts = ToolsFactory(results={"search_catalog": ToolResult(SEARCH_TEXT, False)})
    failing = ToolsFactory(
        results={"search_catalog": RuntimeError(f"{SEARCH_TEXT} {TOKEN} {PROMPT}")}
    )
    failing_model = ScriptedModel(
        tools_turn(tool_call("c1", "search_catalog", ARGUMENTS))
    )

    first = await post_run(
        create_app(CONFIG, model=grounded_text, tools_factory=texts), run_body()
    )
    second = await post_run(
        create_app(CONFIG, model=failing_model, tools_factory=failing), run_body()
    )

    assert first.json()["kind"] == "text"
    assert second.json()["error_code"] == "engine_error"
    spans = EXPORTER.get_finished_spans()
    assert len(spans) == 2
    recorded = "".join(span.to_json() for span in spans) + caplog.text
    for secret in (
        PROMPT,
        "sister",
        TOKEN,
        API_KEY,
        FINISH,
        SEARCH,
        "sister-revenge-words",
        "Lady Vengeance",
        "dated instructions",
    ):
        assert secret not in recorded


def test_env_file_gives_only_engine_keys_and_real_env_wins(tmp_path: Path):
    env_file = tmp_path / ".env"
    env_file.write_text(
        "# CineMatch settings\n"
        "SUPABASE_SECRET_KEY=sb-secret-from-file\n"
        "OPENAI_API_KEY=sk-openai-from-file\n"
        "export LLM_BASE_URL=http://localhost:11434/v1\n"
        'LLM_MODEL="qwen3:8b"\n'
        "LLM_API_KEY='sk-llm-from-file'\n"
        "LLM_REASONING_EFFORT=none # local models ignore it\n"
        "TRACE_EXPORTER=otlp\n"
        "ENGINE_ADDR=127.0.0.1:9000\n"
        "ENGINE_ADDR=127.0.0.1:8090\n"
        "# LLM_MODEL=commented-out\n"
        "not a setting\n",
        encoding="utf-8",
    )
    environ = {
        "TRACE_EXPORTER": "none",
        "OPENAI_API_KEY": "sk-openai-from-env",
        "PATH": "/usr/bin",
    }

    values = engine_environ(env_file, environ)

    assert values == {
        "LLM_BASE_URL": "http://localhost:11434/v1",
        "LLM_MODEL": "qwen3:8b",
        "LLM_API_KEY": "sk-llm-from-file",
        "LLM_REASONING_EFFORT": "none",
        "TRACE_EXPORTER": "none",
        "ENGINE_ADDR": "127.0.0.1:8090",
    }
    assert set(values) <= set(ENV_KEYS)
    config = EngineConfig.from_env(values)
    assert (config.llm_api_key, config.trace_exporter) == ("sk-llm-from-file", "none")


def test_without_env_file_only_engine_keys_are_read():
    environ = {
        "LLM_BASE_URL": "http://localhost:11434/v1",
        "LLM_MODEL": "qwen3:8b",
        "SUPABASE_SECRET_KEY": "sb-secret",
    }

    assert engine_environ(None, environ) == {
        "LLM_BASE_URL": "http://localhost:11434/v1",
        "LLM_MODEL": "qwen3:8b",
    }


@pytest.mark.parametrize(
    "addr, want",
    [
        ("127.0.0.1:8090", ("127.0.0.1", 8090)),
        ("[::1]:8090", ("::1", 8090)),
        ("localhost:8090", ("localhost", 8090)),
        ("localhost:", None),
        ("127.0.0.1:http", None),
        ("127.0.0.1:0", None),
        ("127.0.0.1:65536", None),
    ],
)
def test_listen_address_needs_a_numeric_port(addr: str, want):
    if want is None:
        with pytest.raises(ValueError):
            listen_address(addr)
    else:
        assert listen_address(addr) == want


def test_server_has_no_access_log_or_server_header():
    server = build_server(CONFIG)

    assert (server.config.host, server.config.port) == ("127.0.0.1", 8090)
    assert server.config.access_log is False
    assert server.config.server_header is False
    assert server.config.workers == 1


def test_main_refuses_a_non_loopback_addr(monkeypatch, tmp_path: Path, capsys):
    env_file = tmp_path / ".env"
    env_file.write_text(
        "LLM_BASE_URL=http://localhost:11434/v1\nLLM_MODEL=qwen3:8b\n"
        "ENGINE_ADDR=0.0.0.0:8090\n",
        encoding="utf-8",
    )
    for key in ENV_KEYS:
        monkeypatch.delenv(key, raising=False)

    with pytest.raises(SystemExit) as exited:
        main(["--env-file", str(env_file)])

    assert exited.value.code == 2
    assert "ENGINE_ADDR must be a loopback host:port" in capsys.readouterr().err
