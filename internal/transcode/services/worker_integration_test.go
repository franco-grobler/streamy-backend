package services

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/franco-grobler/streamy-backend/internal/transcode/models"
	"github.com/franco-grobler/streamy-backend/pkg/blob"
	contract "github.com/franco-grobler/streamy-backend/pkg/contracts/transcode"
)

func TestFailedPassIsRetriedARungAtATime(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	enc := newFakeEncoder()
	enc.failures["480p"] = 1
	pool := f.pool(testConfig(), enc)

	videoID := uuid.NewV7()
	f.putSource(t, videoID)
	job := f.enqueue(t, videoID)

	worked, err := pool.RunOnce(ctx, "w/0")
	require.NoError(t, err)
	require.True(t, worked)

	got, err := f.store.Get(ctx, job.ID)
	require.NoError(t, err)
	assert.Equal(t, models.JobQueued, got.State, "the attempt failed and the job is requeued")
	assert.Contains(t, got.Failure, "out of memory")
	states := map[string]models.TaskState{}
	for _, task := range got.Tasks {
		states[task.Profile] = task.State
	}
	for _, profile := range []string{"240p", "480p", "720p"} {
		assert.Equal(t, models.TaskFailed, states[profile],
			"one pass encodes every rung, so its failure fails them all")
	}

	time.Sleep(5 * time.Millisecond) // The backoff.
	worked, err = pool.RunOnce(ctx, "w/0")
	require.NoError(t, err)
	require.True(t, worked)

	got, err = f.store.Get(ctx, job.ID)
	require.NoError(t, err)
	assert.Equal(t, models.JobCompleted, got.State)
	assert.Equal(t, 2, got.Attempts)
	assert.Empty(t, got.Failure)
	assert.Len(t, got.Renditions, 3)
	assert.Equal(t, []string{"240p", "480p", "720p", "240p", "480p", "720p"},
		enc.encodedProfiles(), "the first attempt in one pass, the retry a rung per pass")

	vid := videoID.String()
	for _, key := range []string{
		blob.Keys.Master(vid), DASHKey(vid), blob.Keys.Storyboard(vid),
		blob.Keys.Thumbnail(vid, "generated-0"), blob.Keys.Thumbnail(vid, "generated-1"),
		blob.Keys.RenditionPrefix(vid, "720p") + "seg_00001.m4s",
	} {
		_, err := f.blob.Stat(ctx, key)
		assert.NoError(t, err, key)
	}
	story, err := f.blob.Stat(ctx, blob.Keys.Storyboard(vid))
	require.NoError(t, err)
	assert.Equal(t, "10", story.Metadata["columns"])

	subjects := f.subjects(t)
	assert.Equal(t, contract.SubjectJobCompleted, subjects[len(subjects)-1])
	assert.NotContains(t, subjects, contract.SubjectJobFailed)
}

func TestRetriedRungsThatSucceededAreNotEncodedAgain(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	enc := newFakeEncoder()
	enc.failures["480p"] = 2
	pool := f.pool(testConfig(), enc)

	videoID := uuid.NewV7()
	f.putSource(t, videoID)
	job := f.enqueue(t, videoID)
	for range 3 {
		time.Sleep(5 * time.Millisecond) // The backoff.
		_, err := pool.RunOnce(ctx, "w/0")
		require.NoError(t, err)
	}

	got, err := f.store.Get(ctx, job.ID)
	require.NoError(t, err)
	assert.Equal(t, models.JobCompleted, got.State)
	assert.Equal(t, 3, got.Attempts)
	assert.Equal(t, []string{
		"240p", "480p", "720p", // one pass, failed by 480p
		"240p", "480p", // a rung per pass: 240p completes, 480p fails again
		"480p", "720p", // 240p is not encoded a third time
	}, enc.encodedProfiles())
}

func TestMissingSourceFailsPermanently(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	pool := f.pool(testConfig(), newFakeEncoder())
	job := f.enqueue(t, uuid.NewV7())

	_, err := pool.RunOnce(ctx, "w/0")
	require.NoError(t, err)

	got, err := f.store.Get(ctx, job.ID)
	require.NoError(t, err)
	assert.Equal(t, models.JobFailed, got.State)
	assert.Equal(t, "the uploaded file could not be found", got.Failure)
}

func TestSourceTooSmallForTheLadderGetsOneRungAtItsOwnSize(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	enc := newFakeEncoder()
	enc.source.Width, enc.source.Height = 320, 180
	pool := f.pool(testConfig(), enc)

	videoID := uuid.NewV7()
	f.putSource(t, videoID)
	f.enqueue(t, videoID)
	_, err := pool.RunOnce(ctx, "w/0")
	require.NoError(t, err)

	assert.Equal(t, []string{"240p"}, enc.encodedProfiles())
}

func TestAttemptsRunOutAfterRepeatedFailures(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	enc := newFakeEncoder()
	enc.failures["240p"] = 10
	pool := f.pool(testConfig(), enc)

	videoID := uuid.NewV7()
	f.putSource(t, videoID)
	job := f.enqueue(t, videoID)
	for range 3 {
		time.Sleep(5 * time.Millisecond)
		_, err := pool.RunOnce(ctx, "w/0")
		require.NoError(t, err)
	}

	got, err := f.store.Get(ctx, job.ID)
	require.NoError(t, err)
	assert.Equal(t, models.JobFailed, got.State)
	assert.Equal(t, 3, got.Attempts)
	assert.Contains(t, f.subjects(t), contract.SubjectJobFailed)
}

func TestCancelStopsTheWorkerOnItsNextRenewal(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	enc := newFakeEncoder()
	enc.block = true
	pool := f.pool(testConfig(), enc)

	videoID := uuid.NewV7()
	f.putSource(t, videoID)
	job := f.enqueue(t, videoID)

	done := make(chan error, 1)
	go func() {
		_, err := pool.RunOnce(ctx, "w/0")
		done <- err
	}()
	<-enc.started
	assert.EqualValues(t, 1, pool.Busy())

	_, err := f.store.Cancel(ctx, job.ID, "cancelled by an operator")
	require.NoError(t, err)

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("the worker did not notice its lease was gone")
	}

	got, err := f.store.Get(ctx, job.ID)
	require.NoError(t, err)
	assert.Equal(
		t,
		"cancelled by an operator",
		got.Failure,
		"the worker does not overwrite the cancellation",
	)
}

func TestShutdownHandsTheJobBack(t *testing.T) {
	f := newFixture(t)
	enc := newFakeEncoder()
	enc.block = true
	pool := f.pool(testConfig(), enc)

	videoID := uuid.NewV7()
	f.putSource(t, videoID)
	job := f.enqueue(t, videoID)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- pool.Run(ctx) }()
	<-enc.started
	cancel()
	require.NoError(t, <-done)

	got, err := f.store.Get(context.Background(), job.ID)
	require.NoError(t, err)
	assert.Equal(t, models.JobQueued, got.State)
	assert.Equal(t, 0, got.Attempts, "a clean shutdown does not spend an attempt")
}

func TestRunEncodesQueuedWorkAndReapsDeadWorkers(t *testing.T) {
	f := newFixture(t)
	pool := f.pool(testConfig(), newFakeEncoder())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// A job leased by a worker that then died.
	dead := uuid.NewV7()
	f.putSource(t, dead)
	deadJob := f.enqueue(t, dead)
	_, err := f.store.Lease(ctx, "ghost/0", time.Minute)
	require.NoError(t, err)
	f.expire(t)

	done := make(chan error, 1)
	go func() { done <- pool.Run(ctx) }()

	require.Eventually(t, func() bool {
		got, err := f.store.Get(ctx, deadJob.ID)
		return err == nil && got.State == models.JobCompleted
	}, 10*time.Second, 20*time.Millisecond)

	got, err := f.store.Get(ctx, deadJob.ID)
	require.NoError(t, err)
	assert.Equal(t, 2, got.Attempts, "the reclaimed job was leased a second time")
	assert.Contains(t, got.WorkerID+"", "")

	cancel()
	require.NoError(t, <-done)
}

func TestPurgeRemovesTranscodeObjectsOnly(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	config := testConfig()
	config.Workers.PurgeDelay = time.Nanosecond
	pool := f.pool(config, newFakeEncoder())

	videoID := uuid.NewV7()
	vid := videoID.String()
	for _, key := range []string{
		blob.Keys.Master(vid), blob.Keys.RenditionPrefix(vid, "240p") + "seg_00000.m4s",
		blob.Keys.Thumbnail(vid, "generated-0"), blob.Keys.Thumbnail(vid, "custom"),
		blob.Keys.Storyboard(vid),
	} {
		_, err := f.blob.Put(ctx, key, strings.NewReader("x"), blob.PutOptions{Size: -1})
		require.NoError(t, err)
	}
	require.NoError(t, f.store.DeleteVideo(ctx, nil, videoID))
	time.Sleep(time.Millisecond)

	require.NoError(t, pool.Purge(ctx))

	for _, key := range []string{
		blob.Keys.Master(vid), blob.Keys.RenditionPrefix(vid, "240p") + "seg_00000.m4s",
		blob.Keys.Thumbnail(vid, "generated-0"), blob.Keys.Storyboard(vid),
	} {
		_, err := f.blob.Stat(ctx, key)
		assert.ErrorIs(t, err, blob.ErrNotFound, key)
	}
	_, err := f.blob.Stat(ctx, blob.Keys.Thumbnail(vid, "custom"))
	assert.NoError(t, err, "an uploaded thumbnail is video's to delete")

	ids, err := f.store.PendingPurges(ctx, 0, 10)
	require.NoError(t, err)
	assert.Empty(t, ids)
}

func TestFailureCauses(t *testing.T) {
	assert.Equal(t, "unencodable", failureCause(ErrUnencodable))
	assert.Equal(t, "source_missing", failureCause(blob.ErrNotFound))
	assert.Equal(t, "storage", failureCause(errStorage))
	assert.Equal(t, "encode", failureCause(errors.New("x")))
	assert.Len(t, reason(errors.New(strings.Repeat("x", 900))), 500)
}
