package notifications

import (
	"go.opentelemetry.io/contrib/bridges/otelslog"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"

	"github.com/franco-grobler/streamy-backend/pkg/telemetry"
)

const name = "go.opentelemetry.io/otel/streamy/notifications"

// The telemetry instruments shared by the notifications module.
var (
	// Tracer records spans for the notifications module.
	Tracer = otel.Tracer(name)
	// Meter records metrics for the notifications module.
	Meter = otel.Meter(name)
	// Logger writes structured logs for the notifications module.
	Logger = otelslog.NewLogger(name)
)

// The metrics docs/design/notifications.md names. Creating an instrument only
// fails for an invalid name, and these are constant, so the errors are
// dropped and the no-op instrument the API returns alongside them is used.
var (
	// FanoutDuration is event to last recipient written: against FanoutSize,
	// the module's headline result.
	FanoutDuration metric.Float64Histogram
	// FanoutSize is the recipients written per completed fan-out.
	FanoutSize metric.Int64Histogram
	// FanoutPages is the GetSubscriberIDs calls per completed fan-out: the
	// boundary cost.
	FanoutPages metric.Int64Histogram
	// FanoutResumptions counts jobs picked up after a worker's lease lapsed.
	FanoutResumptions metric.Int64Counter
	// Written counts notifications written, by kind.
	Written metric.Int64Counter
	// Filtered counts notifications suppressed by bell level or preferences,
	// by kind and reason.
	Filtered metric.Int64Counter
	// DeliveryFailures counts push failures, by cause.
	DeliveryFailures metric.Int64Counter
	// InboxReadDuration is the read path: one inbox page, hydration included.
	InboxReadDuration metric.Float64Histogram
)

// InitTelemetry points the module's Tracer, Meter and Logger at p, the
// module's own providers, so that its signals carry service.name=notifications in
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
	FanoutDuration, _ = Meter.Float64Histogram("streamy.notifications.fanout.duration",
		metric.WithUnit("s"),
		metric.WithDescription("Publication to last recipient written, per fan-out."))
	FanoutSize, _ = Meter.Int64Histogram("streamy.notifications.fanout.size",
		metric.WithDescription("Recipients per fan-out."),
		metric.WithExplicitBucketBoundaries(0, 1, 10, 100, 1000, 10000, 100000, 1000000))
	FanoutPages, _ = Meter.Int64Histogram("streamy.notifications.fanout.pages",
		metric.WithDescription("GetSubscriberIDs calls per fan-out."),
		metric.WithExplicitBucketBoundaries(0, 1, 2, 5, 10, 20, 50, 100, 200, 500, 1000))
	FanoutResumptions, _ = Meter.Int64Counter("streamy.notifications.fanout.resumptions",
		metric.WithDescription("Fan-out jobs picked up after a worker died."))
	Written, _ = Meter.Int64Counter("streamy.notifications.written",
		metric.WithDescription("Notifications written, by kind."))
	Filtered, _ = Meter.Int64Counter("streamy.notifications.filtered",
		metric.WithDescription("Notifications suppressed by level or preferences."))
	DeliveryFailures, _ = Meter.Int64Counter("streamy.notifications.delivery.failures",
		metric.WithDescription("Push delivery failures, by cause."))
	InboxReadDuration, _ = Meter.Float64Histogram("streamy.notifications.inbox.read.duration",
		metric.WithUnit("s"),
		metric.WithDescription("Time to serve one inbox page."))
}
