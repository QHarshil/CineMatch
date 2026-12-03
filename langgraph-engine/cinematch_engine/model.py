"""The OpenAI-compatible chat model. Ports Client in backend/llm/client.go: the
same request body, the same reply handling and the same chat span, so both
engines call the provider the same way."""

import asyncio
import json
import re
from typing import Any
from urllib.parse import urlsplit

import httpx
from opentelemetry import trace
from opentelemetry.trace import Span, SpanKind, Status, StatusCode

from cinematch_engine.contracts import Completion, ModelError, Usage

DEFAULT_TIMEOUT = 30.0
"""Seconds for the whole call, as Go's http.Client.Timeout: connecting, any
redirects and reading the body."""

MAX_RESPONSE_BYTES = 4 << 20
"""Go reads at most this much of a reply, then decodes what it read."""

# Go's http.Client gives up on the 10th redirect, after 10 requests. httpx
# sends max_redirects + 1 requests before it gives up.
_MAX_REDIRECTS = 9

_tracer = trace.get_tracer("cinematch-engine")

# Reasoning some local models inline in their content.
_THINK_BLOCK = re.compile(r"<think>.*?</think>", re.DOTALL)

# The runes Go's strings.TrimSpace removes. str.strip() would also remove
# U+001C to U+001F.
_GO_SPACE = (
    "\t\n\v\f\r \x85\xa0\u1680"
    + "".join(chr(code) for code in range(0x2000, 0x200B))
    + "\u2028\u2029\u202f\u205f\u3000"
)

# Go's decoder turns an unpaired surrogate escape into U+FFFD. json.loads
# keeps the lone surrogate, which would then fail to encode on the next call.
_SURROGATE = re.compile("[\ud800-\udfff]")

_PORT = re.compile("[0-9]*")
_OPTIONAL_PORT = re.compile("(?::[0-9]*)?")
_INT64_MIN, _INT64_MAX = -(1 << 63), (1 << 63) - 1


def describe_provider(base_url: str) -> tuple[str, str, int]:
    """Name the provider for gen_ai.provider.name and split base_url into
    server.address and server.port. Ports describeProvider: a host outside the
    known list is named by itself, and a URL with no host is "unknown"."""
    parsed = _host_port(base_url)
    if parsed is None or not parsed[0]:
        return "unknown", "", 0
    host, port_text, scheme = parsed
    port = _atoi(port_text)
    if port is None:
        port = 80 if scheme == "http" else 443
    if host == "generativelanguage.googleapis.com":
        provider = "gcp.gemini"
    elif host == "api.openai.com":
        provider = "openai"
    elif host == "api.groq.com":
        provider = "groq"
    elif host == "openrouter.ai":
        provider = "openrouter"
    elif port == 11434:
        provider = "ollama"
    else:
        provider = host
    return provider, host, port


def _host_port(base_url: str) -> tuple[str, str, str] | None:
    """Return the host, port and scheme that Go's url.Parse, URL.Hostname and
    URL.Port give, or None where url.Parse fails. The host keeps its case, as
    in Go; urlsplit's hostname would lower it."""
    # url.Parse rejects control characters and finds no host after a leading
    # space. urlsplit drops both.
    if base_url.startswith(" ") or any(c < " " or c == "\x7f" for c in base_url):
        return None
    try:
        parts = urlsplit(base_url)
    except ValueError:
        return None
    # URL.Host has no userinfo.
    authority = parts.netloc.rpartition("@")[2]
    host, port = authority, ""
    if authority.startswith("["):
        close = authority.rfind("]")
        if close < 0 or not _OPTIONAL_PORT.fullmatch(authority[close + 1 :]):
            return None
        host, port = authority[1:close], authority[close + 2 :]
    elif ":" in authority:
        host, _, port = authority.rpartition(":")
        if not _PORT.fullmatch(port):
            return None
    return host, port, parts.scheme


def _atoi(digits: str) -> int | None:
    """strconv.Atoi on ASCII digits: None when empty or past int64."""
    significant = digits.lstrip("0")
    if not digits or len(significant) > 19:
        return None
    value = int(significant or "0")
    return value if value <= _INT64_MAX else None


class OpenAIChatModel:
    """A ChatModel for an OpenAI-compatible chat completions endpoint: Ollama
    locally, or a hosted provider. A call is never retried. transport replaces
    the network in tests."""

    def __init__(
        self,
        base_url: str,
        model: str,
        api_key: str = "",
        reasoning_effort: str = "",
        timeout: float = DEFAULT_TIMEOUT,
        transport: httpx.AsyncBaseTransport | None = None,
    ) -> None:
        base_url = base_url.rstrip("/")
        self._url = base_url + "/chat/completions"
        self._model = model
        self._reasoning_effort = reasoning_effort
        self._headers = {"Content-Type": "application/json"}
        if api_key:
            self._headers["Authorization"] = f"Bearer {api_key}"
        # Go's NewClient turns 0 into 30 seconds, and http.Client ignores a
        # negative timeout.
        if timeout == 0:
            timeout = DEFAULT_TIMEOUT
        self._timeout = timeout if timeout > 0 else None
        provider, host, port = describe_provider(base_url)
        self._attributes = {
            "gen_ai.operation.name": "chat",
            "gen_ai.provider.name": provider,
            "gen_ai.request.model": model,
            "server.address": host,
            "server.port": port,
        }
        self._client = httpx.AsyncClient(
            transport=transport,
            timeout=self._timeout,
            follow_redirects=True,
            max_redirects=_MAX_REDIRECTS,
        )

    async def aclose(self) -> None:
        """Close the pooled connections."""
        await self._client.aclose()

    async def complete(
        self,
        messages: list[dict],
        tools: list[dict],
        temperature: float,
        max_tokens: int,
    ) -> Completion:
        """Run one chat completion as one "chat {model}" client span. Message
        text, tool arguments and the key are never recorded. Raises ModelError
        on failure; cancellation propagates unchanged."""
        attributes: dict[str, Any] = {
            **self._attributes,
            "gen_ai.request.temperature": float(temperature),
        }
        # Go defaults max_tokens to 800, so it never sends or records 0.
        if max_tokens != 0:
            attributes["gen_ai.request.max_tokens"] = max_tokens
        with _tracer.start_as_current_span(
            f"chat {self._model}",
            kind=SpanKind.CLIENT,
            attributes=attributes,
            record_exception=False,
            set_status_on_exception=False,
        ) as span:
            try:
                completion = await self._complete(
                    messages, tools, temperature, max_tokens
                )
            except ModelError as err:
                _fail(span, _error_type(err.code))
                raise
            except asyncio.CancelledError:
                _fail(span, "canceled")
                raise
            except Exception:
                _fail(span, "_OTHER")
                raise
            span.set_attribute(
                "gen_ai.usage.input_tokens", completion.usage.input_tokens
            )
            span.set_attribute(
                "gen_ai.usage.output_tokens", completion.usage.output_tokens
            )
            if completion.finish_reason:
                span.set_attribute(
                    "gen_ai.response.finish_reasons", [completion.finish_reason]
                )
            return completion

    async def _complete(
        self,
        messages: list[dict],
        tools: list[dict],
        temperature: float,
        max_tokens: int,
    ) -> Completion:
        # The fields in chatRequest's order, with its omitempty rules.
        payload: dict[str, Any] = {"model": self._model, "messages": messages}
        if tools:
            payload["tools"] = tools
        payload["temperature"] = temperature
        if max_tokens != 0:
            payload["max_tokens"] = max_tokens
        if self._reasoning_effort:
            payload["reasoning_effort"] = self._reasoning_effort
        try:
            body = json.dumps(
                payload, ensure_ascii=False, separators=(",", ":"), allow_nan=False
            ).encode()
        except (TypeError, ValueError) as err:
            # Go's json.Marshal also fails on NaN and infinities.
            raise ModelError("request_failed") from err

        try:
            async with asyncio.timeout(self._timeout):
                status, raw = await self._post(body)
        except (TimeoutError, httpx.TimeoutException) as err:
            raise ModelError("timeout") from err
        except (httpx.HTTPError, httpx.InvalidURL) as err:
            raise ModelError("request_failed") from err

        if status == 429:
            raise ModelError("rate_limited")
        if status != 200:
            raise ModelError(f"http_{status}")
        return _decode(raw)

    async def _post(self, body: bytes) -> tuple[int, bytes]:
        """Send the request and read at most MAX_RESPONSE_BYTES of the reply,
        whatever its status, as Go does."""
        async with self._client.stream(
            "POST", self._url, content=body, headers=self._headers
        ) as response:
            raw = bytearray()
            async for chunk in response.aiter_bytes():
                raw += chunk
                if len(raw) >= MAX_RESPONSE_BYTES:
                    break
            return response.status_code, bytes(raw[:MAX_RESPONSE_BYTES])


def _error_type(code: str) -> str:
    """Ports errorType for a ModelError code."""
    if code == "rate_limited":
        return "429"
    if code.startswith("http_"):
        return code.removeprefix("http_")
    if code == "timeout":
        return "timeout"
    return "_OTHER"


def _fail(span: Span, error_type: str) -> None:
    span.set_attribute("error.type", error_type)
    span.set_status(Status(StatusCode.ERROR, error_type))


def _decode(raw: bytes) -> Completion:
    """Decode a 200 reply as Go's json.Unmarshal fills chatResponse: null
    gives the zero value, unknown fields are ignored, and a known field of the
    wrong type in any choice fails the whole body."""
    try:
        document = _object(
            _replace_surrogates(
                json.loads(
                    raw.decode("utf-8", "replace"), parse_constant=_reject_constant
                )
            )
        )
        choices = [_choice(choice) for choice in _array(document.get("choices"))]
        usage = _object(document.get("usage"))
        input_tokens = _int(usage.get("prompt_tokens"))
        output_tokens = _int(usage.get("completion_tokens"))
    except (ValueError, RecursionError) as err:
        raise ModelError("bad_response") from err
    if not choices:
        raise ModelError("bad_response")

    content, tool_calls, finish_reason = choices[0]
    text = _THINK_BLOCK.sub("", content).strip(_GO_SPACE)
    # The assistant message as Go's Message re-encodes it.
    message: dict[str, Any] = {"role": "assistant", "content": text}
    if tool_calls:
        message["tool_calls"] = tool_calls
    return Completion(
        message=message,
        text=text,
        tool_calls=tool_calls,
        finish_reason=finish_reason,
        usage=Usage(input_tokens=input_tokens, output_tokens=output_tokens),
    )


def _choice(value: object) -> tuple[str, list[dict], str]:
    choice = _object(value)
    message = _object(choice.get("message"))
    tool_calls = [_tool_call(call) for call in _array(message.get("tool_calls"))]
    return (
        _string(message.get("content")),
        tool_calls,
        _string(choice.get("finish_reason")),
    )


def _tool_call(value: object) -> dict:
    """A tool call as Go's ToolCall decodes and re-encodes it: other fields
    are dropped, and extra_content is kept as sent, null included, because
    Gemini rejects the next request without its thought_signature."""
    call = _object(value)
    function = _object(call.get("function"))
    normalised: dict[str, Any] = {
        "id": _string(call.get("id")),
        "type": _string(call.get("type")),
        "function": {
            "name": _string(function.get("name")),
            "arguments": _arguments(function.get("arguments")),
        },
    }
    if "extra_content" in call:
        normalised["extra_content"] = call["extra_content"]
    return normalised


def _arguments(value: object) -> str:
    """Ports FunctionCall.UnmarshalJSON: a JSON string is used as sent, null or
    a missing field is empty, and any other value becomes compact JSON text."""
    if value is None or isinstance(value, str):
        return _string(value)
    return json.dumps(value, ensure_ascii=False, separators=(",", ":"))


def _object(value: object) -> dict:
    if value is None:
        return {}
    if not isinstance(value, dict):
        raise ValueError("expected a JSON object")
    return value


def _array(value: object) -> list:
    if value is None:
        return []
    if not isinstance(value, list):
        raise ValueError("expected a JSON array")
    return value


def _string(value: object) -> str:
    if value is None:
        return ""
    if not isinstance(value, str):
        raise ValueError("expected a JSON string")
    return value


def _int(value: object) -> int:
    """A JSON integer that fits Go's int. Go rejects 1.0, 1e2 and booleans."""
    if value is None:
        return 0
    if type(value) is not int or not _INT64_MIN <= value <= _INT64_MAX:
        raise ValueError("expected a JSON integer")
    return value


def _reject_constant(name: str) -> None:
    # json.loads accepts NaN and Infinity; Go's decoder does not.
    raise ValueError(f"invalid JSON value {name}")


def _replace_surrogates(value: Any) -> Any:
    if isinstance(value, str):
        return _SURROGATE.sub("\ufffd", value)
    if isinstance(value, list):
        return [_replace_surrogates(item) for item in value]
    if isinstance(value, dict):
        return {
            _replace_surrogates(key): _replace_surrogates(item)
            for key, item in value.items()
        }
    return value
