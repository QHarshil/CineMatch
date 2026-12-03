"""Start the engine: python -m cinematch_engine [--env-file PATH]."""

# The package's __init__ turns LangSmith tracing off, so it has to run before
# anything below imports langgraph.
import cinematch_engine  # noqa: F401

import argparse
import os
import signal
from collections.abc import Mapping
from pathlib import Path
from typing import Final

import uvicorn

from cinematch_engine.app import create_app
from cinematch_engine.config import EngineConfig, split_host_port
from cinematch_engine.telemetry import setup_tracing

ENV_KEYS: Final = (
    "LLM_BASE_URL",
    "LLM_MODEL",
    "LLM_API_KEY",
    "LLM_REASONING_EFFORT",
    "ENGINE_ADDR",
    "TRACE_EXPORTER",
    "OTEL_EXPORTER_OTLP_ENDPOINT",
)
"""The variables EngineConfig reads. An env file gives these and nothing
else."""

GRACEFUL_SHUTDOWN_SECONDS: Final = 8
"""How long a shutdown waits for runs in flight. Cloud Run kills the
container 10 seconds after SIGTERM, which leaves time to flush spans."""


def read_env_file(path: Path) -> dict[str, str]:
    """Read the ENV_KEYS entries from a dotenv-style file and skip every other
    line. Takes KEY=value lines with an optional export prefix, # comments,
    a trailing # comment after an unquoted value, and values in matching
    single or double quotes. A later line wins over an earlier one."""
    values: dict[str, str] = {}
    for line in path.read_text(encoding="utf-8").splitlines():
        line = line.strip()
        if line.startswith("export "):
            line = line.removeprefix("export ").lstrip()
        key, sep, value = line.partition("=")
        key = key.strip()
        if not sep or key not in ENV_KEYS:
            continue
        values[key] = _env_value(value.strip())
    return values


def _env_value(value: str) -> str:
    if len(value) >= 2 and value[0] in "\"'" and value[-1] == value[0]:
        return value[1:-1]
    for i, char in enumerate(value):
        if char == "#" and (i == 0 or value[i - 1].isspace()):
            return value[:i].rstrip()
    return value


def engine_environ(env_file: Path | None, environ: Mapping[str, str]) -> dict[str, str]:
    """Return the ENV_KEYS values: from env_file when given, with any key set
    in environ winning, even when empty, as godotenv.Load leaves the Go API's
    set variables alone."""
    values = read_env_file(env_file) if env_file is not None else {}
    values.update({key: environ[key] for key in ENV_KEYS if key in environ})
    return values


def listen_address(addr: str) -> tuple[str, int]:
    """Split ENGINE_ADDR into the host and port uvicorn binds. Go's address
    syntax allows an empty or named port, but Go calls the engine at a fixed
    port, so the port must be a number from 1 to 65535."""
    host, port = split_host_port(addr)
    if not (port.isascii() and port.isdigit() and 0 < int(port) < 65536):
        raise ValueError(f"ENGINE_ADDR needs a port from 1 to 65535, got {addr!r}")
    return host, int(port)


def build_server(config: EngineConfig) -> uvicorn.Server:
    """Return the uvicorn server for config: one worker on ENGINE_ADDR, with
    no access log and no Server header."""
    host, port = listen_address(config.addr)
    return uvicorn.Server(
        uvicorn.Config(
            create_app(config),
            host=host,
            port=port,
            workers=1,
            lifespan="on",
            access_log=False,
            server_header=False,
            timeout_graceful_shutdown=GRACEFUL_SHUTDOWN_SECONDS,
        )
    )


def main(argv: list[str] | None = None) -> None:
    """Read the settings, set up tracing and serve POST /run until SIGINT or
    SIGTERM, then flush the spans."""
    parser = argparse.ArgumentParser(
        prog="python -m cinematch_engine",
        description="Serve the CineMatch LangGraph engine on loopback.",
    )
    parser.add_argument(
        "--env-file",
        type=Path,
        help="read the engine's variables, and only those, from this dotenv file",
    )
    args = parser.parse_args(argv)
    try:
        config = EngineConfig.from_env(engine_environ(args.env_file, os.environ))
        server = build_server(config)
    except (OSError, ValueError) as err:
        parser.exit(2, f"cinematch_engine: {err}\n")

    shutdown_tracing = setup_tracing(config)
    # After a graceful shutdown, uvicorn raises the signal again with the
    # handler that was in place before it started. The default SIGTERM
    # handler would end the process before the spans flush, so SIGTERM raises
    # KeyboardInterrupt here, as SIGINT does.
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    try:
        server.run()
    except KeyboardInterrupt:
        pass
    finally:
        shutdown_tracing()


if __name__ == "__main__":
    main()
