package services

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/franco-grobler/streamy-backend/internal/recommendations/models"
)

// jobStore is a fake JobStore with a queue in memory.
type jobStore struct {
	mu       sync.Mutex
	queue    []*models.Job
	finished map[models.JobKind]error
	rows     map[models.JobKind]int64
	ran      []string
	err      error
	runErr   error
}

func newJobStore() *jobStore {
	return &jobStore{finished: map[models.JobKind]error{}, rows: map[models.JobKind]int64{}}
}

func (j *jobStore) EnqueueJob(
	_ context.Context,
	kind models.JobKind,
	region string,
) (*models.Job, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.err != nil {
		return nil, j.err
	}
	for _, q := range j.queue {
		if q.Kind == kind && q.Region == region {
			return q, models.ErrJobActive
		}
	}
	job := &models.Job{ID: uuid.NewV7(), Kind: kind, Region: region, State: "queued"}
	j.queue = append(j.queue, job)

	return job, nil
}

func (j *jobStore) LeaseJob(
	_ context.Context,
	worker string,
	_ time.Duration,
) (*models.Job, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.err != nil {
		return nil, j.err
	}
	if len(j.queue) == 0 {
		return nil, nil
	}
	job := j.queue[0]
	j.queue = j.queue[1:]
	job.State, job.WorkerID = "running", worker

	return job, nil
}

func (j *jobStore) FinishJob(_ context.Context, job *models.Job, rows int64, failure error) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.finished[job.Kind] = failure
	j.rows[job.Kind] = rows

	return nil
}

func (j *jobStore) note(name string) (int64, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.ran = append(j.ran, name)

	return 7, j.runErr
}

func (j *jobStore) RebuildTrending(_ context.Context, region string, _ time.Time) (int64, error) {
	return j.note("trending:" + region)
}

func (j *jobStore) RebuildCovisitation(context.Context, time.Time) (int64, error) {
	return j.note("covisitation")
}

func (j *jobStore) Decay(context.Context, time.Time) (int64, error) { return j.note("decay") }

func TestWorkerRunsEachKind(t *testing.T) {
	store := newJobStore()
	w := NewWorker(testConfig(), store, NewMetrics(), quiet(), fixed(epoch))

	trending, err := w.Enqueue(t.Context(), models.JobTrending, "")
	require.NoError(t, err)
	assert.Equal(t, "ZZ", trending.Region, "the global snapshot by default")
	_, err = w.Enqueue(t.Context(), models.JobTrending, "")
	require.ErrorIs(t, err, models.ErrJobActive)
	cov, err := w.Enqueue(t.Context(), models.JobCovisitation, "GB")
	require.NoError(t, err)
	assert.Empty(t, cov.Region, "only trending is regional")
	_, err = w.Enqueue(t.Context(), models.JobDecay, "")
	require.NoError(t, err)

	for range 3 {
		ran, err := w.RunOnce(t.Context())
		require.NoError(t, err)
		assert.True(t, ran)
	}
	ran, err := w.RunOnce(t.Context())
	require.NoError(t, err)
	assert.False(t, ran, "the queue is empty")

	assert.Equal(t, []string{"trending:ZZ", "covisitation", "decay"}, store.ran)
	assert.Equal(t, int64(7), store.rows[models.JobDecay])
	assert.NoError(t, store.finished[models.JobTrending])
}

func TestWorkerRecordsFailures(t *testing.T) {
	store := newJobStore()
	store.runErr = errors.New("disk full")
	w := NewWorker(testConfig(), store, NewMetrics(), quiet(), fixed(epoch))
	_, err := w.Enqueue(t.Context(), models.JobCovisitation, "")
	require.NoError(t, err)
	ran, err := w.RunOnce(t.Context())
	require.NoError(t, err)
	assert.True(t, ran)
	assert.EqualError(t, store.finished[models.JobCovisitation], "disk full")

	store.queue = append(store.queue, &models.Job{Kind: "bogus"})
	_, err = w.RunOnce(t.Context())
	require.NoError(t, err)
	assert.ErrorContains(t, store.finished["bogus"], "unknown job")

	store.err = errors.New("db down")
	_, err = w.RunOnce(t.Context())
	assert.Error(t, err)
}

func TestWorkerRunSchedulesAndStops(t *testing.T) {
	store := newJobStore()
	cfg := testConfig()
	cfg.Jobs.PollInterval = 5 * time.Millisecond
	cfg.Jobs.TrendingInterval = 10 * time.Millisecond
	w := NewWorker(cfg, store, NewMetrics(), quiet(), fixed(epoch))

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()
	require.Eventually(t, func() bool {
		store.mu.Lock()
		defer store.mu.Unlock()
		kinds := map[string]bool{}
		for _, r := range store.ran {
			kinds[r] = true
		}

		return kinds["trending:ZZ"] && kinds["covisitation"] && kinds["decay"]
	}, 5*time.Second, 5*time.Millisecond, "every job is queued at start and run")
	cancel()
	require.NoError(t, <-done)

	failing := newJobStore()
	failing.err = errors.New("down")
	w = NewWorker(cfg, failing, NewMetrics(), quiet(), fixed(epoch))
	ctx, cancel = context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	assert.NoError(t, w.Run(ctx), "failures are logged, not fatal")
}
