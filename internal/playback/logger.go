package playback

import (
	"go.opentelemetry.io/contrib/bridges/otelslog"
	"go.opentelemetry.io/otel"

	"github.com/franco-grobler/streamy-backend/pkg/telemetry"
)

const name = "go.opentelemetry.io/otel/streamy/playback"

// The telemetry instruments shared by the playback module.
var (
	// Tracer records spans for the playback module.
	Tracer = otel.Tracer(name)
	// Meter records metrics for the playback module.
	Meter = otel.Meter(name)
	// Logger writes structured logs for the playback module.
	Logger = otelslog.NewLogger(name)
)

// InitTelemetry points the module's Tracer, Meter and Logger at p, the
// module's own providers, so that its signals carry service.name=playback in
// either build. The module calls it first thing in New, before
// anything takes an instrument. Zero providers leave the globals in place.
func InitTelemetry(p telemetry.Providers) {
	if p.IsZero() {
		return
	}

	p = p.OrGlobal()
	Tracer = p.Tracer.Tracer(name)
	Meter = p.Meter.Meter(name)
	Logger = otelslog.NewLogger(name, otelslog.WithLoggerProvider(p.Logger))
}
