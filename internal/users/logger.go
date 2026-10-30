package users

import (
	"go.opentelemetry.io/contrib/bridges/otelslog"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"

	"github.com/franco-grobler/streamy-backend/pkg/telemetry"
)

const name = "go.opentelemetry.io/otel/streamy/users"

// The telemetry instruments shared by the users module.
var (
	// Tracer records spans for the users module.
	Tracer = otel.Tracer(name)
	// Meter records metrics for the users module.
	Meter = otel.Meter(name)
	// Logger writes structured logs for the users module.
	Logger = otelslog.NewLogger(name)
)

// The metrics docs/design/users.md names. Creating an instrument only fails
// for an invalid name, and these are constant, so the errors are dropped and
// the no-op instrument the API returns alongside them is used instead.
var (
	// Registrations counts registrations by outcome, compensated failures
	// included.
	Registrations metric.Int64Counter
	// Compensations counts rollbacks of a created credential, by outcome and
	// by what triggered them.
	Compensations metric.Int64Counter
	// HydrationBatchSize is the distribution of GetChannels batch sizes. It
	// collapsing towards one means a consumer has started calling per item.
	HydrationBatchSize metric.Int64Histogram
)

// InitTelemetry points the module's Tracer, Meter and Logger at p, the
// module's own providers, so that its signals carry service.name=users in
// either build, and recreates its instruments on the new Meter. The module
// calls it first thing in New, before anything takes an instrument. Zero
// providers leave the globals in place.
func InitTelemetry(p telemetry.Providers) {
	if p.IsZero() {
		return
	}

	p = p.OrGlobal()
	Tracer = p.Tracer.Tracer(name)
	Meter = p.Meter.Meter(name)
	Logger = otelslog.NewLogger(name, otelslog.WithLoggerProvider(p.Logger))

	initInstruments()
}

func init() { initInstruments() }

// initInstruments creates the instruments above on Meter.
func initInstruments() {
	Registrations, _ = Meter.Int64Counter("streamy.users.registrations",
		metric.WithDescription("Registrations, by outcome."))
	Compensations, _ = Meter.Int64Counter("streamy.users.compensations",
		metric.WithDescription("Rollbacks of a credential created in auth."))
	HydrationBatchSize, _ = Meter.Int64Histogram("streamy.users.channel.hydration.batch_size",
		metric.WithDescription("Channels requested per GetChannels call."),
		metric.WithExplicitBucketBoundaries(0, 1, 2, 5, 10, 20, 30, 50, 100, 200, 500))
}
