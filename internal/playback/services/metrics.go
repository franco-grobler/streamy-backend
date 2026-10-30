package services

import (
	"go.opentelemetry.io/otel/metric"

	"github.com/franco-grobler/streamy-backend/internal/playback"
)

// Metrics are the instruments playback.md lists.
type Metrics struct {
	StartupLatency  metric.Float64Histogram
	CacheHits       metric.Int64Counter
	AccessCheck     metric.Float64Histogram
	Heartbeats      metric.Int64Counter
	BatchSize       metric.Int64Histogram
	SessionsActive  metric.Int64UpDownCounter
	RebufferRatio   metric.Float64Histogram
	QualitySwitches metric.Int64Counter
	// LiveDuration, LiveSeeds and LiveClaims cover the live session store.
	LiveDuration metric.Float64Histogram
	LiveSeeds    metric.Int64Counter
	LiveClaims   metric.Int64Histogram
}

// NewMetrics creates the instruments on the module's meter.
func NewMetrics() *Metrics {
	m := playback.Meter
	var mx Metrics

	mx.StartupLatency, _ = m.Float64Histogram(
		"streamy.playback.startup.latency",
		metric.WithUnit("s"),
		metric.WithDescription("Request to playable manifest: the user-visible number."),
	)
	mx.CacheHits, _ = m.Int64Counter(
		"streamy.playback.manifest.cache.hits",
		metric.WithDescription(
			"Rendition and manifest cache lookups, by kind and whether they hit.",
		),
	)
	mx.AccessCheck, _ = m.Float64Histogram(
		"streamy.playback.access.check.duration",
		metric.WithUnit("s"),
		metric.WithDescription("Cost of the uncacheable IsVisibleTo call."),
	)
	mx.Heartbeats, _ = m.Int64Counter("streamy.playback.heartbeats",
		metric.WithDescription("Heartbeats received, by session type."))
	mx.BatchSize, _ = m.Int64Histogram("streamy.playback.heartbeat.batch_size",
		metric.WithDescription("Heartbeats per published message."))
	mx.SessionsActive, _ = m.Int64UpDownCounter("streamy.playback.sessions.active",
		metric.WithDescription(
			"Concurrent viewers: each replica adds the sessions it opens and subtracts those it ends, "+
				"so the sum over replicas is the platform's.",
		))
	mx.RebufferRatio, _ = m.Float64Histogram("streamy.playback.rebuffer.ratio",
		metric.WithDescription("Time spent buffering over session length, per ended session."))
	mx.QualitySwitches, _ = m.Int64Counter("streamy.playback.quality.switches",
		metric.WithDescription("Rendition changes reported by players."))

	mx.LiveDuration, _ = m.Float64Histogram("streamy.playback.live.duration",
		metric.WithUnit("s"),
		metric.WithDescription(
			"Latency of one live session store operation (one Valkey script), by store, op and outcome.",
		),
		metric.WithExplicitBucketBoundaries(
			0.0001, 0.00025, 0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 1,
		))
	mx.LiveSeeds, _ = m.Int64Counter("streamy.playback.live.seeds",
		metric.WithDescription(
			"Heartbeats or ends for a session the live store did not hold, by how seeding it from the "+
				"database went: seeded, raced, ended or missing.",
		))
	mx.LiveClaims, _ = m.Int64Histogram("streamy.playback.live.claims",
		metric.WithDescription("Sessions one flush claimed from the live store."))

	return &mx
}
