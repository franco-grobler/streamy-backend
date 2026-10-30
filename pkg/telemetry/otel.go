package telemetry

import (
	"context"
	"time"

	"go.opentelemetry.io/otel/propagation"
)

// Console exporters flush on short, fixed intervals so that output appears
// promptly while debugging. OTLP exporters keep the SDK defaults, which honour
// the standard OTEL_BSP_* and OTEL_METRIC_EXPORT_* variables, so that batching
// is set once, in the environment, identically for every build.
const (
	consoleTraceBatchTimeout = 10 * time.Second
	consoleMetricInterval    = 3 * time.Second
)

// SetupOTelSDK bootstraps the OpenTelemetry pipeline for a process that is
// one service, installing it as the global providers.
//
// Where each signal goes is chosen by the standard OpenTelemetry environment
// variables; see exporter.go. With none set, everything is written to stdout.
// Setting OTEL_EXPORTER_OTLP_ENDPOINT sends traces, metrics and logs over OTLP
// instead.
//
// A process that runs modules uses Setup instead, so each module reports as
// its own service. If it does not return an error, make sure to call shutdown
// for proper cleanup.
func SetupOTelSDK(
	ctx context.Context,
) (func(context.Context) error, error) {
	sdk, err := Setup(ctx, Options{})
	if err != nil {
		return func(context.Context) error { return nil }, err
	}

	return sdk.Shutdown, nil
}

func newPropagator() propagation.TextMapPropagator {
	return propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{},
		propagation.Baggage{},
	)
}
