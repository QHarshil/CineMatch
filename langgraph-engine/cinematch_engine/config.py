"""Engine settings, read from the environment."""

import ipaddress
import os
from collections.abc import Mapping
from dataclasses import dataclass, field
from urllib.parse import urlsplit

DEFAULT_ADDR = "127.0.0.1:8090"
DEFAULT_OTLP_ENDPOINT = "http://127.0.0.1:4318"
TRACE_EXPORTERS = ("none", "otlp")


def split_host_port(value: str) -> tuple[str, str]:
    """Split "host:port" or "[host]:port" into host and port. Ports Go's
    net.SplitHostPort, including its acceptance of an empty or non-numeric
    port. Raises ValueError where Go returns an error."""
    colon = value.rfind(":")
    if colon < 0:
        raise ValueError(f"missing port in address {value!r}")
    start, end = 0, 0
    if value.startswith("["):
        close = value.find("]")
        if close < 0:
            raise ValueError(f"missing ']' in address {value!r}")
        if close + 1 == len(value):
            raise ValueError(f"missing port in address {value!r}")
        if close + 1 != colon:
            if value[close + 1] == ":":
                raise ValueError(f"too many colons in address {value!r}")
            raise ValueError(f"missing port in address {value!r}")
        host = value[1:close]
        start, end = 1, close + 1
    else:
        host = value[:colon]
        if ":" in host:
            raise ValueError(f"too many colons in address {value!r}")
    if "[" in value[start:]:
        raise ValueError(f"unexpected '[' in address {value!r}")
    if "]" in value[end:]:
        raise ValueError(f"unexpected ']' in address {value!r}")
    return host, value[colon + 1 :]


def is_loopback_host_port(value: str) -> bool:
    """Report whether value is a host:port naming localhost or a loopback IP.
    Ports isLoopbackHostPort in backend/main.go."""
    try:
        host, _ = split_host_port(value)
    except ValueError:
        return False
    if host == "localhost":
        return True
    # Go's net.ParseIP rejects zoned IPv6 addresses; ipaddress accepts them.
    if "%" in host:
        return False
    try:
        ip = ipaddress.ip_address(host)
    except ValueError:
        return False
    # Go reads an IPv4-mapped IPv6 address as the IPv4 address it carries.
    if isinstance(ip, ipaddress.IPv6Address) and ip.ipv4_mapped is not None:
        ip = ip.ipv4_mapped
    return ip.is_loopback


def is_loopback_url(url: str) -> bool:
    """Report whether url is an http or https URL whose host:port is loopback.
    As in Go's check on ASSISTANT_ENGINE_URL, the port must be explicit."""
    try:
        parts = urlsplit(url)
    except ValueError:
        return False
    if parts.scheme not in ("http", "https"):
        return False
    # netloc keeps any userinfo; Go's URL.Host does not.
    return is_loopback_host_port(parts.netloc.rpartition("@")[2])


@dataclass(frozen=True)
class EngineConfig:
    """Engine settings. The LLM values are the ones the Go API uses, read from
    the engine's own environment because the key never travels in a request.
    The key stays out of repr."""

    llm_base_url: str
    llm_model: str
    addr: str = DEFAULT_ADDR
    llm_api_key: str = field(default="", repr=False)
    llm_reasoning_effort: str = ""
    trace_exporter: str = "none"
    otlp_endpoint: str = DEFAULT_OTLP_ENDPOINT

    def __post_init__(self) -> None:
        if not self.llm_base_url or not self.llm_model:
            raise ValueError("LLM_BASE_URL and LLM_MODEL must be set")
        # Go refuses to start unless the engine is on loopback, and the engine
        # holds the LLM key, so it never listens anywhere else.
        if not is_loopback_host_port(self.addr):
            raise ValueError(
                f"ENGINE_ADDR must be a loopback host:port, got {self.addr!r}"
            )
        if self.trace_exporter not in TRACE_EXPORTERS:
            raise ValueError(
                f"TRACE_EXPORTER must be none or otlp, got {self.trace_exporter!r}"
            )

    @classmethod
    def from_env(cls, environ: Mapping[str, str] | None = None) -> "EngineConfig":
        """Read the settings from environ, os.environ by default. An empty
        variable counts as unset, as in the Go API."""
        env = os.environ if environ is None else environ
        return cls(
            llm_base_url=env.get("LLM_BASE_URL", ""),
            llm_model=env.get("LLM_MODEL", ""),
            addr=env.get("ENGINE_ADDR") or DEFAULT_ADDR,
            llm_api_key=env.get("LLM_API_KEY", ""),
            llm_reasoning_effort=env.get("LLM_REASONING_EFFORT", ""),
            trace_exporter=env.get("TRACE_EXPORTER") or "none",
            otlp_endpoint=env.get("OTEL_EXPORTER_OTLP_ENDPOINT")
            or DEFAULT_OTLP_ENDPOINT,
        )
