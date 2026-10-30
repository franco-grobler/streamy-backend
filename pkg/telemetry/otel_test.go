package telemetry

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	otellog "go.opentelemetry.io/otel/log"
	"go.opentelemetry.io/otel/log/global"
	collectorlogs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	collectormetrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	collectortrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/grpc"
)

// otelEnv lists every variable the exporter selection reads, so each test
// starts from a clean slate whatever the developer's shell exports.
var otelEnv = []string{
	"OTEL_EXPORTER_OTLP_ENDPOINT",
	"OTEL_EXPORTER_OTLP_PROTOCOL",
	"OTEL_EXPORTER_OTLP_INSECURE",
	"OTEL_TRACES_EXPORTER",
	"OTEL_METRICS_EXPORTER",
	"OTEL_LOGS_EXPORTER",
	"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT",
	"OTEL_EXPORTER_OTLP_METRICS_ENDPOINT",
	"OTEL_EXPORTER_OTLP_LOGS_ENDPOINT",
	"OTEL_EXPORTER_OTLP_TRACES_PROTOCOL",
	"OTEL_EXPORTER_OTLP_METRICS_PROTOCOL",
	"OTEL_EXPORTER_OTLP_LOGS_PROTOCOL",
}

func clearOTelEnv(t *testing.T) {
	t.Helper()

	for _, name := range otelEnv {
		t.Setenv(name, "")
	}
}

func TestExportersFor(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string
		want map[signal][]exporterKind
	}{
		{
			name: "stdout when nothing is configured",
			want: map[signal][]exporterKind{
				signalTraces:  {exporterConsole},
				signalMetrics: {exporterConsole},
				signalLogs:    {exporterConsole},
			},
		},
		{
			name: "OTLP for every signal once an endpoint is set",
			env:  map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://collector:4317"},
			want: map[signal][]exporterKind{
				signalTraces:  {exporterOTLP},
				signalMetrics: {exporterOTLP},
				signalLogs:    {exporterOTLP},
			},
		},
		{
			name: "a signal specific endpoint only switches that signal",
			env:  map[string]string{"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT": "http://tempo:4317"},
			want: map[signal][]exporterKind{
				signalTraces:  {exporterOTLP},
				signalMetrics: {exporterConsole},
				signalLogs:    {exporterConsole},
			},
		},
		{
			name: "an explicit exporter list wins over the endpoint",
			env: map[string]string{
				"OTEL_EXPORTER_OTLP_ENDPOINT": "http://collector:4317",
				"OTEL_LOGS_EXPORTER":          "otlp, console",
				"OTEL_METRICS_EXPORTER":       "none",
			},
			want: map[signal][]exporterKind{
				signalTraces:  {exporterOTLP},
				signalMetrics: {exporterNone},
				signalLogs:    {exporterOTLP, exporterConsole},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clearOTelEnv(t)
			for name, value := range tc.env {
				t.Setenv(name, value)
			}

			for s, want := range tc.want {
				got, err := exportersFor(s)
				require.NoError(t, err)
				assert.Equal(t, want, got, "signal %s", s)
			}
		})
	}
}

func TestExportersForRejectsUnknownExporters(t *testing.T) {
	clearOTelEnv(t)
	t.Setenv("OTEL_TRACES_EXPORTER", "zipkin")

	_, err := exportersFor(signalTraces)
	assert.ErrorContains(t, err, "zipkin")
}

func TestOTLPProtocol(t *testing.T) {
	clearOTelEnv(t)

	got, err := otlpProtocol(signalTraces)
	require.NoError(t, err)
	assert.Equal(t, protocolGRPC, got, "gRPC is the default")

	t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", protocolHTTP)
	t.Setenv("OTEL_EXPORTER_OTLP_LOGS_PROTOCOL", protocolGRPC)

	got, err = otlpProtocol(signalTraces)
	require.NoError(t, err)
	assert.Equal(t, protocolHTTP, got)

	got, err = otlpProtocol(signalLogs)
	require.NoError(t, err)
	assert.Equal(t, protocolGRPC, got, "the signal specific variable wins")

	t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "http/json")

	_, err = otlpProtocol(signalMetrics)
	assert.ErrorContains(t, err, "http/json")
}

func TestSetupOTelSDKFailsOnABadProtocol(t *testing.T) {
	clearOTelEnv(t)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:1")
	t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "carrier-pigeon")

	_, err := SetupOTelSDK(context.Background())
	assert.ErrorContains(t, err, "carrier-pigeon")
}

func TestSetupOTelSDKDefaultsToStdout(t *testing.T) {
	clearOTelEnv(t)

	shutdown, err := SetupOTelSDK(context.Background())
	require.NoError(t, err)
	assert.NoError(t, shutdown(context.Background()))
}

// emitAll records one span, one metric data point and one log record through
// the global providers, then shuts the pipeline down, which flushes all three.
func emitAll(t *testing.T, shutdown func(context.Context) error) {
	t.Helper()

	ctx := context.Background()

	_, span := otel.Tracer("telemetry-test").Start(ctx, "test-span")
	span.End()

	counter, err := otel.Meter("telemetry-test").Int64Counter("test.counter")
	require.NoError(t, err)
	counter.Add(ctx, 1)

	var record otellog.Record
	record.SetBody(otellog.StringValue("test log"))
	global.GetLoggerProvider().Logger("telemetry-test").Emit(ctx, record)

	shutdownCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	require.NoError(t, shutdown(shutdownCtx))
}

func TestSetupOTelSDKExportsOverOTLPHTTP(t *testing.T) {
	var (
		mu       sync.Mutex
		received = map[string]int{}
	)

	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		received[r.URL.Path]++
		mu.Unlock()

		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(collector.Close)

	clearOTelEnv(t)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", collector.URL)
	t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", protocolHTTP)

	shutdown, err := SetupOTelSDK(context.Background())
	require.NoError(t, err)

	emitAll(t, shutdown)

	mu.Lock()
	defer mu.Unlock()
	assert.Positive(t, received["/v1/traces"], "traces exported")
	assert.Positive(t, received["/v1/metrics"], "metrics exported")
	assert.Positive(t, received["/v1/logs"], "logs exported")
}

// fakeCollector accepts OTLP over gRPC and counts the requests per signal.
type fakeCollector struct {
	collectortrace.UnimplementedTraceServiceServer

	mu                    sync.Mutex
	traces, metrics, logs int
}

func (f *fakeCollector) Export(
	_ context.Context,
	_ *collectortrace.ExportTraceServiceRequest,
) (*collectortrace.ExportTraceServiceResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.traces++

	return &collectortrace.ExportTraceServiceResponse{}, nil
}

// The three collector services share a method name, so metrics and logs are
// registered through small adapters.
type fakeMetrics struct {
	collectormetrics.UnimplementedMetricsServiceServer
	*fakeCollector
}

func (f fakeMetrics) Export(
	_ context.Context,
	_ *collectormetrics.ExportMetricsServiceRequest,
) (*collectormetrics.ExportMetricsServiceResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.metrics++

	return &collectormetrics.ExportMetricsServiceResponse{}, nil
}

type fakeLogs struct {
	collectorlogs.UnimplementedLogsServiceServer
	*fakeCollector
}

func (f fakeLogs) Export(
	_ context.Context,
	_ *collectorlogs.ExportLogsServiceRequest,
) (*collectorlogs.ExportLogsServiceResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.logs++

	return &collectorlogs.ExportLogsServiceResponse{}, nil
}

func TestSetupOTelSDKExportsOverOTLPgRPC(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	collector := &fakeCollector{}
	server := grpc.NewServer()
	collectortrace.RegisterTraceServiceServer(server, collector)
	collectormetrics.RegisterMetricsServiceServer(server, fakeMetrics{fakeCollector: collector})
	collectorlogs.RegisterLogsServiceServer(server, fakeLogs{fakeCollector: collector})

	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)

	clearOTelEnv(t)
	// The http scheme marks the connection as plaintext, as it is to an
	// in-cluster collector.
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://"+listener.Addr().String())

	shutdown, err := SetupOTelSDK(context.Background())
	require.NoError(t, err)

	emitAll(t, shutdown)

	collector.mu.Lock()
	defer collector.mu.Unlock()
	assert.Positive(t, collector.traces, "traces exported")
	assert.Positive(t, collector.metrics, "metrics exported")
	assert.Positive(t, collector.logs, "logs exported")
}
