package engagement

import (
	"go.opentelemetry.io/contrib/bridges/otelslog"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"

	"github.com/franco-grobler/streamy-backend/pkg/telemetry"
)

const name = "go.opentelemetry.io/otel/streamy/engagement"

// The telemetry instruments shared by the engagement module.
var (
	// Tracer records spans for the engagement module.
	Tracer = otel.Tracer(name)
	// Meter records metrics for the engagement module.
	Meter = otel.Meter(name)
	// Logger writes structured logs for the engagement module.
	Logger = otelslog.NewLogger(name)
)

// The metrics docs/design/engagement.md names. Creating an instrument only
// fails for an invalid name, and these are constant, so the errors are dropped
// and the no-op instrument the API returns alongside them is used instead.
var (
	// Ratings counts rating writes, by kind (like, dislike, none) and
	// outcome (changed, unchanged).
	Ratings metric.Int64Counter
	// Subscriptions counts subscriptions created and deleted, by action.
	Subscriptions metric.Int64Counter
	// CounterDrift is the disagreement the last reconciliation found between
	// each counter and its source rows. It should be zero; it is reported,
	// never corrected, so the delivery bug behind it stays visible.
	CounterDrift metric.Int64Gauge
	// DuplicateEvents counts redeliveries the processed-events table dropped,
	// by consumer.
	DuplicateEvents metric.Int64Counter
	// HistoryWriteDuration is the cost of appending to watch history.
	HistoryWriteDuration metric.Float64Histogram
	// SubscriberPageDuration is the cost of one GetSubscriberIDs page.
	SubscriberPageDuration metric.Float64Histogram
)

// InitTelemetry points the module's Tracer, Meter and Logger at p, the
// module's own providers, so that its signals carry service.name=engagement in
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
	Ratings, _ = Meter.Int64Counter("streamy.engagement.ratings",
		metric.WithDescription("Rating writes, by kind and outcome."))
	Subscriptions, _ = Meter.Int64Counter("streamy.engagement.subscriptions",
		metric.WithDescription("Subscriptions created and deleted."))
	CounterDrift, _ = Meter.Int64Gauge("streamy.engagement.counter.drift",
		metric.WithDescription("Reconciliation disagreement, by counter. Should be zero."))
	DuplicateEvents, _ = Meter.Int64Counter("streamy.engagement.duplicate_events",
		metric.WithDescription("Redeliveries caught by the dedupe table."))
	HistoryWriteDuration, _ = Meter.Float64Histogram(
		"streamy.engagement.history.write.duration",
		metric.WithUnit("s"),
		metric.WithDescription("Cost of a watch-history write."))
	SubscriberPageDuration, _ = Meter.Float64Histogram(
		"streamy.engagement.subscriber_page.duration",
		metric.WithUnit("s"),
		metric.WithDescription("Cost of a fan-out page of subscribers."))
}
