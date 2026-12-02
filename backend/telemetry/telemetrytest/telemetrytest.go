// Package telemetrytest installs in-memory OpenTelemetry providers so tests
// can assert on the spans and metrics code records.
package telemetrytest

import (
	"context"
	"strings"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
)

// Recorder holds what the instrumented code recorded during a test.
type Recorder struct {
	spans   *tracetest.SpanRecorder
	metrics *sdkmetric.ManualReader
}

// Install replaces the global providers for the test. Tests that call it must
// not run in parallel, since the providers are process-wide.
func Install(t testing.TB) *Recorder {
	t.Helper()
	r := &Recorder{spans: tracetest.NewSpanRecorder(), metrics: sdkmetric.NewManualReader()}
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(r.spans)))
	otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(r.metrics)))
	t.Cleanup(func() {
		otel.SetTracerProvider(tracenoop.NewTracerProvider())
		otel.SetMeterProvider(metricnoop.NewMeterProvider())
	})
	return r
}

// Spans returns the ended spans in the order they ended.
func (r *Recorder) Spans() []sdktrace.ReadOnlySpan {
	return r.spans.Ended()
}

// Named returns the ended spans with the given name.
func (r *Recorder) Named(name string) []sdktrace.ReadOnlySpan {
	var out []sdktrace.ReadOnlySpan
	for _, s := range r.spans.Ended() {
		if s.Name() == name {
			out = append(out, s)
		}
	}
	return out
}

// Attr returns the value of key on span.
func Attr(span sdktrace.ReadOnlySpan, key attribute.Key) (attribute.Value, bool) {
	for _, kv := range span.Attributes() {
		if kv.Key == key {
			return kv.Value, true
		}
	}
	return attribute.Value{}, false
}

// AssertNoText fails the test if any span name, attribute, event, or status
// description contains one of texts. It checks that content never reaches
// telemetry.
func (r *Recorder) AssertNoText(t testing.TB, texts ...string) {
	t.Helper()
	for _, s := range r.spans.Ended() {
		fields := []string{s.Name(), s.Status().Description}
		for _, kv := range s.Attributes() {
			fields = append(fields, kv.Value.Emit())
		}
		for _, e := range s.Events() {
			fields = append(fields, e.Name)
			for _, kv := range e.Attributes {
				fields = append(fields, kv.Value.Emit())
			}
		}
		for _, field := range fields {
			for _, text := range texts {
				if text != "" && strings.Contains(field, text) {
					t.Errorf("span %q records %q", s.Name(), text)
				}
			}
		}
	}
}

// Metric returns the collected metric with the given name.
func (r *Recorder) Metric(t testing.TB, name string) metricdata.Metrics {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := r.metrics.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("collect metrics: %v", err)
	}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name == name {
				return m
			}
		}
	}
	t.Fatalf("metric %q was not recorded", name)
	return metricdata.Metrics{}
}
