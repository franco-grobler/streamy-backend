package services

import (
	"go.opentelemetry.io/otel/metric"

	"github.com/franco-grobler/streamy-backend/internal/recommendations"
)

// Metrics are the instruments recommendations.md lists.
type Metrics struct {
	RankDuration         metric.Float64Histogram
	CandidatesDuration   metric.Float64Histogram
	CandidatesCount      metric.Int64Histogram
	SuggestDuration      metric.Float64Histogram
	SuggestFallbacks     metric.Int64Counter
	ColdStart            metric.Int64Counter
	SignalsStaleness     metric.Float64Histogram
	TrendingDuration     metric.Float64Histogram
	CovisitationDuration metric.Float64Histogram
	WorkersBusy          metric.Int64UpDownCounter
}

// NewMetrics creates the instruments on the module's meter.
func NewMetrics() *Metrics {
	m := recommendations.Meter
	var mx Metrics

	mx.RankDuration, _ = m.Float64Histogram("streamy.recommendations.rank.duration",
		metric.WithUnit("s"),
		metric.WithDescription("The online scoring pass: local work, in both builds."))
	mx.CandidatesDuration, _ = m.Float64Histogram("streamy.recommendations.candidates.duration",
		metric.WithUnit("s"),
		metric.WithDescription("Candidate generation, by source."))
	mx.CandidatesCount, _ = m.Int64Histogram("streamy.recommendations.candidates.count",
		metric.WithDescription("Candidates a page actually scores, after merging."))
	mx.SuggestDuration, _ = m.Float64Histogram("streamy.recommendations.suggest.duration",
		metric.WithUnit("s"),
		metric.WithDescription("The typeahead reorder."))
	mx.SuggestFallbacks, _ = m.Int64Counter("streamy.recommendations.suggest.fallbacks",
		metric.WithDescription("Suggest calls that ran out of budget and kept the local order."))
	mx.ColdStart, _ = m.Int64Counter("streamy.recommendations.coldstart.rate",
		metric.WithDescription("Ranking requests, by whether the viewer had signals (cold)."))
	mx.SignalsStaleness, _ = m.Float64Histogram("streamy.recommendations.signals.staleness",
		metric.WithUnit("s"),
		metric.WithDescription("Age of an event when it is applied to a viewer model."))
	mx.TrendingDuration, _ = m.Float64Histogram("streamy.recommendations.trending.duration",
		metric.WithUnit("s"),
		metric.WithDescription("Cost of the trending recomputation."))
	mx.CovisitationDuration, _ = m.Float64Histogram(
		"streamy.recommendations.covisitation.duration",
		metric.WithUnit("s"),
		metric.WithDescription("Cost of the co-visitation rebuild."))
	mx.WorkersBusy, _ = m.Int64UpDownCounter("streamy.recommendations.workers.busy",
		metric.WithDescription("Offline jobs running in this process."))

	return &mx
}
