package services

import (
	"go.opentelemetry.io/otel/metric"

	"github.com/franco-grobler/streamy-backend/internal/feed"
)

// Metrics are the instruments feed.md lists, plus the platform-wide
// degradation counter telemetry.md asks every degraded response to bump.
type Metrics struct {
	BuildDuration     metric.Float64Histogram
	RankingDuration   metric.Float64Histogram
	HydrationDuration metric.Float64Histogram
	HydrationCalls    metric.Int64Histogram
	BatchSize         metric.Int64Histogram
	Degraded          metric.Int64Counter
	PlatformDegraded  metric.Int64Counter
	CacheHits         metric.Int64Counter
}

// NewMetrics creates the instruments on the module's meter.
func NewMetrics() *Metrics {
	m := feed.Meter
	var mx Metrics

	mx.BuildDuration, _ = m.Float64Histogram("streamy.feed.build.duration",
		metric.WithUnit("s"),
		metric.WithDescription("Total cost of a page, by feed type: the headline figure."))
	mx.RankingDuration, _ = m.Float64Histogram("streamy.feed.ranking.duration",
		metric.WithUnit("s"),
		metric.WithDescription("The Recommend call, as feed sees it."))
	mx.HydrationDuration, _ = m.Float64Histogram("streamy.feed.hydration.duration",
		metric.WithUnit("s"),
		metric.WithDescription("The hydration fan-out behind the ranking."))
	mx.HydrationCalls, _ = m.Int64Histogram(
		"streamy.feed.hydration.calls",
		metric.WithDescription(
			"Hydration calls per page; must stay constant whatever the page size.",
		),
	)
	mx.BatchSize, _ = m.Int64Histogram("streamy.feed.hydration.batch_size",
		metric.WithDescription("Identifiers per hydration call, by port."))
	mx.Degraded, _ = m.Int64Counter("streamy.feed.degraded.responses",
		metric.WithDescription("Pages served without a provider's data, by failed provider."))
	mx.PlatformDegraded, _ = m.Int64Counter("streamy.degraded.responses",
		metric.WithDescription("Responses served without optional data, by module and provider."))
	mx.CacheHits, _ = m.Int64Counter("streamy.feed.cache.hits",
		metric.WithDescription("Page cache lookups, by use and whether they hit."))

	return &mx
}
