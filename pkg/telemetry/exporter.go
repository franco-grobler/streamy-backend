package telemetry

import (
	"context"
	"fmt"
	"os"
	"strings"

	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploggrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetricgrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	"go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/trace"
)

// The exporter for each signal is chosen from the standard OpenTelemetry
// environment variables, so deployments configure Streamy the same way they
// configure any other instrumented process:
//
//   - OTEL_{TRACES,METRICS,LOGS}_EXPORTER picks the exporters for one signal,
//     as a comma separated list of "otlp", "console" and "none". Listing more
//     than one sends the signal to each, e.g. "otlp,console" keeps logs
//     readable with kubectl logs while also shipping them to the collector.
//   - Without it, a signal is exported over OTLP when an OTLP endpoint is
//     configured (OTEL_EXPORTER_OTLP_ENDPOINT, or the signal specific
//     OTEL_EXPORTER_OTLP_{TRACES,METRICS,LOGS}_ENDPOINT), and to stdout
//     otherwise. The stdout default is the behaviour before OTLP support.
//   - OTEL_EXPORTER_OTLP_PROTOCOL, or its signal specific variant, picks the
//     transport: "grpc" (the default) or "http/protobuf".
//
// The OTLP exporters themselves read the remaining standard variables, such as
// the endpoint, headers, timeout and OTEL_EXPORTER_OTLP_INSECURE.

type signal string

const (
	signalTraces  signal = "TRACES"
	signalMetrics signal = "METRICS"
	signalLogs    signal = "LOGS"
)

type exporterKind string

const (
	exporterOTLP    exporterKind = "otlp"
	exporterConsole exporterKind = "console"
	exporterNone    exporterKind = "none"
)

const (
	protocolGRPC = "grpc"
	protocolHTTP = "http/protobuf"
)

// exportersFor lists the exporters configured for a signal.
func exportersFor(s signal) ([]exporterKind, error) {
	configured := strings.TrimSpace(os.Getenv("OTEL_" + string(s) + "_EXPORTER"))
	if configured == "" {
		if otlpEndpointConfigured(s) {
			return []exporterKind{exporterOTLP}, nil
		}

		return []exporterKind{exporterConsole}, nil
	}

	var kinds []exporterKind

	for name := range strings.SplitSeq(configured, ",") {
		kind := exporterKind(strings.ToLower(strings.TrimSpace(name)))
		switch kind {
		case exporterOTLP, exporterConsole, exporterNone:
			kinds = append(kinds, kind)
		case "":
		default:
			return nil, fmt.Errorf(
				"OTEL_%s_EXPORTER: unsupported exporter %q, want otlp, console or none",
				s, name,
			)
		}
	}

	return kinds, nil
}

// otlpEndpointConfigured reports whether an OTLP endpoint is set for a signal.
func otlpEndpointConfigured(s signal) bool {
	return os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") != "" ||
		os.Getenv("OTEL_EXPORTER_OTLP_"+string(s)+"_ENDPOINT") != ""
}

// otlpProtocol is the OTLP transport configured for a signal.
func otlpProtocol(s signal) (string, error) {
	protocol := os.Getenv("OTEL_EXPORTER_OTLP_" + string(s) + "_PROTOCOL")
	if protocol == "" {
		protocol = os.Getenv("OTEL_EXPORTER_OTLP_PROTOCOL")
	}

	switch protocol {
	case "", protocolGRPC:
		return protocolGRPC, nil
	case protocolHTTP:
		return protocolHTTP, nil
	default:
		return "", fmt.Errorf(
			"unsupported OTLP protocol %q for %s, want %s or %s",
			protocol, strings.ToLower(string(s)), protocolGRPC, protocolHTTP,
		)
	}
}

func newOTLPTraceExporter(ctx context.Context) (trace.SpanExporter, error) {
	protocol, err := otlpProtocol(signalTraces)
	if err != nil {
		return nil, err
	}

	if protocol == protocolHTTP {
		return otlptracehttp.New(ctx)
	}

	return otlptracegrpc.New(ctx)
}

func newOTLPMetricExporter(ctx context.Context) (metric.Exporter, error) {
	protocol, err := otlpProtocol(signalMetrics)
	if err != nil {
		return nil, err
	}

	if protocol == protocolHTTP {
		return otlpmetrichttp.New(ctx)
	}

	return otlpmetricgrpc.New(ctx)
}

func newOTLPLogExporter(ctx context.Context) (sdklog.Exporter, error) {
	protocol, err := otlpProtocol(signalLogs)
	if err != nil {
		return nil, err
	}

	if protocol == protocolHTTP {
		return otlploghttp.New(ctx)
	}

	return otlploggrpc.New(ctx)
}
