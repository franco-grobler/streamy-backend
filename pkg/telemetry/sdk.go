package telemetry

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"sync"
	"uuid"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/stdout/stdoutlog"
	"go.opentelemetry.io/otel/exporters/stdout/stdoutmetric"
	"go.opentelemetry.io/otel/exporters/stdout/stdouttrace"
	otellog "go.opentelemetry.io/otel/log"
	"go.opentelemetry.io/otel/log/global"
	otelmetric "go.opentelemetry.io/otel/metric"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	"go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/resource"
	"go.opentelemetry.io/otel/sdk/trace"
	oteltrace "go.opentelemetry.io/otel/trace"
)

// The resource attributes docs/design/telemetry.md requires on every signal,
// beyond service.name.
const (
	AttrServiceName           = attribute.Key("service.name")
	AttrServiceVersion        = attribute.Key("service.version")
	AttrServiceInstanceID     = attribute.Key("service.instance.id")
	AttrDeploymentEnvironment = attribute.Key("deployment.environment")
	AttrArchitecture          = attribute.Key("streamy.architecture")
	AttrRunID                 = attribute.Key("streamy.run_id")
)

// The values of streamy.architecture.
const (
	ArchitectureMonolith      = "monolith"
	ArchitectureMicroservices = "microservices"
)

// RunIDEnv names the variable a run identifier may be given in, as a
// shorthand for streamy.run_id in OTEL_RESOURCE_ATTRIBUTES.
const RunIDEnv = "STREAMY_RUN_ID"

// defaultEnvironment is deployment.environment when nothing sets it.
const defaultEnvironment = "local"

// Providers are the three providers one module records through. A zero
// field means the global provider.
type Providers struct {
	Tracer oteltrace.TracerProvider
	Meter  otelmetric.MeterProvider
	Logger otellog.LoggerProvider
}

// Global returns the global providers. They delegate to whatever is
// installed later, so they may be taken before the SDK is set up.
func Global() Providers {
	return Providers{
		Tracer: otel.GetTracerProvider(),
		Meter:  otel.GetMeterProvider(),
		Logger: global.GetLoggerProvider(),
	}
}

// IsZero reports whether no provider is set, which is what a module built
// without telemetry, such as in a unit test, receives.
func (p Providers) IsZero() bool {
	return p.Tracer == nil && p.Meter == nil && p.Logger == nil
}

// OrGlobal fills every unset provider with the global one.
func (p Providers) OrGlobal() Providers {
	g := Global()
	if p.Tracer == nil {
		p.Tracer = g.Tracer
	}
	if p.Meter == nil {
		p.Meter = g.Meter
	}
	if p.Logger == nil {
		p.Logger = g.Logger
	}

	return p
}

// Options configure Setup.
type Options struct {
	// ServiceName is service.name of the global providers, which record
	// whatever no module owns. OTEL_SERVICE_NAME overrides it there; a
	// module's providers always carry the module's name.
	ServiceName string
	// Architecture is streamy.architecture: ArchitectureMonolith or
	// ArchitectureMicroservices. OTEL_RESOURCE_ATTRIBUTES overrides it.
	Architecture string
	// Version is service.version. Empty takes it from the build.
	Version string
	// Exporters replaces the exporters the environment selects, for tests.
	Exporters *Exporters
}

// Exporters are explicit exporters, used instead of those the environment
// selects.
type Exporters struct {
	Spans   []trace.SpanExporter
	Metrics []metric.Exporter
	Logs    []sdklog.Exporter
}

// SDK is the process's telemetry pipeline: one exporter and one batching
// stage per signal, shared by a set of providers that differ only in their
// resource.
//
// It exists so that thirteen modules in one process report as thirteen
// services, as docs/design/telemetry.md requires, while the collector still
// sees one exporter per signal, batching as one process does.
//
//   - Traces: each configured exporter sits behind one BatchSpanProcessor,
//     registered with every TracerProvider. A span carries its provider's
//     resource, and the exporters group a batch by resource.
//   - Logs: likewise, one BatchProcessor per exporter, registered with every
//     LoggerProvider; a record carries its provider's resource.
//   - Metrics: a reader belongs to exactly one MeterProvider, so each
//     provider has its own PeriodicReader, all exporting through the one
//     exporter. Each collection is one ResourceMetrics, exported in turn.
//
// The providers' own Shutdown does not reach the shared stages; Shutdown
// stops every provider, flushing its last metrics, and then the pipeline.
type SDK struct {
	base *resource.Resource

	spanProcessors  []trace.SpanProcessor
	metricExporters []*sharedMetricExporter
	logProcessors   []sdklog.Processor

	mu       sync.Mutex
	global   *providerSet
	modules  map[string]*providerSet
	shutdown bool
}

type providerSet struct {
	tracer *trace.TracerProvider
	meter  *metric.MeterProvider
	logger *sdklog.LoggerProvider
}

func (s *providerSet) providers() Providers {
	return Providers{Tracer: s.tracer, Meter: s.meter, Logger: s.logger}
}

func (s *providerSet) stop(ctx context.Context) error {
	return errors.Join(s.tracer.Shutdown(ctx), s.meter.Shutdown(ctx), s.logger.Shutdown(ctx))
}

// Setup builds the pipeline from the standard OpenTelemetry environment (see
// exporter.go), installs the propagator and the global providers, and
// returns the SDK modules take their providers from. Call Shutdown when done.
func Setup(ctx context.Context, opts Options) (*SDK, error) {
	base, err := baseResource(ctx, opts)
	if err != nil {
		return nil, err
	}

	s := &SDK{base: base, modules: map[string]*providerSet{}}

	if err := s.build(ctx, opts.Exporters); err != nil {
		return nil, errors.Join(err, s.Shutdown(ctx))
	}

	name := opts.ServiceName
	if name == "" {
		name = "unknown_service:" + filepath.Base(os.Args[0])
	}

	// The global resource keeps a service.name from OTEL_SERVICE_NAME.
	set, err := s.newProviderSet(resource.NewSchemaless(AttrServiceName.String(name)), base)
	if err != nil {
		return nil, errors.Join(err, s.Shutdown(ctx))
	}
	s.global = set

	otel.SetTextMapPropagator(newPropagator())
	otel.SetTracerProvider(set.tracer)
	otel.SetMeterProvider(set.meter)
	global.SetLoggerProvider(set.logger)

	return s, nil
}

// Global returns the providers installed as the globals.
func (s *SDK) Global() Providers { return s.global.providers() }

// Module returns the providers for the named module: the shared pipeline,
// with service.name set to the module's name. Asking twice returns the same
// providers.
func (s *SDK) Module(name string) Providers {
	s.mu.Lock()
	defer s.mu.Unlock()

	if set, ok := s.modules[name]; ok {
		return set.providers()
	}

	// Merging can only fail on conflicting schema URLs, and the override has
	// none.
	set, err := s.newProviderSet(s.base, resource.NewSchemaless(AttrServiceName.String(name)))
	if err != nil {
		otel.Handle(fmt.Errorf("telemetry: module %s: %w", name, err))
		return s.global.providers()
	}
	s.modules[name] = set

	return set.providers()
}

// Shutdown stops every provider, which exports the last metrics, then
// flushes and closes the shared exporters. It is safe to call more than once.
func (s *SDK) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.shutdown {
		return nil
	}
	s.shutdown = true

	var err error
	for _, set := range s.modules {
		err = errors.Join(err, set.stop(ctx))
	}
	if s.global != nil {
		err = errors.Join(err, s.global.stop(ctx))
	}

	for _, p := range s.spanProcessors {
		err = errors.Join(err, p.Shutdown(ctx))
	}
	for _, p := range s.logProcessors {
		err = errors.Join(err, p.Shutdown(ctx))
	}
	for _, e := range s.metricExporters {
		err = errors.Join(err, e.Exporter.Shutdown(ctx))
	}

	return err
}

// newProviderSet builds the three providers over the shared pipeline, with
// the resource of base merged with override, override winning.
func (s *SDK) newProviderSet(base, override *resource.Resource) (*providerSet, error) {
	res, err := resource.Merge(base, override)
	if err != nil {
		return nil, err
	}

	traceOpts := []trace.TracerProviderOption{trace.WithResource(res)}
	for _, p := range s.spanProcessors {
		traceOpts = append(traceOpts, trace.WithSpanProcessor(sharedSpanProcessor{p}))
	}

	meterOpts := []metric.Option{metric.WithResource(res)}
	for _, e := range s.metricExporters {
		meterOpts = append(
			meterOpts,
			metric.WithReader(metric.NewPeriodicReader(e, e.readerOpts...)),
		)
	}

	logOpts := []sdklog.LoggerProviderOption{sdklog.WithResource(res)}
	for _, p := range s.logProcessors {
		logOpts = append(logOpts, sdklog.WithProcessor(sharedLogProcessor{p}))
	}

	return &providerSet{
		tracer: trace.NewTracerProvider(traceOpts...),
		meter:  metric.NewMeterProvider(meterOpts...),
		logger: sdklog.NewLoggerProvider(logOpts...),
	}, nil
}

// build creates the shared stages, from explicit exporters or the
// environment.
func (s *SDK) build(ctx context.Context, explicit *Exporters) error {
	if explicit != nil {
		for _, e := range explicit.Spans {
			s.spanProcessors = append(s.spanProcessors, trace.NewBatchSpanProcessor(e))
		}
		for _, e := range explicit.Metrics {
			s.metricExporters = append(s.metricExporters, &sharedMetricExporter{Exporter: e})
		}
		for _, e := range explicit.Logs {
			s.logProcessors = append(s.logProcessors, sdklog.NewBatchProcessor(e))
		}

		return nil
	}

	spans, err := spanProcessorsFromEnv(ctx)
	s.spanProcessors = spans
	if err != nil {
		return err
	}

	metrics, err := metricExportersFromEnv(ctx)
	s.metricExporters = metrics
	if err != nil {
		return err
	}

	logs, err := logProcessorsFromEnv(ctx)
	s.logProcessors = logs

	return err
}

func spanProcessorsFromEnv(ctx context.Context) ([]trace.SpanProcessor, error) {
	kinds, err := exportersFor(signalTraces)
	if err != nil {
		return nil, err
	}

	var processors []trace.SpanProcessor

	for _, kind := range kinds {
		switch kind {
		case exporterConsole:
			exporter, err := stdouttrace.New(stdouttrace.WithPrettyPrint())
			if err != nil {
				return processors, fmt.Errorf("creating trace exporter failed: %w", err)
			}

			processors = append(processors, trace.NewBatchSpanProcessor(exporter,
				trace.WithBatchTimeout(consoleTraceBatchTimeout)))
		case exporterOTLP:
			exporter, err := newOTLPTraceExporter(ctx)
			if err != nil {
				return processors, fmt.Errorf("creating OTLP trace exporter failed: %w", err)
			}

			processors = append(processors, trace.NewBatchSpanProcessor(exporter))
		case exporterNone:
		}
	}

	return processors, nil
}

func metricExportersFromEnv(ctx context.Context) ([]*sharedMetricExporter, error) {
	kinds, err := exportersFor(signalMetrics)
	if err != nil {
		return nil, err
	}

	var exporters []*sharedMetricExporter

	for _, kind := range kinds {
		switch kind {
		case exporterConsole:
			exporter, err := stdoutmetric.New()
			if err != nil {
				return exporters, fmt.Errorf("creating metric exporter failed: %w", err)
			}

			exporters = append(exporters, &sharedMetricExporter{
				Exporter: exporter,
				readerOpts: []metric.PeriodicReaderOption{
					metric.WithInterval(consoleMetricInterval),
				},
			})
		case exporterOTLP:
			exporter, err := newOTLPMetricExporter(ctx)
			if err != nil {
				return exporters, fmt.Errorf("creating OTLP metric exporter failed: %w", err)
			}

			exporters = append(exporters, &sharedMetricExporter{Exporter: exporter})
		case exporterNone:
		}
	}

	return exporters, nil
}

func logProcessorsFromEnv(ctx context.Context) ([]sdklog.Processor, error) {
	kinds, err := exportersFor(signalLogs)
	if err != nil {
		return nil, err
	}

	var processors []sdklog.Processor

	for _, kind := range kinds {
		switch kind {
		case exporterConsole:
			exporter, err := stdoutlog.New()
			if err != nil {
				return processors, fmt.Errorf("creating logger provider failed: %w", err)
			}

			processors = append(processors, sdklog.NewBatchProcessor(exporter))
		case exporterOTLP:
			exporter, err := newOTLPLogExporter(ctx)
			if err != nil {
				return processors, fmt.Errorf("creating OTLP log exporter failed: %w", err)
			}

			processors = append(processors, sdklog.NewBatchProcessor(exporter))
		case exporterNone:
		}
	}

	return processors, nil
}

// baseResource is every attribute but service.name: defaults first, then
// OTEL_RESOURCE_ATTRIBUTES and OTEL_SERVICE_NAME, which win.
func baseResource(ctx context.Context, opts Options) (*resource.Resource, error) {
	version := opts.Version
	if version == "" {
		version = buildVersion()
	}

	defaults := []attribute.KeyValue{
		AttrServiceVersion.String(version),
		AttrServiceInstanceID.String(uuid.New().String()),
		AttrDeploymentEnvironment.String(defaultEnvironment),
	}
	if opts.Architecture != "" {
		defaults = append(defaults, AttrArchitecture.String(opts.Architecture))
	}
	if runID := os.Getenv(RunIDEnv); runID != "" {
		defaults = append(defaults, AttrRunID.String(runID))
	}

	res, err := resource.New(ctx,
		resource.WithTelemetrySDK(),
		resource.WithAttributes(defaults...),
		resource.WithFromEnv(),
	)
	if err != nil {
		return nil, fmt.Errorf("telemetry: resource: %w", err)
	}

	return res, nil
}

// buildVersion is the module version, or the VCS revision of a development
// build.
func buildVersion() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "unknown"
	}
	if v := info.Main.Version; v != "" && v != "(devel)" {
		return v
	}

	for _, setting := range info.Settings {
		if setting.Key == "vcs.revision" && setting.Value != "" {
			if len(setting.Value) > 12 {
				return setting.Value[:12]
			}
			return setting.Value
		}
	}

	return "dev"
}

// sharedSpanProcessor registers a shared processor with one provider. The
// provider's Shutdown must not close what every other provider exports
// through, so it is a no-op; SDK.Shutdown closes the processor itself.
type sharedSpanProcessor struct{ trace.SpanProcessor }

func (sharedSpanProcessor) Shutdown(context.Context) error { return nil }

// sharedLogProcessor is sharedSpanProcessor for logs.
type sharedLogProcessor struct{ sdklog.Processor }

func (sharedLogProcessor) Shutdown(context.Context) error { return nil }

// sharedMetricExporter lets several periodic readers export through one
// exporter. Export carries no concurrency guarantee, so calls are
// serialised; Shutdown is left to SDK.Shutdown, after every reader's last
// collection.
type sharedMetricExporter struct {
	metric.Exporter

	readerOpts []metric.PeriodicReaderOption
	mu         sync.Mutex
}

func (e *sharedMetricExporter) Export(ctx context.Context, rm *metricdata.ResourceMetrics) error {
	e.mu.Lock()
	defer e.mu.Unlock()

	return e.Exporter.Export(ctx, rm)
}

func (e *sharedMetricExporter) Shutdown(context.Context) error { return nil }
