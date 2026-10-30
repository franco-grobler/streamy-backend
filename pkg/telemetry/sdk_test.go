package telemetry

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	otellog "go.opentelemetry.io/otel/log"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	"go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/resource"
	"go.opentelemetry.io/otel/sdk/trace"
)

// Recorder is one exporter per signal that keeps what it is given, so a test
// can see exactly what would have left the process. Each also counts its
// shutdowns: a shared exporter must be closed once, after everything is
// flushed through it.
type recorder struct {
	mu        sync.Mutex
	spans     []trace.ReadOnlySpan
	metrics   []metricdata.ResourceMetrics
	logs      []sdklog.Record
	shutdowns map[string]int
}

func newRecorder() *recorder { return &recorder{shutdowns: map[string]int{}} }

func (r *recorder) exporters() *Exporters {
	return &Exporters{
		Spans:   []trace.SpanExporter{spanRecorder{r}},
		Metrics: []metric.Exporter{metricRecorder{r}},
		Logs:    []sdklog.Exporter{logRecorder{r}},
	}
}

func (r *recorder) shutdown(signal string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.shutdowns[signal]++

	return nil
}

type spanRecorder struct{ *recorder }

func (r spanRecorder) ExportSpans(_ context.Context, spans []trace.ReadOnlySpan) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.spans = append(r.spans, spans...)

	return nil
}

func (r spanRecorder) Shutdown(context.Context) error { return r.shutdown("traces") }

type metricRecorder struct{ *recorder }

func (metricRecorder) Temporality(k metric.InstrumentKind) metricdata.Temporality {
	return metric.DefaultTemporalitySelector(k)
}

func (metricRecorder) Aggregation(k metric.InstrumentKind) metric.Aggregation {
	return metric.DefaultAggregationSelector(k)
}

func (r metricRecorder) Export(_ context.Context, rm *metricdata.ResourceMetrics) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(rm.ScopeMetrics) > 0 {
		r.metrics = append(r.metrics, *rm)
	}

	return nil
}

func (metricRecorder) ForceFlush(context.Context) error { return nil }
func (r metricRecorder) Shutdown(context.Context) error { return r.shutdown("metrics") }

type logRecorder struct{ *recorder }

func (r logRecorder) Export(_ context.Context, records []sdklog.Record) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, rec := range records {
		r.logs = append(r.logs, rec.Clone())
	}

	return nil
}

func (logRecorder) ForceFlush(context.Context) error { return nil }
func (r logRecorder) Shutdown(context.Context) error { return r.shutdown("logs") }

func attr(res *resource.Resource, key attribute.Key) string {
	v, _ := res.Set().Value(key)
	return v.Emit()
}

// emit records one span, one counter increment and one log record through p.
func emit(t *testing.T, p Providers, label string) {
	t.Helper()

	ctx := context.Background()

	_, span := p.Tracer.Tracer("test").Start(ctx, label)
	span.End()

	counter, err := p.Meter.Meter("test").Int64Counter("test." + label)
	require.NoError(t, err)
	counter.Add(ctx, 1)

	var record otellog.Record
	record.SetBody(otellog.StringValue(label))
	p.Logger.Logger("test").Emit(ctx, record)
}

func TestModulesReportAsTheirOwnServicesThroughOnePipeline(t *testing.T) {
	clearOTelEnv(t)
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "deployment.environment=experiment,streamy.run_id=run-7")

	rec := newRecorder()
	sdk, err := Setup(context.Background(), Options{
		ServiceName:  "streamy-monolith",
		Architecture: ArchitectureMonolith,
		Version:      "1.2.3",
		Exporters:    rec.exporters(),
	})
	require.NoError(t, err)

	users, video := sdk.Module("users"), sdk.Module("video")
	assert.Same(t, users.Tracer, sdk.Module("users").Tracer, "a module's providers are built once")

	emit(t, users, "users")
	emit(t, video, "video")

	// Library code still on the globals reports as the process.
	_, span := otel.Tracer("library").Start(context.Background(), "global")
	span.End()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	require.NoError(t, sdk.Shutdown(ctx), "shutdown flushes every provider")
	require.NoError(t, sdk.Shutdown(ctx), "a second shutdown is a no-op")

	rec.mu.Lock()
	defer rec.mu.Unlock()

	assert.Equal(t, map[string]int{"traces": 1, "metrics": 1, "logs": 1}, rec.shutdowns,
		"each shared exporter is closed exactly once")

	// One exporter received every module's signals, each under the module's
	// own service.name and the shared attributes.
	shared := func(t *testing.T, res *resource.Resource) {
		t.Helper()
		assert.Equal(t, "1.2.3", attr(res, AttrServiceVersion))
		assert.Equal(t, "monolith", attr(res, AttrArchitecture))
		assert.Equal(
			t,
			"experiment",
			attr(res, AttrDeploymentEnvironment),
			"the environment overrides the default",
		)
		assert.Equal(t, "run-7", attr(res, AttrRunID))
		assert.NotEmpty(t, attr(res, AttrServiceInstanceID))
	}

	spans := map[string]*resource.Resource{}
	for _, s := range rec.spans {
		spans[s.Name()] = s.Resource()
	}
	require.Len(t, spans, 3)
	assert.Equal(t, "users", attr(spans["users"], AttrServiceName))
	assert.Equal(t, "video", attr(spans["video"], AttrServiceName))
	assert.Equal(t, "streamy-monolith", attr(spans["global"], AttrServiceName))
	for _, res := range spans {
		shared(t, res)
	}
	assert.Equal(
		t,
		attr(spans["users"], AttrServiceInstanceID),
		attr(spans["video"], AttrServiceInstanceID),
		"modules in one process are one instance",
	)

	metrics := map[string]string{}
	for _, rm := range rec.metrics {
		shared(t, rm.Resource)
		for _, sm := range rm.ScopeMetrics {
			for _, m := range sm.Metrics {
				metrics[m.Name] = attr(rm.Resource, AttrServiceName)
			}
		}
	}
	assert.Equal(t, map[string]string{"test.users": "users", "test.video": "video"}, metrics,
		"each module's metrics are exported once, under its name, by the final collection")

	logs := map[string]string{}
	for _, r := range rec.logs {
		shared(t, r.Resource())
		logs[r.Body().AsString()] = attr(r.Resource(), AttrServiceName)
	}
	assert.Equal(t, map[string]string{"users": "users", "video": "video"}, logs)
}

func TestServiceNameStaysTheModulesWhateverTheEnvironment(t *testing.T) {
	clearOTelEnv(t)
	t.Setenv("OTEL_SERVICE_NAME", "from-env")
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "service.name=also-env")
	t.Setenv(RunIDEnv, "run-from-shorthand")

	rec := newRecorder()
	sdk, err := Setup(context.Background(), Options{
		ServiceName: "streamy-monolith",
		Exporters:   rec.exporters(),
	})
	require.NoError(t, err)

	_, span := sdk.Module("feed").Tracer.Tracer("test").Start(context.Background(), "feed")
	span.End()
	_, span = sdk.Global().Tracer.Tracer("test").Start(context.Background(), "global")
	span.End()

	require.NoError(t, sdk.Shutdown(context.Background()))

	rec.mu.Lock()
	defer rec.mu.Unlock()

	names := map[string]string{}
	for _, s := range rec.spans {
		names[s.Name()] = attr(s.Resource(), AttrServiceName)
		assert.Equal(t, "run-from-shorthand", attr(s.Resource(), AttrRunID))
		assert.Equal(t, "local", attr(s.Resource(), AttrDeploymentEnvironment))
	}
	assert.Equal(t, map[string]string{"feed": "feed", "global": "from-env"}, names,
		"OTEL_SERVICE_NAME names the process, never a module")
}

func TestProvidersOrGlobal(t *testing.T) {
	assert.True(t, Providers{}.IsZero())

	p := Providers{}.OrGlobal()
	assert.False(t, p.IsZero())
	assert.NotNil(t, p.Tracer)
	assert.NotNil(t, p.Meter)
	assert.NotNil(t, p.Logger)
}
