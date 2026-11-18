package services

import (
	"go.opentelemetry.io/otel/metric"

	"github.com/franco-grobler/streamy-backend/internal/transcode"
)

// Metrics are the instruments transcode.md lists. queue.depth and
// workers.busy are observed rather than recorded; the pool registers their
// callbacks.
type Metrics struct {
	QueueWait        metric.Float64Histogram
	JobDuration      metric.Float64Histogram
	JobFailures      metric.Int64Counter
	LeaseExpirations metric.Int64Counter
	Attempts         metric.Int64Histogram
	RealtimeFactor   metric.Float64Histogram
	QueueDepth       metric.Int64ObservableGauge
	WorkersBusy      metric.Int64ObservableGauge
}

// NewMetrics creates the instruments on the module's meter.
func NewMetrics() *Metrics {
	m := transcode.Meter
	var mx Metrics

	mx.QueueWait, _ = m.Float64Histogram("streamy.transcode.queue.wait", metric.WithUnit("s"),
		metric.WithDescription("Enqueue to lease: the number that reveals starvation."))
	mx.JobDuration, _ = m.Float64Histogram("streamy.transcode.job.duration", metric.WithUnit("s"),
		metric.WithDescription("Encode pass time per rendition, by profile and source resolution."))
	mx.JobFailures, _ = m.Int64Counter("streamy.transcode.job.failures",
		metric.WithDescription("Failed attempts, by cause."))
	mx.LeaseExpirations, _ = m.Int64Counter("streamy.transcode.lease.expirations",
		metric.WithDescription("Workers that died holding work."))
	mx.Attempts, _ = m.Int64Histogram("streamy.transcode.attempts",
		metric.WithDescription("Attempts per completed job."))
	mx.RealtimeFactor, _ = m.Float64Histogram("streamy.transcode.realtime.factor",
		metric.WithDescription("Encode duration over media duration."))
	mx.QueueDepth, _ = m.Int64ObservableGauge("streamy.transcode.queue.depth",
		metric.WithDescription("Backlog waiting, by profile."))
	mx.WorkersBusy, _ = m.Int64ObservableGauge("streamy.transcode.workers.busy",
		metric.WithDescription("Concurrency actually achieved."))

	return &mx
}
