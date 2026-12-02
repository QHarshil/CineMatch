package telemetry

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"go.opentelemetry.io/otel"
	coltrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/proto"
)

// resetGlobals undoes Setup so tests do not leak providers into each other.
func resetGlobals(t *testing.T, shutdown func(context.Context) error) {
	t.Helper()
	t.Cleanup(func() {
		_ = shutdown(context.Background())
		tracerProvider.Store(nil)
		meterProvider.Store(nil)
	})
}

func TestSetupWithoutExporterInstallsNothing(t *testing.T) {
	before := otel.GetTracerProvider()
	for _, exporter := range []string{ExporterNone, "none"} {
		shutdown, err := Setup(context.Background(), Config{Exporter: exporter, ServiceName: "cinematch-backend"})
		if err != nil {
			t.Fatalf("%q: %v", exporter, err)
		}
		if otel.GetTracerProvider() != before || tracerProvider.Load() != nil {
			t.Errorf("%q installed a tracer provider", exporter)
		}
		Flush(context.Background())
		if err := shutdown(context.Background()); err != nil {
			t.Errorf("%q shutdown: %v", exporter, err)
		}
	}
}

func TestSetupRejectsUnknownExporter(t *testing.T) {
	if _, err := Setup(context.Background(), Config{Exporter: "jaeger"}); err == nil {
		t.Fatal("expected an error for an unknown exporter")
	}
}

// Flush must deliver a finished span to the OTLP endpoint without waiting
// for the batch timer, with the service name on the resource.
func TestSetupOTLPExportsOnFlush(t *testing.T) {
	var (
		mu       sync.Mutex
		received []*coltrace.ExportTraceServiceRequest
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/traces" {
			w.WriteHeader(http.StatusOK)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var req coltrace.ExportTraceServiceRequest
		if err := proto.Unmarshal(body, &req); err != nil {
			t.Errorf("decode OTLP request: %v", err)
		}
		mu.Lock()
		received = append(received, &req)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", srv.URL)
	t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "http/protobuf")

	shutdown, err := Setup(context.Background(), Config{Exporter: ExporterOTLP, ServiceName: "cinematch-backend"})
	if err != nil {
		t.Fatal(err)
	}
	resetGlobals(t, shutdown)

	_, span := Tracer().Start(context.Background(), "invoke_agent cinematch-assistant")
	span.End()
	Flush(context.Background())

	mu.Lock()
	defer mu.Unlock()
	if len(received) != 1 {
		t.Fatalf("got %d export requests, want 1", len(received))
	}
	rs := received[0].GetResourceSpans()[0]
	var service string
	for _, kv := range rs.GetResource().GetAttributes() {
		if kv.GetKey() == "service.name" {
			service = kv.GetValue().GetStringValue()
		}
	}
	if service != "cinematch-backend" {
		t.Errorf("service.name = %q, want cinematch-backend", service)
	}
	if name := rs.GetScopeSpans()[0].GetSpans()[0].GetName(); name != "invoke_agent cinematch-assistant" {
		t.Errorf("span name = %q", name)
	}
}

func TestSetupGCPNeedsAProject(t *testing.T) {
	// A service account key without project_id, so the project must come
	// from the config. Building credentials does not contact Google.
	key := filepath.Join(t.TempDir(), "sa.json")
	if err := os.WriteFile(key, []byte(`{"type":"service_account","client_email":"trace@example.iam.gserviceaccount.com","private_key_id":"k","private_key":"unused","token_uri":"https://oauth2.googleapis.com/token"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", key)

	if _, err := Setup(context.Background(), Config{Exporter: ExporterGCP, ServiceName: "cinematch-backend"}); err == nil || !strings.Contains(err.Error(), "GOOGLE_CLOUD_PROJECT") {
		t.Fatalf("err = %v, want a missing project error", err)
	}

	shutdown, err := Setup(context.Background(), Config{Exporter: ExporterGCP, ServiceName: "cinematch-backend", GCPProject: "demo-project"})
	if err != nil {
		t.Fatal(err)
	}
	resetGlobals(t, shutdown)
	if tracerProvider.Load() == nil {
		t.Error("gcp exporter installed no tracer provider")
	}
	if meterProvider.Load() != nil {
		t.Error("gcp exporter installed a meter provider; Cloud Monitoring bills custom metrics")
	}
}
