package services

import (
	"context"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/franco-grobler/streamy-backend/internal/transcode/models"
	contract "github.com/franco-grobler/streamy-backend/pkg/contracts/transcode"
)

func TestEnqueueIsIdempotentOnVideo(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	videoID := uuid.NewV7()
	first := f.enqueue(t, videoID)

	again, created, err := f.store.Enqueue(
		ctx,
		nil,
		models.NewJob{VideoID: videoID, SourceKey: "x", MaxAttempts: 3},
	)
	require.NoError(t, err)
	assert.False(t, created)
	assert.Equal(t, first.ID, again.ID)

	// Force cannot add a second live job either.
	forced, created, err := f.store.Enqueue(ctx, nil, models.NewJob{
		VideoID: videoID, SourceKey: "x", MaxAttempts: 3, Force: true,
	})
	require.NoError(t, err)
	assert.False(t, created)
	assert.Equal(t, first.ID, forced.ID)

	// Once the job has finished, force reruns it and plain enqueue does not.
	_, err = f.store.Cancel(ctx, first.ID, "stop")
	require.NoError(t, err)
	plain, created, err := f.store.Enqueue(
		ctx,
		nil,
		models.NewJob{VideoID: videoID, SourceKey: "x", MaxAttempts: 3},
	)
	require.NoError(t, err)
	assert.False(t, created)
	assert.Equal(t, first.ID, plain.ID)

	rerun, created, err := f.store.Enqueue(ctx, nil, models.NewJob{
		VideoID: videoID, SourceKey: "x", MaxAttempts: 3, Force: true,
	})
	require.NoError(t, err)
	assert.True(t, created)
	assert.NotEqual(t, first.ID, rerun.ID)

	latest, err := f.store.Latest(ctx, videoID)
	require.NoError(t, err)
	assert.Equal(t, rerun.ID, latest.ID)
}

func TestConcurrentEnqueueCreatesOneJob(t *testing.T) {
	f := newFixture(t)
	videoID := uuid.NewV7()

	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		created int
	)
	for range 4 {
		wg.Go(func() {
			_, ok, err := f.store.Enqueue(context.Background(), nil, models.NewJob{
				VideoID: videoID, SourceKey: "x", MaxAttempts: 3,
			})
			assert.NoError(t, err)
			if ok {
				mu.Lock()
				created++
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	assert.Equal(t, 1, created)
}

func TestLeaseSharesTheQueueBetweenWorkers(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	for range 3 {
		f.enqueue(t, uuid.NewV7())
	}

	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		seen = map[uuid.UUID]string{}
	)
	for w := range 3 {
		wg.Go(func() {
			job, err := f.store.Lease(ctx, "w"+string(rune('0'+w)), time.Minute)
			assert.NoError(t, err)
			if job != nil {
				mu.Lock()
				seen[job.ID] = job.WorkerID
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	assert.Len(t, seen, 3, "SKIP LOCKED hands each worker a different job")

	none, err := f.store.Lease(ctx, "late", time.Minute)
	require.NoError(t, err)
	assert.Nil(t, none)

	q, err := f.store.Queue(ctx, 10)
	require.NoError(t, err)
	assert.EqualValues(t, 0, q.Depth)
	assert.EqualValues(t, 3, q.InFlight)
	assert.Len(t, q.Jobs, 3)
	assert.Nil(t, q.OldestQueuedAt)

	assert.Equal(t, []string{
		contract.SubjectJobStarted, contract.SubjectJobStarted, contract.SubjectJobStarted,
	}, f.subjects(t))
}

func TestExpiredLeaseIsReclaimedUntilAttemptsRunOut(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	job := f.enqueue(t, uuid.NewV7())

	for attempt := 1; attempt <= 3; attempt++ {
		leased, err := f.store.Lease(ctx, "w", time.Minute)
		require.NoError(t, err)
		require.NotNil(t, leased, "attempt %d", attempt)
		assert.Equal(t, attempt, leased.Attempts)

		// Nothing has expired yet.
		expired, err := f.store.Reap(ctx)
		require.NoError(t, err)
		assert.Empty(t, expired)

		f.expire(t)
		expired, err = f.store.Reap(ctx)
		require.NoError(t, err)
		require.Len(t, expired, 1)
		assert.Equal(t, attempt < 3, expired[0].Requeued)

		// The dead worker's lease is gone.
		err = f.store.Renew(
			ctx,
			models.Lease{JobID: job.ID, WorkerID: "w", Attempt: attempt},
			time.Minute,
		)
		assert.ErrorIs(t, err, models.ErrLeaseLost)
	}

	got, err := f.store.Get(ctx, job.ID)
	require.NoError(t, err)
	assert.Equal(t, models.JobFailed, got.State)
	assert.Contains(t, got.Failure, "3 attempts")
	assert.Contains(t, f.subjects(t), contract.SubjectJobFailed)
}

func TestLeaseGuardsWrites(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	job := f.enqueue(t, uuid.NewV7())
	leased, err := f.store.Lease(ctx, "w", time.Minute)
	require.NoError(t, err)

	good := models.Lease{JobID: job.ID, WorkerID: "w", Attempt: leased.Attempts}
	stale := models.Lease{JobID: job.ID, WorkerID: "w", Attempt: leased.Attempts + 1}
	other := models.Lease{JobID: job.ID, WorkerID: "x", Attempt: leased.Attempts}

	require.NoError(t, f.store.Renew(ctx, good, time.Minute))
	for _, l := range []models.Lease{stale, other} {
		assert.ErrorIs(t, f.store.Renew(ctx, l, time.Minute), models.ErrLeaseLost)
		assert.ErrorIs(t, f.store.SetState(ctx, l, models.JobProbing, 0), models.ErrLeaseLost)
		assert.ErrorIs(
			t,
			f.store.Progress(ctx, l, models.JobEncoding, 0.5, true),
			models.ErrLeaseLost,
		)
		_, err := f.store.SetProbe(ctx, l, models.MediaProbe{}, nil)
		assert.ErrorIs(t, err, models.ErrLeaseLost)
		assert.ErrorIs(t, f.store.StartTask(ctx, l, uuid.NewV7()), models.ErrLeaseLost)
		assert.ErrorIs(
			t,
			f.store.CompleteTask(ctx, l, uuid.NewV7(), models.Rendition{}),
			models.ErrLeaseLost,
		)
		assert.ErrorIs(t, f.store.FailTask(ctx, l, uuid.NewV7(), "x"), models.ErrLeaseLost)
		assert.ErrorIs(t, f.store.Complete(ctx, l, "a", "b"), models.ErrLeaseLost)
		_, err = f.store.Fail(ctx, l, "x", false, 0)
		assert.ErrorIs(t, err, models.ErrLeaseLost)
		assert.ErrorIs(t, f.store.Release(ctx, l), models.ErrLeaseLost)
	}

	// Release hands the job back without spending the attempt.
	require.NoError(t, f.store.Release(ctx, good))
	got, err := f.store.Get(ctx, job.ID)
	require.NoError(t, err)
	assert.Equal(t, models.JobQueued, got.State)
	assert.Equal(t, 0, got.Attempts)
}

func TestFailRequeuesWithBackoffThenFails(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	job := f.enqueue(t, uuid.NewV7())

	leased, err := f.store.Lease(ctx, "w", time.Minute)
	require.NoError(t, err)
	out, err := f.store.Fail(
		ctx,
		models.Lease{JobID: job.ID, WorkerID: "w", Attempt: leased.Attempts},
		"boom",
		false,
		time.Hour,
	)
	require.NoError(t, err)
	assert.True(t, out.Requeued)

	// Backing off: not leasable yet.
	none, err := f.store.Lease(ctx, "w", time.Minute)
	require.NoError(t, err)
	assert.Nil(t, none)

	depth, err := f.store.DepthByProfile(ctx)
	require.NoError(t, err)
	assert.Equal(t, map[string]int64{"240p": 1, "480p": 1, "720p": 1}, depth)

	f.db.MustExec(t, `update transcode.jobs set not_before = now()`)
	leased, err = f.store.Lease(ctx, "w", time.Minute)
	require.NoError(t, err)
	require.NotNil(t, leased)
	out, err = f.store.Fail(
		ctx,
		models.Lease{JobID: job.ID, WorkerID: "w", Attempt: leased.Attempts},
		"unencodable",
		true,
		0,
	)
	require.NoError(t, err)
	assert.False(t, out.Requeued)
	assert.Equal(t, 2, out.Attempts)

	got, err := f.store.Get(ctx, job.ID)
	require.NoError(t, err)
	assert.Equal(t, models.JobFailed, got.State)
	assert.Equal(t, "unencodable", got.Failure)
}

func TestCancel(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	_, err := f.store.Cancel(ctx, uuid.NewV7(), "x")
	require.ErrorIs(t, err, models.ErrNotFound)

	job := f.enqueue(t, uuid.NewV7())
	cancelled, err := f.store.Cancel(ctx, job.ID, "cancelled by an operator")
	require.NoError(t, err)
	assert.Equal(t, models.JobFailed, cancelled.State)
	assert.Equal(t, "cancelled by an operator", cancelled.Failure)
	assert.NotNil(t, cancelled.CompletedAt)

	_, err = f.store.Cancel(ctx, job.ID, "again")
	require.ErrorIs(t, err, models.ErrFinished)
	assert.Equal(t, []string{contract.SubjectJobFailed}, f.subjects(t))
}

func TestDeletedVideoRefusesJobsAndIsPurged(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	videoID := uuid.NewV7()
	f.enqueue(t, videoID)

	require.NoError(t, f.store.DeleteVideo(ctx, nil, videoID))
	require.NoError(t, f.store.DeleteVideo(ctx, nil, videoID), "deleting twice converges")
	_, err := f.store.Latest(ctx, videoID)
	require.ErrorIs(t, err, models.ErrNotFound)

	_, _, err = f.store.Enqueue(
		ctx,
		nil,
		models.NewJob{VideoID: videoID, SourceKey: "x", MaxAttempts: 3},
	)
	require.ErrorIs(t, err, models.ErrVideoDeleted)

	// Not due until the delay has passed.
	ids, err := f.store.PendingPurges(ctx, time.Hour, 10)
	require.NoError(t, err)
	assert.Empty(t, ids)
	ids, err = f.store.PendingPurges(ctx, 0, 10)
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{videoID}, ids)

	require.NoError(t, f.store.MarkPurged(ctx, videoID))
	ids, err = f.store.PendingPurges(ctx, 0, 10)
	require.NoError(t, err)
	assert.Empty(t, ids)
}

func TestLookupsOfMissingJobs(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	_, err := f.store.Get(ctx, uuid.NewV7())
	require.ErrorIs(t, err, models.ErrNotFound)
	_, err = f.store.LatestCompleted(ctx, uuid.NewV7())
	require.ErrorIs(t, err, models.ErrNotFound)

	q, err := f.store.Queue(ctx, 10)
	require.NoError(t, err)
	assert.Zero(t, q.Depth)
}
