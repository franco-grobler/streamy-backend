package analytics

import (
	"go.opentelemetry.io/contrib/bridges/otelslog"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"

	"github.com/franco-grobler/streamy-backend/pkg/telemetry"
)

const name = "go.opentelemetry.io/otel/streamy/analytics"

// The telemetry instruments shared by the analytics module.
var (
	// Tracer records spans for the analytics module.
	Tracer = otel.Tracer(name)
	// Meter records metrics for the analytics module.
	Meter = otel.Meter(name)
	// Logger writes structured logs for the analytics module.
	Logger = otelslog.NewLogger(name)
)

// The metrics docs/design/analytics.md names. Creating an instrument only
// fails for an invalid name, and these are constant, so the errors are
// dropped and the no-op instrument the API returns alongside them is used.
var (
	// IngestRate counts events absorbed, by subject.
	IngestRate metric.Int64Counter
	// IngestLag is occurrence to persistence: the firehose figure.
	IngestLag metric.Float64Histogram
	// IngestBatchSize is rows per ingest flush: how well batching holds up.
	IngestBatchSize metric.Int64Histogram
	// IngestDropped counts events lost: malformed payloads, and beacons
	// refused because the buffer was full. It must be zero.
	IngestDropped metric.Int64Counter
	// RollupDuration is the cost of each rollup stage.
	RollupDuration metric.Float64Histogram
	// RollupLag is how stale a window was when it was rolled up: from its
	// first unrolled event to the rollup.
	RollupLag metric.Float64Histogram
	// LateEvents counts events arriving after their hour was finally rolled
	// up; the next recomputation absorbs them.
	LateEvents metric.Int64Counter
	// QueryDuration is reporting latency, by endpoint and period length.
	QueryDuration metric.Float64Histogram
)

// InitTelemetry points the module's Tracer, Meter and Logger at p, the
// module's own providers, so that its signals carry service.name=analytics in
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
	IngestRate, _ = Meter.Int64Counter("streamy.analytics.ingest.rate",
		metric.WithDescription("Events absorbed, by subject."))
	IngestLag, _ = Meter.Float64Histogram("streamy.analytics.ingest.lag",
		metric.WithUnit("s"),
		metric.WithDescription("Time from an event occurring to its being persisted, by subject."))
	IngestBatchSize, _ = Meter.Int64Histogram("streamy.analytics.ingest.batch_size",
		metric.WithDescription("Rows written per ingest flush."),
		metric.WithExplicitBucketBoundaries(1, 2, 5, 10, 20, 50, 100, 200, 500, 1000, 2000, 5000))
	IngestDropped, _ = Meter.Int64Counter("streamy.analytics.ingest.dropped",
		metric.WithDescription("Events lost to malformed payloads or backpressure; must be zero."))
	RollupDuration, _ = Meter.Float64Histogram("streamy.analytics.rollup.duration",
		metric.WithUnit("s"),
		metric.WithDescription("Time to recompute one rollup window, by stage."))
	RollupLag, _ = Meter.Float64Histogram("streamy.analytics.rollup.lag",
		metric.WithUnit("s"),
		metric.WithDescription("Time a window waited dirty before it was rolled up, by stage."))
	LateEvents, _ = Meter.Int64Counter("streamy.analytics.late_events",
		metric.WithDescription("Events arriving after their window rolled up."))
	QueryDuration, _ = Meter.Float64Histogram("streamy.analytics.query.duration",
		metric.WithUnit("s"),
		metric.WithDescription("Reporting latency, by endpoint and period."))
}
