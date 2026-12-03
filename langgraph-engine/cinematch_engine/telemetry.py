"""Tracing for the engine. TRACE_EXPORTER selects it, as in backend/telemetry:
none records nothing, and otlp sends spans to the collector in deploy/otel."""

from collections.abc import Callable
from typing import Final

from opentelemetry import trace
from opentelemetry.exporter.otlp.proto.http.trace_exporter import OTLPSpanExporter
from opentelemetry.sdk.resources import SERVICE_NAME, Resource
from opentelemetry.sdk.trace import TracerProvider
from opentelemetry.sdk.trace.export import BatchSpanProcessor

from cinematch_engine.config import EngineConfig

ENGINE_SERVICE_NAME: Final = "cinematch-engine"


def traces_url(otlp_endpoint: str) -> str:
    """Return the OTLP/HTTP traces URL for a base endpoint, joined as the SDK
    joins OTEL_EXPORTER_OTLP_ENDPOINT."""
    if otlp_endpoint.endswith("/"):
        return otlp_endpoint + "v1/traces"
    return otlp_endpoint + "/v1/traces"


def setup_tracing(config: EngineConfig) -> Callable[[], None]:
    """Install the tracer provider config.trace_exporter asks for, and return
    the function to call once on shutdown.

    With none, nothing is installed, so every span is the API's no-op span and
    nothing is recorded or exported. With otlp, spans are batched to
    {otlp_endpoint}/v1/traces under service.name cinematch-engine, and the
    returned function exports whatever is still buffered before it returns.
    """
    if config.trace_exporter != "otlp":
        return lambda: None
    provider = TracerProvider(
        resource=Resource.create({SERVICE_NAME: ENGINE_SERVICE_NAME})
    )
    exporter = OTLPSpanExporter(endpoint=traces_url(config.otlp_endpoint))
    provider.add_span_processor(BatchSpanProcessor(exporter))
    trace.set_tracer_provider(provider)

    def shutdown() -> None:
        provider.force_flush()
        provider.shutdown()

    return shutdown
