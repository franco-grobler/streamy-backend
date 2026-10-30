package services

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"golang.org/x/sync/errgroup"

	"github.com/franco-grobler/streamy-backend/internal/recommendations"
	"github.com/franco-grobler/streamy-backend/internal/recommendations/models"
)

// Worker runs the offline half: a scheduler that queues each rebuild on its
// interval, and workers that lease queued rebuilds and run them. The lease
// is what lets several replicas share the schedule: whichever leases a job
// runs it, and a job whose worker died is leased again once its lease
// expires.
type Worker struct {
	config  recommendations.Config
	store   models.JobStore
	metrics *Metrics
	logger  *slog.Logger
	now     func() time.Time
	wake    chan struct{}
}

// NewWorker returns the worker.
func NewWorker(
	config recommendations.Config, store models.JobStore, metrics *Metrics, logger *slog.Logger,
	now func() time.Time,
) *Worker {
	return &Worker{
		config: config, store: store, metrics: metrics, logger: logger, now: now,
		wake: make(chan struct{}, 1),
	}
}

// Enqueue queues a rebuild now and wakes a worker. It returns the pending
// job and models.ErrJobActive when one is already queued or running.
func (w *Worker) Enqueue(
	ctx context.Context,
	kind models.JobKind,
	region string,
) (*models.Job, error) {
	if kind == models.JobTrending && region == "" {
		region = w.config.Trending.GlobalRegion
	}
	if kind != models.JobTrending {
		region = ""
	}
	job, err := w.store.EnqueueJob(ctx, kind, region)
	if err == nil {
		select {
		case w.wake <- struct{}{}:
		default:
		}
	}

	return job, err
}

// Run schedules and runs jobs until ctx ends.
func (w *Worker) Run(ctx context.Context) error {
	group, ctx := errgroup.WithContext(ctx)
	schedule := map[models.JobKind]time.Duration{
		models.JobTrending:     w.config.Jobs.TrendingInterval,
		models.JobCovisitation: w.config.Jobs.CovisitationInterval,
		models.JobDecay:        w.config.Jobs.DecayInterval,
	}
	for kind, every := range schedule {
		group.Go(func() error {
			w.schedule(ctx, kind, every)
			return nil
		})
	}
	for range w.config.Jobs.Concurrency {
		group.Go(func() error {
			w.work(ctx)
			return nil
		})
	}

	return group.Wait()
}

// schedule queues kind at once and then on every tick.
func (w *Worker) schedule(ctx context.Context, kind models.JobKind, every time.Duration) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		if _, err := w.Enqueue(ctx, kind, ""); err != nil && !errors.Is(err, models.ErrJobActive) &&
			ctx.Err() == nil {
			w.logger.Warn("could not schedule a rebuild", "job", kind, "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// work leases and runs jobs until ctx ends, sleeping between polls when
// there is nothing to do.
func (w *Worker) work(ctx context.Context) {
	for ctx.Err() == nil {
		ran, err := w.RunOnce(ctx)
		if err != nil && ctx.Err() == nil {
			w.logger.Warn("rebuild worker", "error", err)
		}
		if ran {
			continue
		}
		select {
		case <-ctx.Done():
		case <-w.wake:
		case <-time.After(w.config.Jobs.PollInterval):
		}
	}
}

// RunOnce leases one job and runs it, reporting whether there was one.
func (w *Worker) RunOnce(ctx context.Context) (bool, error) {
	job, err := w.store.LeaseJob(ctx, w.config.Jobs.ID, w.config.Jobs.LeaseDuration)
	if err != nil || job == nil {
		return false, err
	}

	w.metrics.WorkersBusy.Add(ctx, 1)
	defer w.metrics.WorkersBusy.Add(ctx, -1)
	ctx, span := recommendations.Tracer.Start(ctx, "recommendations.job."+string(job.Kind))
	defer span.End()

	started := time.Now()
	rows, runErr := w.run(ctx, job)
	elapsed := time.Since(started).Seconds()
	attrs := metric.WithAttributes(attribute.Bool("failed", runErr != nil))
	switch job.Kind {
	case models.JobTrending:
		w.metrics.TrendingDuration.Record(ctx, elapsed, attrs,
			metric.WithAttributes(attribute.String("region", job.Region)))
	case models.JobCovisitation:
		w.metrics.CovisitationDuration.Record(ctx, elapsed, attrs)
	}
	if runErr != nil {
		w.logger.Warn("rebuild failed", "job", job.Kind, "error", runErr)
	}

	// The outcome is recorded even if ctx ended mid-run.
	finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	return true, w.store.FinishJob(finish, job, rows, runErr)
}

func (w *Worker) run(ctx context.Context, job *models.Job) (int64, error) {
	now := w.now()
	switch job.Kind {
	case models.JobTrending:
		return w.store.RebuildTrending(ctx, job.Region, now)
	case models.JobCovisitation:
		return w.store.RebuildCovisitation(ctx, now)
	case models.JobDecay:
		return w.store.Decay(ctx, now)
	default:
		return 0, fmt.Errorf("unknown job %q", job.Kind)
	}
}
