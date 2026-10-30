package module

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/franco-grobler/streamy-backend/internal/transcode"
	"github.com/franco-grobler/streamy-backend/internal/transcode/models"
	"github.com/franco-grobler/streamy-backend/pkg/authn"
	"github.com/franco-grobler/streamy-backend/pkg/bus"
	contract "github.com/franco-grobler/streamy-backend/pkg/contracts/transcode"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/platform"
)

// portJobs answers the two lookups the port makes.
type portJobs struct {
	models.JobStore
	latest, completed *models.Job
	err               error
}

func (p portJobs) Latest(context.Context, uuid.UUID) (*models.Job, error) {
	if p.err != nil {
		return nil, p.err
	}
	if p.latest == nil {
		return nil, models.ErrNotFound
	}

	return p.latest, nil
}

func (p portJobs) LatestCompleted(context.Context, uuid.UUID) (*models.Job, error) {
	if p.err != nil {
		return nil, p.err
	}
	if p.completed == nil {
		return nil, models.ErrNotFound
	}

	return p.completed, nil
}

func TestPortRefusesABadVideoID(t *testing.T) {
	port := NewPort(portJobs{})
	_, err := port.GetJobStatus(
		context.Background(),
		&contract.GetJobStatusRequest{VideoId: "nope"},
	)
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
	_, err = port.GetRenditions(
		context.Background(),
		&contract.GetRenditionsRequest{VideoId: "nope"},
	)
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
}

func TestPortWithoutAJob(t *testing.T) {
	port := NewPort(portJobs{})
	vid := uuid.NewV7().String()

	st, err := port.GetJobStatus(context.Background(), &contract.GetJobStatusRequest{VideoId: vid})
	require.NoError(t, err)
	assert.Nil(t, st.GetJob(), "no job is an empty answer, not an error")

	rs, err := port.GetRenditions(
		context.Background(),
		&contract.GetRenditionsRequest{VideoId: vid},
	)
	require.NoError(t, err)
	assert.Empty(t, rs.GetRenditions())
	assert.Empty(t, rs.GetJobId())
}

func TestPortReportsFailuresAsInternal(t *testing.T) {
	port := NewPort(portJobs{err: errors.New("down")})
	vid := uuid.NewV7().String()

	_, err := port.GetJobStatus(context.Background(), &contract.GetJobStatusRequest{VideoId: vid})
	assert.Equal(t, codes.Internal, status.Code(err))
	_, err = port.GetRenditions(context.Background(), &contract.GetRenditionsRequest{VideoId: vid})
	assert.Equal(t, codes.Internal, status.Code(err))
}

func TestPortMapsAJob(t *testing.T) {
	now := time.Now()
	job := &models.Job{
		ID: uuid.NewV7(), VideoID: uuid.NewV7(), State: models.JobFailed, Attempts: 3,
		Failure: "boom", StartedAt: &now, CompletedAt: &now, Progress: 0.5,
	}
	st, err := NewPort(portJobs{latest: job}).GetJobStatus(context.Background(),
		&contract.GetJobStatusRequest{VideoId: job.VideoID.String()})
	require.NoError(t, err)
	assert.Equal(t, contract.JobState_JOB_STATE_FAILED, st.GetJob().GetState())
	assert.Equal(t, "boom", st.GetJob().GetFailureReason())
	assert.EqualValues(t, 3, st.GetJob().GetAttempts())
	assert.Equal(t, now.Unix(), st.GetJob().GetCompletedAt().AsTime().Unix())
}

func TestNewValidates(t *testing.T) {
	_, err := New(transcode.Config{}, platform.Deps{}, Ports{})
	require.Error(t, err, "an empty ladder")

	_, err = New(testConfig(), platform.Deps{}, Ports{})
	require.Error(t, err, "no infrastructure")
}

func TestVideoDeletedRemovesJobsAndBlocksRedeliveredUploads(t *testing.T) {
	e := newEnv(t, testConfig())
	ctx := context.Background()
	videoID := uuid.NewV7()
	e.upload(t, videoID, "source/x")

	msg, err := bus.NewMessage(ctx, videocontract.SubjectDeleted, &videocontract.VideoDeleted{
		VideoId: videoID.String(), OccurredAt: timestamppb.Now(),
	})
	require.NoError(t, err)
	deliver(t, e, consumerDeleted, e.module.onVideoDeleted, msg)
	deliver(t, e, consumerDeleted, e.module.onVideoDeleted, msg)

	st, err := e.module.Port().
		GetJobStatus(ctx, &contract.GetJobStatusRequest{VideoId: videoID.String()})
	require.NoError(t, err)
	assert.Nil(t, st.GetJob())

	// An upload event that arrives after the deletion starts nothing.
	e.upload(t, videoID, "source/x")
	st, err = e.module.Port().
		GetJobStatus(ctx, &contract.GetJobStatusRequest{VideoId: videoID.String()})
	require.NoError(t, err)
	assert.Nil(t, st.GetJob())
}

func TestConsumersDeadLetterMalformedEvents(t *testing.T) {
	e := newEnv(t, testConfig())
	ctx := context.Background()

	err := e.module.onUploadCompleted(
		ctx,
		nil,
		bus.Message{},
		&videocontract.VideoUploadCompleted{VideoId: "x"},
	)
	require.Error(t, err)
	err = e.module.onVideoDeleted(
		ctx,
		(*sql.Tx)(nil),
		bus.Message{},
		&videocontract.VideoDeleted{VideoId: "x"},
	)
	require.Error(t, err)
}

func TestSubscribeRegisterAndRun(t *testing.T) {
	e := newEnv(t, testConfig())
	assert.Equal(t, "transcode", e.module.Name())
	assert.Equal(t, "transcode", Migrations().Schema)
	require.NoError(t, e.module.Subscribe())

	// The routes are mounted and authenticated.
	e.module.deps.Auth = authn.New(nil, "")
	mux := http.NewServeMux()
	e.module.Register(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/transcode/queue", nil))
	assert.NotEqual(t, http.StatusNotFound, rec.Code)

	// An event published on the bus reaches the consumer, and the relay and
	// workers stop with the context.
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- e.module.Run(ctx) }()

	videoID := uuid.NewV7()
	require.NoError(t, e.module.deps.Bus.Publish(
		ctx,
		videocontract.SubjectUploadCompleted,
		&videocontract.VideoUploadCompleted{
			VideoId:         videoID.String(),
			SourceObjectKey: "source/missing",
		},
	))
	require.Eventually(t, func() bool {
		st, err := e.module.Port().
			GetJobStatus(ctx, &contract.GetJobStatusRequest{VideoId: videoID.String()})
		return err == nil && st.GetJob().GetState() == contract.JobState_JOB_STATE_FAILED
	}, 10*time.Second, 20*time.Millisecond, "the missing source fails the job")

	cancel()
	require.NoError(t, <-done)
}
