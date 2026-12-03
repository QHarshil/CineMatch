import pytest

from cinematch_engine.config import (
    EngineConfig,
    is_loopback_host_port,
    is_loopback_url,
    split_host_port,
)

LLM_ENV = {"LLM_BASE_URL": "http://localhost:11434/v1", "LLM_MODEL": "qwen3:8b"}


@pytest.mark.parametrize(
    "host_port, want",
    [
        # The cases in TestIsLoopbackHostPort, backend/main_test.go.
        ("127.0.0.1:8091", True),
        ("[::1]:8091", True),
        ("localhost:8090", True),
        ("0.0.0.0:8091", False),
        (":8091", False),
        ("10.0.0.5:8091", False),
        ("cinematch.harshilc.com:443", False),
        ("127.0.0.1", False),
        # The rest of 127.0.0.0/8 is loopback too.
        ("127.0.0.2:8090", True),
        ("[::ffff:127.0.0.1]:8090", True),
        ("[127.0.0.1]:8090", True),
        # Go accepts an empty or non-numeric port.
        ("localhost:", True),
        ("127.0.0.1:http", True),
        ("LOCALHOST:8090", False),
        ("[::1]", False),
        ("::1", False),
        ("::1:8090", False),
        ("[fe80::1%lo0]:8090", False),
        ("127.0.0.01:8090", False),
        ("127.1:8090", False),
        ("127.0.0.1.example.com:8090", False),
        ("[::1]x:8090", False),
        ("[::1]:80:90", False),
        ("localhost]:8090", False),
        ("", False),
    ],
)
def test_is_loopback_host_port(host_port, want):
    assert is_loopback_host_port(host_port) is want


def test_split_host_port():
    assert split_host_port("127.0.0.1:8090") == ("127.0.0.1", "8090")
    assert split_host_port("[::1]:8090") == ("::1", "8090")
    with pytest.raises(ValueError, match="missing port"):
        split_host_port("localhost")


@pytest.mark.parametrize(
    "url, want",
    [
        ("http://127.0.0.1:8091/", True),
        ("http://[::1]:8091/", True),
        ("http://localhost:8090/run", True),
        ("https://127.0.0.1:4318", True),
        ("http://user:pass@127.0.0.1:8091/", True),
        # Go reads URL.Host, which has no port here.
        ("http://localhost/run", False),
        ("http://10.0.0.5:8091/", False),
        ("https://cinematch.harshilc.com:443/", False),
        ("http://127.0.0.1@evil.example:8091/", False),
        ("http://127.0.0.1.example.com:8091/", False),
        ("ftp://127.0.0.1:21/", False),
        ("127.0.0.1:8091", False),
        ("http://[::1:8091/", False),
        ("", False),
    ],
)
def test_is_loopback_url(url, want):
    assert is_loopback_url(url) is want


def test_from_env_defaults():
    cfg = EngineConfig.from_env(LLM_ENV)
    assert cfg == EngineConfig(
        llm_base_url="http://localhost:11434/v1",
        llm_model="qwen3:8b",
        addr="127.0.0.1:8090",
        llm_api_key="",
        llm_reasoning_effort="",
        trace_exporter="none",
        otlp_endpoint="http://127.0.0.1:4318",
    )


def test_from_env_reads_every_variable():
    cfg = EngineConfig.from_env(
        {
            "ENGINE_ADDR": "[::1]:9000",
            "LLM_BASE_URL": "https://api.example.com/v1",
            "LLM_MODEL": "gpt-oss-120b",
            "LLM_API_KEY": "sk-engine-test",
            "LLM_REASONING_EFFORT": "low",
            "TRACE_EXPORTER": "otlp",
            "OTEL_EXPORTER_OTLP_ENDPOINT": "http://127.0.0.1:14318",
        }
    )
    assert cfg.addr == "[::1]:9000"
    assert cfg.llm_base_url == "https://api.example.com/v1"
    assert cfg.llm_model == "gpt-oss-120b"
    assert cfg.llm_api_key == "sk-engine-test"
    assert cfg.llm_reasoning_effort == "low"
    assert cfg.trace_exporter == "otlp"
    assert cfg.otlp_endpoint == "http://127.0.0.1:14318"


def test_from_env_treats_empty_as_unset():
    env = LLM_ENV | {
        "ENGINE_ADDR": "",
        "TRACE_EXPORTER": "",
        "OTEL_EXPORTER_OTLP_ENDPOINT": "",
    }
    cfg = EngineConfig.from_env(env)
    assert cfg.addr == "127.0.0.1:8090"
    assert cfg.trace_exporter == "none"
    assert cfg.otlp_endpoint == "http://127.0.0.1:4318"


def test_from_env_reads_os_environ(monkeypatch):
    for name, value in LLM_ENV.items():
        monkeypatch.setenv(name, value)
    monkeypatch.setenv("ENGINE_ADDR", "localhost:8095")
    assert EngineConfig.from_env().addr == "localhost:8095"


def test_repr_hides_api_key():
    cfg = EngineConfig.from_env(LLM_ENV | {"LLM_API_KEY": "sk-engine-secret"})
    assert "sk-engine-secret" not in repr(cfg)
    assert "sk-engine-secret" not in str(cfg)
    assert "qwen3:8b" in repr(cfg)


@pytest.mark.parametrize("addr", ["0.0.0.0:8090", ":8090", "10.0.0.5:8090"])
def test_rejects_non_loopback_addr(addr):
    with pytest.raises(ValueError, match="ENGINE_ADDR"):
        EngineConfig.from_env(LLM_ENV | {"ENGINE_ADDR": addr})


@pytest.mark.parametrize("exporter", ["gcp", "OTLP", "stdout"])
def test_rejects_unknown_trace_exporter(exporter):
    with pytest.raises(ValueError, match="TRACE_EXPORTER"):
        EngineConfig.from_env(LLM_ENV | {"TRACE_EXPORTER": exporter})


@pytest.mark.parametrize("missing", ["LLM_BASE_URL", "LLM_MODEL"])
def test_requires_llm_settings(missing):
    env = {name: value for name, value in LLM_ENV.items() if name != missing}
    with pytest.raises(ValueError, match="LLM_BASE_URL and LLM_MODEL"):
        EngineConfig.from_env(env)
