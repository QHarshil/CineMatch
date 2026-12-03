import json

import pytest
from pydantic import ValidationError

from cinematch_engine.contracts import (
    ENDED,
    ERROR,
    GAVE_UP,
    PICKS,
    TEXT,
    ModelError,
    RunReply,
    RunRequest,
    Usage,
)

# The request example in README.md, as backend/assistant/remote.go sends it.
REQUEST_BODY = {
    "messages": [
        {"role": "system", "content": "<dated instructions, PromptVersion>"},
        {"role": "user", "content": "a korean revenge thriller"},
    ],
    "nudges": {
        "finish": "Call present_picks now with the refs of the titles you chose.",
        "search": "Use search_catalog or find_similar to find titles first.",
    },
    "limits": {
        "max_model_calls": 5,
        "max_tool_calls_per_turn": 4,
        "max_tool_calls_per_run": 8,
        "max_run_tokens": 24000,
        "max_ungrounded_reply": 280,
    },
    "model": {"temperature": 0.3, "max_tokens": 800},
    "tools": {"url": "http://127.0.0.1:8091/", "token": "t" * 43},
    "deadline_ms": 60000,
}


def test_run_request_parses_the_contract_example():
    request = RunRequest.model_validate_json(json.dumps(REQUEST_BODY))
    assert [m.role for m in request.messages] == ["system", "user"]
    assert request.messages[1].content == "a korean revenge thriller"
    assert request.limits.max_tool_calls_per_turn == 4
    assert request.limits.max_ungrounded_reply == 280
    assert request.model.temperature == 0.3
    assert request.model.max_tokens == 800
    assert request.tools.url == "http://127.0.0.1:8091/"
    assert request.deadline_ms == 60000


def test_run_request_repr_hides_token_and_prompts():
    request = RunRequest.model_validate(REQUEST_BODY)
    text = repr(request)
    assert "t" * 43 not in text
    assert "korean revenge" not in text
    assert "dated instructions" not in text


def test_run_request_requires_every_section():
    body = {key: value for key, value in REQUEST_BODY.items() if key != "limits"}
    with pytest.raises(ValidationError):
        RunRequest.model_validate(body)


def test_run_reply_serializes_the_contract_example():
    reply = RunReply(
        kind=PICKS,
        usage=Usage(input_tokens=900, output_tokens=60),
        model_calls=2,
        model_ms=1500,
    )
    assert json.loads(reply.model_dump_json()) == {
        "kind": "picks",
        "text": "",
        "usage": {"input_tokens": 900, "output_tokens": 60},
        "model_calls": 2,
        "model_ms": 1500,
        "error_code": "",
    }


def test_run_reply_defaults_to_zero_usage():
    assert RunReply(kind=GAVE_UP).usage == Usage(0, 0)


def test_kind_constants():
    assert (PICKS, TEXT, GAVE_UP, ERROR, ENDED) == (
        "picks",
        "text",
        "gave_up",
        "error",
        "ended",
    )
    for kind in (PICKS, TEXT, GAVE_UP, ERROR, ENDED):
        assert RunReply(kind=kind).kind == kind


def test_run_reply_rejects_unknown_kind():
    with pytest.raises(ValidationError):
        RunReply(kind="done")


def test_model_error_keeps_code():
    error = ModelError("rate_limited")
    assert error.code == "rate_limited"
    assert str(error) == "rate_limited"
