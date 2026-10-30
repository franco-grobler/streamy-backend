package services_test

import (
	"database/sql"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/franco-grobler/streamy-backend/internal/video/models"
	"github.com/franco-grobler/streamy-backend/internal/video/services"
	"github.com/franco-grobler/streamy-backend/internal/video/videotest"
	"github.com/franco-grobler/streamy-backend/pkg/blob"
	transcodecontract "github.com/franco-grobler/streamy-backend/pkg/contracts/transcode"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/outbox"
)

func get(t *testing.T, e *videotest.Env, id uuid.UUID) *models.Video {
	t.Helper()
	v, err := e.Service.GetVideo(t.Context(), id)
	require.NoError(t, err)
	return v
}

func TestJobLifecycleDrivesState(t *testing.T) {
	e := videotest.New(t)
	_, v := e.Uploaded(t)
	at := func(d time.Duration) *timestamppb.Timestamp { return timestamppb.New(e.Clock.Now().Add(d)) }

	videotest.Apply(
		t,
		e,
		transcodecontract.SubjectJobStarted,
		&transcodecontract.TranscodeJobStarted{
			VideoId: v.ID.String(), Attempt: 1, OccurredAt: at(1 * time.Second),
		},
		e.Service.OnJobStarted,
	)
	got := get(t, e, v.ID)
	assert.Equal(t, models.StatusProcessing, got.Status)
	assert.Equal(t, "leased", got.TranscodeState)

	videotest.Apply(
		t,
		e,
		transcodecontract.SubjectJobProgressed,
		&transcodecontract.TranscodeJobProgressed{
			VideoId:    v.ID.String(),
			State:      transcodecontract.JobState_JOB_STATE_ENCODING,
			Progress:   0.4,
			OccurredAt: at(2 * time.Second),
		},
		e.Service.OnJobProgressed,
	)
	got = get(t, e, v.ID)
	assert.Equal(t, "encoding", got.TranscodeState)
	assert.InDelta(t, 0.4, got.TranscodeProgress, 0.001)

	videotest.Apply(
		t,
		e,
		transcodecontract.SubjectJobCompleted,
		&transcodecontract.TranscodeJobCompleted{
			VideoId: v.ID.String(), DurationSeconds: 120, OccurredAt: at(3 * time.Second),
		},
		e.Service.OnJobCompleted,
	)
	got = get(t, e, v.ID)
	assert.Equal(t, models.StatusReady, got.Status)
	assert.Equal(t, int32(120), got.Duration)
	assert.Equal(t, "completed", got.TranscodeState)
	assert.Empty(
		t,
		e.Events(t, videocontract.SubjectPublished),
		"ready, but nobody asked to publish",
	)
}

// Delivery is unordered: a start or progress report older than the
// completion already applied must not move the video backwards.
func TestStaleTranscodeEventsAreIgnored(t *testing.T) {
	e := videotest.New(t)
	_, v := e.Uploaded(t)
	now := e.Clock.Now()

	videotest.Apply(
		t,
		e,
		transcodecontract.SubjectJobCompleted,
		&transcodecontract.TranscodeJobCompleted{
			VideoId:         v.ID.String(),
			DurationSeconds: 5,
			OccurredAt:      timestamppb.New(now.Add(3 * time.Second)),
		},
		e.Service.OnJobCompleted,
	)
	assert.Equal(t, models.StatusReady, get(t, e, v.ID).Status,
		"completion arriving first passes through processing to ready")

	videotest.Apply(
		t,
		e,
		transcodecontract.SubjectJobStarted,
		&transcodecontract.TranscodeJobStarted{
			VideoId: v.ID.String(), OccurredAt: timestamppb.New(now.Add(time.Second)),
		},
		e.Service.OnJobStarted,
	)
	videotest.Apply(
		t,
		e,
		transcodecontract.SubjectJobProgressed,
		&transcodecontract.TranscodeJobProgressed{
			VideoId:    v.ID.String(),
			Progress:   0.1,
			OccurredAt: timestamppb.New(now.Add(2 * time.Second)),
		},
		e.Service.OnJobProgressed,
	)
	videotest.Apply(t, e, transcodecontract.SubjectJobFailed, &transcodecontract.TranscodeJobFailed{
		VideoId:    v.ID.String(),
		Reason:     "late",
		OccurredAt: timestamppb.New(now.Add(2 * time.Second)),
	}, e.Service.OnJobFailed)

	got := get(t, e, v.ID)
	assert.Equal(t, models.StatusReady, got.Status)
	assert.Equal(t, "completed", got.TranscodeState)
	assert.InDelta(t, 1, got.TranscodeProgress, 0.001, "progress did not move backwards")
	assert.Empty(t, got.FailureReason)
}

func TestProgressBeforeStartEntersProcessing(t *testing.T) {
	e := videotest.New(t)
	_, v := e.Uploaded(t)

	videotest.Apply(
		t,
		e,
		transcodecontract.SubjectJobProgressed,
		&transcodecontract.TranscodeJobProgressed{
			VideoId:  v.ID.String(),
			State:    transcodecontract.JobState_JOB_STATE_PROBING,
			Progress: 7,
		},
		e.Service.OnJobProgressed,
	)

	got := get(t, e, v.ID)
	assert.Equal(t, models.StatusProcessing, got.Status)
	assert.InDelta(t, 1, got.TranscodeProgress, 0.001, "progress is clamped to [0, 1]")
}

func TestJobFailed(t *testing.T) {
	e := videotest.New(t)
	_, v := e.Uploaded(t)

	videotest.Apply(t, e, transcodecontract.SubjectJobFailed, &transcodecontract.TranscodeJobFailed{
		VideoId: v.ID.String(), Reason: "unsupported codec", Attempts: 3,
	}, e.Service.OnJobFailed)

	got := get(t, e, v.ID)
	assert.Equal(t, models.StatusFailed, got.Status, "uploaded may fail directly")
	assert.Equal(t, "unsupported codec", got.FailureReason)
	assert.Equal(t, "failed", got.TranscodeState)

	// A completion for a failed video is a transition the lifecycle refuses;
	// it is dropped rather than retried forever.
	e.Clock.Advance(time.Minute)
	videotest.Apply(
		t,
		e,
		transcodecontract.SubjectJobCompleted,
		&transcodecontract.TranscodeJobCompleted{
			VideoId: v.ID.String(),
		},
		e.Service.OnJobCompleted,
	)
	videotest.Apply(t, e, transcodecontract.SubjectJobFailed, &transcodecontract.TranscodeJobFailed{
		VideoId: v.ID.String(), Reason: "again",
	}, e.Service.OnJobFailed)
	got = get(t, e, v.ID)
	assert.Equal(t, models.StatusFailed, got.Status)
	assert.Equal(t, "unsupported codec", got.FailureReason)
}

// Job events about videos in states they do not apply to, gone, or not
// named at all are acknowledged without effect.
func TestIrrelevantTranscodeEvents(t *testing.T) {
	e := videotest.New(t)
	_, draft, _ := e.Draft(t, 4)

	for _, id := range []string{draft.ID.String(), uuid.NewV7().String(), "not-a-uuid"} {
		videotest.Apply(t, e, transcodecontract.SubjectJobStarted,
			&transcodecontract.TranscodeJobStarted{VideoId: id}, e.Service.OnJobStarted)
		videotest.Apply(t, e, transcodecontract.SubjectJobProgressed,
			&transcodecontract.TranscodeJobProgressed{VideoId: id}, e.Service.OnJobProgressed)
		videotest.Apply(t, e, transcodecontract.SubjectJobCompleted,
			&transcodecontract.TranscodeJobCompleted{VideoId: id}, e.Service.OnJobCompleted)
		videotest.Apply(t, e, transcodecontract.SubjectJobFailed,
			&transcodecontract.TranscodeJobFailed{VideoId: id}, e.Service.OnJobFailed)
	}

	assert.Equal(t, models.StatusUploading, get(t, e, draft.ID).Status)
}

// Through outbox.On, a redelivered event is applied once.
func TestConsumersAreIdempotent(t *testing.T) {
	e := videotest.New(t)
	_, v := e.Ready(t)
	_, err := e.Service.PublishVideo(t.Context(), v.ID, models.PublishRequest{})
	require.NoError(t, err)

	// A second video awaiting publication: one completion must publish it
	// exactly once, however often the event is delivered.
	_, w := e.Uploaded(t)
	_, err = e.Service.PublishVideo(t.Context(), w.ID, models.PublishRequest{})
	require.NoError(t, err)

	handler := outbox.On(
		e.Service.Outbox(),
		e.DB.DB,
		"video.transcode-completed",
		e.Service.OnJobCompleted,
	)
	msg := e.Message(t, transcodecontract.SubjectJobCompleted,
		&transcodecontract.TranscodeJobCompleted{VideoId: w.ID.String(), DurationSeconds: 3})

	for range 3 {
		require.NoError(t, handler(t.Context(), msg))
	}

	assert.Equal(t, models.StatusPublished, get(t, e, w.ID).Status)
	assert.Len(
		t,
		e.Events(t, videocontract.SubjectPublished),
		2,
		"one per video, despite redelivery",
	)
	assert.Equal(t, 1, e.Count(t, `select count(*) from video.processed_events`))
}

func TestProfileDeletedRemovesTheUsersVideos(t *testing.T) {
	e := videotest.New(t)
	owner, published := e.Published(t)
	_, mine, err := e.Service.CreateVideo(
		t.Context(),
		owner,
		models.NewVideo{Title: "draft", SizeBytes: 4},
	)
	require.NoError(t, err)
	_, other := e.Published(t)

	// A video of a channel named in the event but recorded under a
	// different owner id is removed too.
	orphanChannel := uuid.NewV7()
	_, err = e.DB.Exec(`update video.videos set channel_id = $2, owner_id = $3 where id = $1`,
		mine.ID.String(), orphanChannel.String(), uuid.NewV7().String())
	require.NoError(t, err)

	payload := &userscontract.UsersProfileDeleted{
		UserId:     owner.String(),
		ChannelIds: []string{orphanChannel.String(), "junk"},
	}
	handler := outbox.On(
		e.Service.Outbox(),
		e.DB.DB,
		"video.profile-deleted",
		e.Service.OnProfileDeleted,
	)
	msg := e.Message(t, userscontract.SubjectProfileDeleted, payload)
	require.NoError(t, handler(t.Context(), msg))
	require.NoError(t, handler(t.Context(), msg), "a redelivery is a no-op")

	for _, id := range []uuid.UUID{published.ID, mine.ID} {
		_, err := e.Service.GetVideo(t.Context(), id)
		assert.ErrorIs(t, err, models.ErrNotFound)
	}
	assert.Equal(t, other.ID, get(t, e, other.ID).ID, "another user's video stays")
	assert.Len(t, e.Events(t, videocontract.SubjectDeleted), 2)

	// The objects are queued, and the sweep removes them.
	assert.Positive(t, e.Count(t, `select count(*) from video.object_deletions`))
	_, err = e.Service.SweepDeletions(t.Context())
	require.NoError(t, err)
	assert.Zero(t, e.Count(t, `select count(*) from video.object_deletions`))
	_, err = e.Store.Stat(t.Context(), blob.Keys.Source(published.ID.String()))
	assert.ErrorIs(t, err, blob.ErrNotFound)

	// A malformed user id deletes nothing.
	videotest.Apply(t, e, userscontract.SubjectProfileDeleted,
		&userscontract.UsersProfileDeleted{UserId: "junk"}, e.Service.OnProfileDeleted)
	assert.Equal(t, other.ID, get(t, e, other.ID).ID)
}

func TestJobStateName(t *testing.T) {
	assert.Equal(t, "", services.JobStateName(transcodecontract.JobState_JOB_STATE_UNSPECIFIED))
	assert.Equal(
		t,
		"packaging",
		services.JobStateName(transcodecontract.JobState_JOB_STATE_PACKAGING),
	)
}

func TestContractVisibility(t *testing.T) {
	assert.Equal(t, videocontract.Visibility_VISIBILITY_UNLISTED,
		services.ContractVisibility(models.VisibilityUnlisted))
	assert.Equal(
		t,
		videocontract.Visibility_VISIBILITY_UNSPECIFIED,
		services.ContractVisibility("secret"),
	)
}

// A consumer whose database fails returns the error, so the bus redelivers.
func TestConsumersReportDatabaseFailures(t *testing.T) {
	e := videotest.New(t)
	_, v := e.Uploaded(t)

	tx, err := e.DB.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	require.NoError(t, tx.Rollback())

	msg := e.Message(
		t,
		transcodecontract.SubjectJobStarted,
		&transcodecontract.TranscodeJobStarted{},
	)
	rolledBack := func(h func(*sql.Tx) error) { assert.Error(t, h(tx)) }

	rolledBack(func(tx *sql.Tx) error {
		return e.Service.OnJobStarted(t.Context(), tx, msg,
			&transcodecontract.TranscodeJobStarted{VideoId: v.ID.String()})
	})
	rolledBack(func(tx *sql.Tx) error {
		return e.Service.OnProfileDeleted(t.Context(), tx, msg,
			&userscontract.UsersProfileDeleted{UserId: v.OwnerID.String()})
	})
}
