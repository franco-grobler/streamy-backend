package comments

import (
	"go.opentelemetry.io/contrib/bridges/otelslog"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"

	"github.com/franco-grobler/streamy-backend/pkg/telemetry"
)

const name = "go.opentelemetry.io/otel/streamy/comments"

// The telemetry instruments shared by the comments module.
var (
	// Tracer records spans for the comments module.
	Tracer = otel.Tracer(name)
	// Meter records metrics for the comments module.
	Meter = otel.Meter(name)
	// Logger writes structured logs for the comments module.
	Logger = otelslog.NewLogger(name)
)

// The metrics docs/design/comments.md names. Creating an instrument only fails
// for an invalid name, and these are constant, so the errors are dropped and
// the no-op instrument the API returns alongside them is used instead.
var (
	// Created counts comments written, by outcome: published or held.
	Created metric.Int64Counter
	// ThreadDuration is the cost of rendering a page of a thread, by kind:
	// top-level comments or replies.
	ThreadDuration metric.Float64Histogram
	// HydrationCalls is the number of port calls a page made to hydrate its
	// authors. It should be a small constant; tracking the page size means
	// hydration has regressed to per-item calls.
	HydrationCalls metric.Int64Histogram
	// QueueDepth is the moderation backlog awaiting creators, observed from
	// the queue itself on every collection.
	QueueDepth metric.Int64ObservableGauge
	// ModerationLatency is the time from a comment entering the queue to its
	// decision.
	ModerationLatency metric.Float64Histogram
	// Reports counts reports, by reason.
	Reports metric.Int64Counter
)

// InitTelemetry points the module's Tracer, Meter and Logger at p, the
// module's own providers, so that its signals carry service.name=comments in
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
	Created, _ = Meter.Int64Counter("streamy.comments.created",
		metric.WithDescription("Comments written, by outcome."))
	ThreadDuration, _ = Meter.Float64Histogram("streamy.comments.thread.duration",
		metric.WithUnit("s"),
		metric.WithDescription("Cost of rendering a thread page."))
	HydrationCalls, _ = Meter.Int64Histogram("streamy.comments.thread.hydration.calls",
		metric.WithDescription("Port calls per thread page. Should be a constant."),
		metric.WithExplicitBucketBoundaries(0, 1, 2, 3, 5, 10, 20, 50))
	QueueDepth, _ = Meter.Int64ObservableGauge("streamy.comments.moderation.queue.depth",
		metric.WithDescription("Comments awaiting a moderation decision."))
	ModerationLatency, _ = Meter.Float64Histogram("streamy.comments.moderation.latency",
		metric.WithUnit("s"),
		metric.WithDescription("Held or reported to decided."))
	Reports, _ = Meter.Int64Counter("streamy.comments.reports",
		metric.WithDescription("Reports, by reason."))
}
