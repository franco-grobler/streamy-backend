package auth

import (
	"go.opentelemetry.io/contrib/bridges/otelslog"
	"go.opentelemetry.io/otel"
)

const name = "go.opentelemetry.io/otel/streamy/auth"

// The telemetry instruments shared by the auth module.
var (
	// Tracer records spans for the auth module.
	Tracer = otel.Tracer(name)
	// Meter records metrics for the auth module.
	Meter = otel.Meter(name)
	// Logger writes structured logs for the auth module.
	Logger = otelslog.NewLogger(name)
)
