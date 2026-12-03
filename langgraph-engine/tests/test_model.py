import asyncio
import json
import logging

import httpx
import pytest
from opentelemetry import trace
from opentelemetry.sdk.trace import TracerProvider
from opentelemetry.sdk.trace.export import SimpleSpanProcessor
from opentelemetry.sdk.trace.export.in_memory_span_exporter import (
    InMemorySpanExporter,
)
from opentelemetry.trace import SpanKind, StatusCode

from cinematch_engine.contracts import ModelError, Usage
from cinematch_engine.model import (
    MAX_RESPONSE_BYTES,
    OpenAIChatModel,
    describe_provider,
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


BASE_URL = "http://127.0.0.1:8000/v1//"
MESSAGES = [{"role": "user", "content": "hi"}]
TOOL = {
    "type": "function",
    "function": {
        "name": "search_catalog",
        "description": "Search the catalog.",
        "parameters": {"type": "object"},
    },
}
TEXT_REPLY = '{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}'
TOOL_CALL_REPLY = json.dumps(
    {
        "choices": [
            {
                "message": {
                    "content": "Which decade suits you?",
                    "tool_calls": [
                        {
                            "id": "call_1",
                            "type": "function",
                            "function": {
                                "name": "search_catalog",
                                "arguments": '{"query":"heist"}',
                            },
                        }
                    ],
                },
                "finish_reason": "tool_calls",
            }
        ],
        "usage": {"prompt_tokens": 120, "completion_tokens": 18},
    }
)


def reply(status: int = 200, body: str = TEXT_REPLY):
    def handler(request: httpx.Request) -> httpx.Response:
        return httpx.Response(status, content=body.encode())

    return handler


def fail_with(error: type[httpx.TransportError]):
    def handler(request: httpx.Request) -> httpx.Response:
        raise error("simulated", request=request)

    return handler


class Provider:
    """A fake chat completions server that keeps every request it gets."""

    def __init__(self, handler=None) -> None:
        self.handler = handler or reply()
        self.requests: list[httpx.Request] = []

    def __call__(self, request: httpx.Request):
        self.requests.append(request)
        return self.handler(request)

    def body(self, index: int = 0) -> dict:
        return json.loads(self.requests[index].content)

    def model(self, base_url: str = BASE_URL, **kwargs) -> OpenAIChatModel:
        return OpenAIChatModel(
            base_url, "test-model", transport=httpx.MockTransport(self), **kwargs
        )


async def complete_with(body: str):
    return await Provider(reply(body=body)).model().complete(MESSAGES, [], 0.3, 800)


async def test_request_omits_unset_optional_fields():
    provider = Provider()
    await provider.model().complete(MESSAGES, [], 0.0, 0)

    request = provider.requests[0]
    assert request.method == "POST"
    assert str(request.url) == "http://127.0.0.1:8000/v1/chat/completions"
    assert request.headers["content-type"] == "application/json"
    assert provider.body() == {
        "model": "test-model",
        "messages": MESSAGES,
        "temperature": 0.0,
    }


@pytest.mark.parametrize(
    ("model_kwargs", "tools", "max_tokens", "expected"),
    [
        pytest.param({}, [TOOL], 0, {"tools": [TOOL]}, id="tools"),
        pytest.param({}, [], 800, {"max_tokens": 800}, id="max_tokens"),
        pytest.param(
            {"reasoning_effort": "none"},
            [],
            0,
            {"reasoning_effort": "none"},
            id="reasoning_effort",
        ),
    ],
)
async def test_request_sends_each_optional_field_only_when_set(
    model_kwargs, tools, max_tokens, expected
):
    provider = Provider()
    await provider.model(**model_kwargs).complete(MESSAGES, tools, 0.3, max_tokens)
    assert provider.body() == {
        "model": "test-model",
        "messages": MESSAGES,
        "temperature": 0.3,
        **expected,
    }


async def test_request_fields_follow_go_order():
    provider = Provider()
    await provider.model(reasoning_effort="none").complete(MESSAGES, [TOOL], 0.3, 800)
    assert list(provider.body()) == [
        "model",
        "messages",
        "tools",
        "temperature",
        "max_tokens",
        "reasoning_effort",
    ]


@pytest.mark.parametrize(
    ("api_key", "expected"), [("sk-test", "Bearer sk-test"), ("", None)]
)
async def test_authorization_header_only_with_a_key(api_key, expected):
    provider = Provider()
    await provider.model(api_key=api_key).complete(MESSAGES, [], 0.3, 800)
    assert provider.requests[0].headers.get("authorization") == expected


OK_CHOICE = '{"choices":[{"message":{"content":"ok"}}]'

FAILURES = [
    pytest.param(
        reply(429, '{"error":{"message":"quota"}}'), "rate_limited", "429", id="429"
    ),
    pytest.param(
        reply(500, '{"error":{"message":"boom"}}'), "http_500", "500", id="500"
    ),
    pytest.param(
        reply(400, '[{"error":{"code":400,"message":"no thought_signature"}}]'),
        "http_400",
        "400",
        id="400",
    ),
    pytest.param(fail_with(httpx.ReadTimeout), "timeout", "timeout", id="timeout"),
    pytest.param(
        fail_with(httpx.ConnectError), "request_failed", "_OTHER", id="connect-error"
    ),
    pytest.param(
        reply(body='{"choices":'), "bad_response", "_OTHER", id="truncated-json"
    ),
    pytest.param(reply(body="<html>busy</html>"), "bad_response", "_OTHER", id="html"),
    pytest.param(
        reply(body='{"choices":[]}'), "bad_response", "_OTHER", id="no-choices"
    ),
    pytest.param(reply(body="{}"), "bad_response", "_OTHER", id="missing-choices"),
    pytest.param(reply(body="null"), "bad_response", "_OTHER", id="null-body"),
    pytest.param(reply(body="[]"), "bad_response", "_OTHER", id="array-body"),
    pytest.param(
        reply(body='{"choices":[{"message":{"content":5}}]}'),
        "bad_response",
        "_OTHER",
        id="content-not-a-string",
    ),
    pytest.param(
        reply(body='{"choices":[{"message":{"content":"ok"}},"x"]}'),
        "bad_response",
        "_OTHER",
        id="later-choice-invalid",
    ),
    pytest.param(
        reply(body='{"choices":[{"message":{"tool_calls":[{"function":"x"}]}}]}'),
        "bad_response",
        "_OTHER",
        id="function-not-an-object",
    ),
    pytest.param(
        reply(body=OK_CHOICE + ',"usage":{"prompt_tokens":1.5}}'),
        "bad_response",
        "_OTHER",
        id="fractional-tokens",
    ),
    pytest.param(
        reply(body=OK_CHOICE + ',"usage":{"prompt_tokens":true}}'),
        "bad_response",
        "_OTHER",
        id="boolean-tokens",
    ),
    pytest.param(
        reply(body=OK_CHOICE + ',"usage":{"prompt_tokens":9223372036854775808}}'),
        "bad_response",
        "_OTHER",
        id="tokens-past-int64",
    ),
    # Go's decoder rejects NaN anywhere, even in a field it ignores.
    pytest.param(
        reply(body=OK_CHOICE + ',"system_fingerprint":NaN}'),
        "bad_response",
        "_OTHER",
        id="nan",
    ),
]


@pytest.mark.parametrize(("handler", "code", "error_type"), FAILURES)
async def test_failure_raises_model_error_after_one_request(handler, code, error_type):
    provider = Provider(handler)
    with pytest.raises(ModelError) as caught:
        await provider.model().complete(MESSAGES, [], 0.3, 800)

    assert caught.value.code == code
    assert len(provider.requests) == 1
    [span] = EXPORTER.get_finished_spans()
    assert span.attributes["error.type"] == error_type
    assert span.status.status_code == StatusCode.ERROR
    assert span.status.description == error_type
    assert "gen_ai.usage.input_tokens" not in span.attributes
    assert not span.events


async def test_slow_reply_times_out_after_one_request():
    async def slow(request: httpx.Request) -> httpx.Response:
        await asyncio.sleep(5)
        return httpx.Response(200, content=TEXT_REPLY.encode())

    provider = Provider(slow)
    with pytest.raises(ModelError) as caught:
        await provider.model(timeout=0.05).complete(MESSAGES, [], 0.3, 800)

    assert caught.value.code == "timeout"
    assert len(provider.requests) == 1
    [span] = EXPORTER.get_finished_spans()
    assert span.attributes["error.type"] == "timeout"


async def test_cancellation_propagates_unchanged():
    started = asyncio.Event()

    async def hang(request: httpx.Request) -> httpx.Response:
        started.set()
        await asyncio.Event().wait()

    provider = Provider(hang)
    task = asyncio.create_task(provider.model().complete(MESSAGES, [], 0.3, 800))
    await started.wait()
    task.cancel()
    with pytest.raises(asyncio.CancelledError):
        await task

    [span] = EXPORTER.get_finished_spans()
    assert span.attributes["error.type"] == "canceled"
    assert span.status.status_code == StatusCode.ERROR


async def test_unencodable_request_fails_without_sending():
    provider = Provider()
    with pytest.raises(ModelError) as caught:
        await provider.model().complete(MESSAGES, [], float("nan"), 800)
    assert caught.value.code == "request_failed"
    assert provider.requests == []


async def test_reads_at_most_4_mb_of_the_reply():
    sent = 0
    padding = b" " * 65536

    async def stream():
        nonlocal sent
        for piece in [TEXT_REPLY.encode(), *[padding] * 96, b"trailing garbage"]:
            sent += len(piece)
            yield piece

    provider = Provider(lambda request: httpx.Response(200, content=stream()))
    completion = await provider.model().complete(MESSAGES, [], 0.3, 800)

    # Only the first 4 MB is decoded, so the garbage after 6 MB of padding is
    # never seen.
    assert completion.text == "ok"
    assert sent < MAX_RESPONSE_BYTES + 2 * len(padding)


async def test_follows_a_redirect_as_go_does():
    def handler(request: httpx.Request) -> httpx.Response:
        if request.url.path == "/v1/chat/completions":
            return httpx.Response(307, headers={"location": "/v2/chat/completions"})
        return httpx.Response(200, content=TEXT_REPLY.encode())

    provider = Provider(handler)
    completion = await provider.model().complete(MESSAGES, [], 0.3, 800)

    assert completion.text == "ok"
    assert [r.url.path for r in provider.requests] == [
        "/v1/chat/completions",
        "/v2/chat/completions",
    ]
    assert provider.requests[1].method == "POST"
    assert provider.requests[1].content == provider.requests[0].content


async def test_completion_from_a_tool_call_reply():
    completion = await complete_with(TOOL_CALL_REPLY)

    call = {
        "id": "call_1",
        "type": "function",
        "function": {"name": "search_catalog", "arguments": '{"query":"heist"}'},
    }
    assert completion.text == "Which decade suits you?"
    assert completion.tool_calls == [call]
    assert completion.message == {
        "role": "assistant",
        "content": "Which decade suits you?",
        "tool_calls": [call],
    }
    assert completion.finish_reason == "tool_calls"
    assert completion.usage == Usage(input_tokens=120, output_tokens=18)


async def test_text_reply_message_has_no_tool_calls():
    completion = await complete_with(
        '{"choices":[{"message":{"content":"ok","tool_calls":[]}}]}'
    )
    assert completion.message == {"role": "assistant", "content": "ok"}
    assert completion.tool_calls == []
    assert completion.finish_reason == ""
    assert completion.usage == Usage()


@pytest.mark.parametrize(
    ("content", "expected"),
    [
        ("<think>the user wants\nsomething</think>\nWhich decade?", "Which decade?"),
        ("<think>a</think>One <think>b</think>two", "One two"),
        ("<think>unclosed reasoning", "<think>unclosed reasoning"),
        # strings.TrimSpace trims Unicode spaces but not U+001F.
        ("\u3000\xa0Which decade?\u2028", "Which decade?"),
        ("\x1fWhich decade?\x1f", "\x1fWhich decade?\x1f"),
        # Go's decoder replaces an unpaired surrogate escape.
        ("a\ud800b", "a\ufffdb"),
        (None, ""),
    ],
)
async def test_content_is_cleaned(content, expected):
    completion = await complete_with(
        json.dumps({"choices": [{"message": {"content": content}}]})
    )
    assert completion.text == expected
    assert completion.message == {"role": "assistant", "content": expected}


async def test_nulls_decode_to_go_zero_values():
    completion = await complete_with(
        '{"choices":[{"message":{"content":null,"tool_calls":[null,'
        '{"id":null,"type":null,"function":null}]},"finish_reason":null}],'
        '"usage":null}'
    )
    zero = {"id": "", "type": "", "function": {"name": "", "arguments": ""}}
    assert completion.tool_calls == [zero, zero]
    assert completion.message == {
        "role": "assistant",
        "content": "",
        "tool_calls": [zero, zero],
    }
    assert completion.finish_reason == ""
    assert completion.usage == Usage()


@pytest.mark.parametrize(
    ("arguments", "expected"),
    [
        pytest.param(
            {"ref": "t3", "limit": [1, 2]}, '{"ref":"t3","limit":[1,2]}', id="object"
        ),
        pytest.param({"title": "Amélie"}, '{"title":"Amélie"}', id="non-ascii"),
        pytest.param('{"ref": "t3"}', '{"ref": "t3"}', id="string-as-sent"),
        pytest.param("not json", "not json", id="string-not-json"),
        pytest.param(5, "5", id="number"),
        pytest.param(None, "", id="null"),
        # Go's decoder replaces an unpaired surrogate escape, keys included.
        pytest.param({"a\ud800": "b\udc00"}, '{"a\ufffd":"b\ufffd"}', id="surrogate"),
    ],
)
async def test_arguments_are_always_a_string(arguments, expected):
    completion = await complete_with(
        json.dumps(
            {
                "choices": [
                    {
                        "message": {
                            "tool_calls": [
                                {
                                    "id": "c1",
                                    "type": "function",
                                    "function": {
                                        "name": "find_similar",
                                        "arguments": arguments,
                                    },
                                }
                            ]
                        }
                    }
                ]
            }
        )
    )
    function = {"name": "find_similar", "arguments": expected}
    assert completion.tool_calls[0]["function"] == function
    assert completion.message["tool_calls"][0]["function"] == function


async def test_missing_arguments_are_empty():
    completion = await complete_with(
        '{"choices":[{"message":{"tool_calls":[{"function":{"name":"find_similar"}}]}}]}'
    )
    assert completion.tool_calls[0]["function"] == {
        "name": "find_similar",
        "arguments": "",
    }


EXTRA = '{"google":{"thought_signature":"c2lnLTEyMw+/=","note":"é"}}'


async def test_extra_content_is_echoed_and_other_fields_dropped():
    first = await complete_with(
        '{"choices":[{"message":{"role":"assistant","content":null,"refusal":null,'
        '"tool_calls":[{"index":0,"id":"c1","type":"function","extra_content":'
        + EXTRA
        + ',"function":{"name":"search_catalog","arguments":"{}","strict":true}},'
        '{"id":"c2","type":"function","extra_content":null,'
        '"function":{"name":"find_similar","arguments":"{}"}}]},'
        '"finish_reason":"tool_calls"}]}'
    )
    calls = first.message["tool_calls"]
    assert calls == [
        {
            "id": "c1",
            "type": "function",
            "function": {"name": "search_catalog", "arguments": "{}"},
            "extra_content": json.loads(EXTRA),
        },
        {
            "id": "c2",
            "type": "function",
            "function": {"name": "find_similar", "arguments": "{}"},
            "extra_content": None,
        },
    ]
    assert [list(call) for call in calls] == [
        ["id", "type", "function", "extra_content"]
    ] * 2
    assert first.tool_calls == calls

    # The next request carries the assistant turn exactly as Go's Message
    # re-encodes it, with the extra_content bytes the provider sent.
    provider = Provider()
    history = [
        *MESSAGES,
        first.message,
        {"role": "tool", "tool_call_id": "c1", "content": "{}"},
    ]
    await provider.model().complete(history, [], 0.3, 800)
    go_encoding = (
        '{"role":"assistant","content":"","tool_calls":['
        '{"id":"c1","type":"function",'
        '"function":{"name":"search_catalog","arguments":"{}"},'
        '"extra_content":' + EXTRA + "},"
        '{"id":"c2","type":"function",'
        '"function":{"name":"find_similar","arguments":"{}"},'
        '"extra_content":null}]}'
    )
    assert go_encoding.encode() in provider.requests[0].content


@pytest.mark.parametrize(
    ("base_url", "expected"),
    [
        (
            "https://generativelanguage.googleapis.com/v1beta/openai",
            ("gcp.gemini", "generativelanguage.googleapis.com", 443),
        ),
        ("http://localhost:11434/v1", ("ollama", "localhost", 11434)),
        ("https://api.groq.com/openai/v1", ("groq", "api.groq.com", 443)),
        ("https://openrouter.ai/api/v1", ("openrouter", "openrouter.ai", 443)),
        ("https://api.openai.com/v1", ("openai", "api.openai.com", 443)),
        ("http://models.internal/v1", ("models.internal", "models.internal", 80)),
        ("not a url", ("unknown", "", 0)),
        # Go keeps the host's case.
        ("https://API.groq.com/openai/v1", ("API.groq.com", "API.groq.com", 443)),
        ("https://key@api.openai.com:8443/v1", ("openai", "api.openai.com", 8443)),
        ("http://[::1]:11434/v1", ("ollama", "::1", 11434)),
        ("http://models.internal:/v1", ("models.internal", "models.internal", 80)),
        # strconv.Atoi skips leading zeros and fails past int64, which then
        # gives the scheme's port.
        pytest.param(
            "http://models.internal:" + "0" * 30 + "8080/v1",
            ("models.internal", "models.internal", 8080),
            id="leading-zeros",
        ),
        pytest.param(
            "http://models.internal:" + "9" * 5000 + "/v1",
            ("models.internal", "models.internal", 80),
            id="port-past-int64",
        ),
        # url.Parse fails on these.
        ("http://models.internal:80a/v1", ("unknown", "", 0)),
        ("https://api.openai.com/v1\n", ("unknown", "", 0)),
        (" https://api.openai.com/v1", ("unknown", "", 0)),
        ("localhost:11434", ("unknown", "", 0)),
    ],
)
def test_describe_provider(base_url, expected):
    assert describe_provider(base_url) == expected


async def test_chat_span_attributes():
    await complete_with(TOOL_CALL_REPLY)

    [span] = EXPORTER.get_finished_spans()
    assert span.name == "chat test-model"
    assert span.kind == SpanKind.CLIENT
    assert span.instrumentation_scope.name == "cinematch-engine"
    assert span.status.status_code == StatusCode.UNSET
    assert dict(span.attributes) == {
        "gen_ai.operation.name": "chat",
        "gen_ai.provider.name": "127.0.0.1",
        "gen_ai.request.model": "test-model",
        "server.address": "127.0.0.1",
        "server.port": 8000,
        "gen_ai.request.temperature": 0.3,
        "gen_ai.request.max_tokens": 800,
        "gen_ai.usage.input_tokens": 120,
        "gen_ai.usage.output_tokens": 18,
        "gen_ai.response.finish_reasons": ("tool_calls",),
    }
    assert not span.events


async def test_chat_span_omits_unset_values():
    provider = Provider(reply(body='{"choices":[{"message":{"content":"ok"}}]}'))
    model = provider.model("https://generativelanguage.googleapis.com/v1beta/openai")
    await model.complete(MESSAGES, [], 0.3, 0)

    [span] = EXPORTER.get_finished_spans()
    assert dict(span.attributes) == {
        "gen_ai.operation.name": "chat",
        "gen_ai.provider.name": "gcp.gemini",
        "gen_ai.request.model": "test-model",
        "server.address": "generativelanguage.googleapis.com",
        "server.port": 443,
        "gen_ai.request.temperature": 0.3,
        "gen_ai.usage.input_tokens": 0,
        "gen_ai.usage.output_tokens": 0,
    }


async def test_spans_and_logs_hold_no_text_arguments_or_key(caplog):
    caplog.set_level(logging.DEBUG)
    key = "sk-secret-key-123"
    prompt = "a slow heist film my sister would like"
    provider = Provider(reply(body=TOOL_CALL_REPLY))
    model = provider.model(api_key=key)

    first = await model.complete(
        [{"role": "user", "content": prompt}], [TOOL], 0.3, 800
    )
    provider.handler = reply(
        500, '{"error":{"message":"quota for prompt \'secret heist plan\' exceeded"}}'
    )
    history = [
        {"role": "user", "content": prompt},
        first.message,
        {"role": "tool", "tool_call_id": "call_1", "content": '{"titles":["Heat"]}'},
    ]
    with pytest.raises(ModelError):
        await model.complete(history, [TOOL], 0.3, 800)

    spans = EXPORTER.get_finished_spans()
    assert len(spans) == 2
    recorded = "".join(span.to_json() for span in spans) + caplog.text
    for secret in (prompt, "heist", "Which decade", "Heat", key, "secret-key"):
        assert secret not in recorded
