// Package telemetry traces assistant runs with OpenTelemetry, following the
// GenAI semantic conventions (development status). Only assistant runs create
// spans, so the daily run caps bound span volume. Spans carry names, counts,
// and timings. They never carry prompt or reply text, tool arguments, or a
// user ID.
package telemetry

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
)

// ScopeName identifies CineMatch's instrumentation.
const ScopeName = "github.com/harshilc/cinematch-backend"

// GenAI attribute keys. The Go semconv packages dropped them after v1.41,
// when the conventions moved to their own repository.
const (
	OperationName         = attribute.Key("gen_ai.operation.name")
	ProviderName          = attribute.Key("gen_ai.provider.name")
	RequestModel          = attribute.Key("gen_ai.request.model")
	RequestTemperature    = attribute.Key("gen_ai.request.temperature")
	RequestMaxTokens      = attribute.Key("gen_ai.request.max_tokens")
	ResponseFinishReasons = attribute.Key("gen_ai.response.finish_reasons")
	UsageInputTokens      = attribute.Key("gen_ai.usage.input_tokens")
	UsageOutputTokens     = attribute.Key("gen_ai.usage.output_tokens")
	AgentName             = attribute.Key("gen_ai.agent.name")
	ToolName              = attribute.Key("gen_ai.tool.name")
	ToolCallID            = attribute.Key("gen_ai.tool.call.id")
	ToolType              = attribute.Key("gen_ai.tool.type")
	TokenType             = attribute.Key("gen_ai.token.type")
)

// Values of gen_ai.operation.name.
const (
	OperationChat        = "chat"
	OperationInvokeAgent = "invoke_agent"
	OperationExecuteTool = "execute_tool"
)

// Exporters selected by TRACE_EXPORTER.
const (
	// ExporterNone installs no providers, so every span is a no-op.
	ExporterNone = ""
	// ExporterOTLP sends traces and metrics over OTLP/HTTP to the endpoint in
	// the standard OTEL_EXPORTER_OTLP_* variables, such as a local collector.
	ExporterOTLP = "otlp"
	// ExporterGCP sends traces to Cloud Trace through the Telemetry API, as
	// the runtime service account. Metrics are not exported, because Cloud
	// Monitoring bills custom metrics past a small allotment.
	ExporterGCP = "gcp"
)

const gcpTracesEndpoint = "https://telemetry.googleapis.com/v1/traces"

// Config selects the exporter and names the service.
type Config struct {
	Exporter    string
	ServiceName string
	// GCPProject is the project Cloud Trace stores spans in. With
	// ExporterGCP it defaults to the credentials' project.
	GCPProject string
}

var (
	tracerProvider atomic.Pointer[sdktrace.TracerProvider]
	meterProvider  atomic.Pointer[sdkmetric.MeterProvider]
)

// Tracer returns CineMatch's tracer from the global provider.
func Tracer() trace.Tracer {
	return otel.Tracer(ScopeName, trace.WithSchemaURL(semconv.SchemaURL))
}

// Meter returns CineMatch's meter from the global provider.
func Meter() metric.Meter {
	return otel.Meter(ScopeName, metric.WithSchemaURL(semconv.SchemaURL))
}

// Setup installs the global tracer and meter providers for cfg.Exporter. With
// ExporterNone it installs nothing. The returned function flushes and stops
// the exporters.
func Setup(ctx context.Context, cfg Config) (shutdown func(context.Context) error, err error) {
	noop := func(context.Context) error { return nil }
	switch cfg.Exporter {
	case ExporterNone, "none":
		return noop, nil
	case ExporterOTLP, ExporterGCP:
	default:
		return noop, fmt.Errorf("telemetry: TRACE_EXPORTER must be empty, none, otlp, or gcp, got %q", cfg.Exporter)
	}

	attrs := []attribute.KeyValue{semconv.ServiceName(cfg.ServiceName)}
	var spans sdktrace.SpanExporter
	var reader sdkmetric.Reader
	if cfg.Exporter == ExporterOTLP {
		if spans, err = otlptracehttp.New(ctx); err != nil {
			return noop, fmt.Errorf("telemetry: trace exporter: %w", err)
		}
		metrics, err := otlpmetrichttp.New(ctx)
		if err != nil {
			return noop, fmt.Errorf("telemetry: metric exporter: %w", err)
		}
		reader = sdkmetric.NewPeriodicReader(metrics)
	} else {
		creds, err := google.FindDefaultCredentials(ctx, "https://www.googleapis.com/auth/cloud-platform")
		if err != nil {
			return noop, fmt.Errorf("telemetry: google credentials: %w", err)
		}
		project := cfg.GCPProject
		if project == "" {
			project = creds.ProjectID
		}
		if project == "" {
			return noop, errors.New("telemetry: set GOOGLE_CLOUD_PROJECT for TRACE_EXPORTER=gcp")
		}
		// Cloud Trace files spans under the project named by this attribute.
		attrs = append(attrs, attribute.String("gcp.project_id", project))
		spans, err = otlptracehttp.New(ctx,
			otlptracehttp.WithEndpointURL(gcpTracesEndpoint),
			otlptracehttp.WithHTTPClient(oauth2.NewClient(ctx, creds.TokenSource)),
		)
		if err != nil {
			return noop, fmt.Errorf("telemetry: trace exporter: %w", err)
		}
	}

	// OTEL_RESOURCE_ATTRIBUTES and OTEL_SERVICE_NAME override the defaults.
	res, err := resource.New(ctx,
		resource.WithTelemetrySDK(),
		resource.WithAttributes(attrs...),
		resource.WithFromEnv(),
	)
	if err != nil && !errors.Is(err, resource.ErrPartialResource) {
		return noop, fmt.Errorf("telemetry: resource: %w", err)
	}

	tp := sdktrace.NewTracerProvider(sdktrace.WithBatcher(spans), sdktrace.WithResource(res))
	otel.SetTracerProvider(tp)
	tracerProvider.Store(tp)
	var mp *sdkmetric.MeterProvider
	if reader != nil {
		mp = sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader), sdkmetric.WithResource(res))
		otel.SetMeterProvider(mp)
		meterProvider.Store(mp)
	}
	slog.Info("telemetry enabled", "exporter", cfg.Exporter)

	return func(ctx context.Context) error {
		err := tp.Shutdown(ctx)
		if mp != nil {
			err = errors.Join(err, mp.Shutdown(ctx))
		}
		return err
	}, nil
}

// Flush exports buffered telemetry before ctx ends. Cloud Run throttles CPU
// once a response is complete, so a handler calls this before it returns or
// the batch may not leave the instance until the next request.
func Flush(ctx context.Context) {
	if tp := tracerProvider.Load(); tp != nil {
		if err := tp.ForceFlush(ctx); err != nil {
			slog.Warn("trace flush failed", "error", err)
		}
	}
	if mp := meterProvider.Load(); mp != nil {
		if err := mp.ForceFlush(ctx); err != nil {
			slog.Warn("metric flush failed", "error", err)
		}
	}
}

// FlushTimeout bounds Flush at the end of a run. The flush keeps the request
// open, and Cloud Run bills that time outside the assistant's time budget, so
// a slow export is dropped instead of waited for.
const FlushTimeout = time.Second
