package api

import (
	"context"
	"errors"
	"fmt"
	"uuid"

	"github.com/franco-grobler/go-api-gen/runtime/apierr"
	"github.com/franco-grobler/go-api-gen/runtime/optional"

	"github.com/franco-grobler/streamy-backend/internal/transcode"
	"github.com/franco-grobler/streamy-backend/internal/transcode/models"
	"github.com/franco-grobler/streamy-backend/pkg/authn"
	"github.com/franco-grobler/streamy-backend/pkg/blob"
	"github.com/franco-grobler/streamy-backend/pkg/schemas"
)

// inFlightLimit bounds the jobs GET /transcode/queue lists.
const inFlightLimit = 100

// Service implements Handler: status and operator intervention. The work
// itself arrives as streamy.video.upload.completed, not through here.
type Service struct {
	config transcode.Config
	jobs   models.JobStore
	blob   blob.Store
	// busy reports this process's busy workers; nil when it runs none.
	busy func() int64
	// wake prompts the local workers after an enqueue.
	wake func()
}

var _ Handler = (*Service)(nil)

// NewService returns the handler. busy and wake may be nil.
func NewService(
	config transcode.Config,
	jobs models.JobStore,
	store blob.Store,
	busy func() int64,
	wake func(),
) *Service {
	if wake == nil {
		wake = func() {}
	}

	return &Service{config: config, jobs: jobs, blob: store, busy: busy, wake: wake}
}

// operator returns the 401 or 403 for a caller who is not an operator.
// Operators are named in configuration: auth mints claims and does not
// interpret them.
func (s *Service) operator(ctx context.Context) error {
	caller, err := authn.Require(ctx)
	if err != nil {
		return err
	}
	if !s.config.IsOperator(caller.UserID) {
		return apierr.Forbidden("this endpoint is for operators")
	}

	return nil
}

// CreateJob implements Handler.
func (s *Service) CreateJob(ctx context.Context, req CreateJobRequest) (*CreateJobResponse, error) {
	if err := s.operator(ctx); err != nil {
		return nil, err
	}

	body := req.Body
	profiles := s.config.ProfileNames()
	if requested, ok := body.Profiles.Get(); ok && len(requested) > 0 {
		for i, name := range requested {
			if _, ok := s.config.Profile(name); !ok {
				return nil, apierr.Validation().Field("body", "profiles", i).
					Fail("enum", fmt.Sprintf("%q is not a rung of the ladder", name))
			}
		}
		profiles = requested
	}

	// Default to the source recorded against the video's last job, and
	// failing that to where video writes every upload.
	key := blob.Keys.Source(body.VideoID.String())
	var channel *uuid.UUID
	if latest, err := s.jobs.Latest(ctx, body.VideoID); err == nil {
		key, channel = latest.SourceKey, latest.ChannelID
	} else if !errors.Is(err, models.ErrNotFound) {
		return nil, err
	}
	if k, ok := body.ObjectKey.Get(); ok && k != "" {
		key = k
	}

	if _, err := s.blob.Stat(ctx, key); err != nil {
		if errors.Is(err, blob.ErrNotFound) {
			return nil, apierr.NotFound("source object", key)
		}

		return nil, err
	}

	job, created, err := s.jobs.Enqueue(ctx, nil, models.NewJob{
		VideoID:     body.VideoID,
		ChannelID:   channel,
		SourceKey:   key,
		Profiles:    profiles,
		MaxAttempts: s.config.Workers.MaxAttempts,
		Force:       body.Force.Or(false),
	})
	if errors.Is(err, models.ErrVideoDeleted) {
		return nil, apierr.NotFound("video", body.VideoID)
	}
	if err != nil {
		return nil, err
	}
	if created {
		s.wake()
	}

	return s.detail(ctx, job.ID)
}

// GetJob implements Handler.
//
// The design names the owner as well as operators. transcode consumes no
// port and holds no record of who owns a channel, so it cannot establish
// ownership; creators read status through video's /videos/{id}/transcode,
// and this endpoint answers operators only.
func (s *Service) GetJob(ctx context.Context, req GetJobRequest) (*CreateJobResponse, error) {
	if err := s.operator(ctx); err != nil {
		return nil, err
	}

	return s.detail(ctx, req.Path.ID)
}

// CancelJob implements Handler.
func (s *Service) CancelJob(ctx context.Context, req CancelJobRequest) (*CreateJobResponse, error) {
	if err := s.operator(ctx); err != nil {
		return nil, err
	}

	job, err := s.jobs.Cancel(ctx, req.Path.ID, "cancelled by an operator")
	switch {
	case errors.Is(err, models.ErrNotFound):
		return nil, apierr.NotFound("job", req.Path.ID)
	case errors.Is(err, models.ErrFinished):
		return nil, apierr.Conflict("the job has already completed or failed")
	case err != nil:
		return nil, err
	}

	return JobResponse(job), nil
}

// GetQueue implements Handler.
func (s *Service) GetQueue(ctx context.Context, _ GetQueueRequest) (*GetQueueResponse, error) {
	if err := s.operator(ctx); err != nil {
		return nil, err
	}

	q, err := s.jobs.Queue(ctx, inFlightLimit)
	if err != nil {
		return nil, err
	}

	resp := &GetQueueResponse{
		Depth:          q.Depth,
		InFlight:       q.InFlight,
		OldestQueuedAt: optional.FromPtr(q.OldestQueuedAt),
	}
	if s.busy != nil {
		// This process's workers; replicas each report their own.
		resp.WorkersBusy = optional.Some(int32(s.busy())) //nolint:gosec // Bounded by concurrency.
	}
	jobs := make([]CreateJobResponse, len(q.Jobs))
	for i := range q.Jobs {
		jobs[i] = *JobResponse(&q.Jobs[i])
	}
	resp.Jobs = optional.Some(jobs)

	return resp, nil
}

func (s *Service) detail(ctx context.Context, id uuid.UUID) (*CreateJobResponse, error) {
	job, err := s.jobs.Get(ctx, id)
	if errors.Is(err, models.ErrNotFound) {
		return nil, apierr.NotFound("job", id)
	}
	if err != nil {
		return nil, err
	}

	return JobResponse(job), nil
}

// JobResponse renders a job.
func JobResponse(j *models.Job) *CreateJobResponse {
	resp := &CreateJobResponse{
		TimeStampedModel: schemas.TimeStampedModel{
			Model:     schemas.Model{ID: j.ID},
			CreatedAt: j.CreatedAt,
			UpdatedAt: j.UpdatedAt,
		},
		VideoID:        j.VideoID,
		State:          CreateJobResponseState(j.State),
		Progress:       optional.Some(j.Progress),
		Attempts:       int32(j.Attempts), //nolint:gosec // Bounded by max_attempts.
		LeaseExpiresAt: optional.FromPtr(j.LeaseExpiry),
		StartedAt:      optional.FromPtr(j.StartedAt),
		CompletedAt:    optional.FromPtr(j.CompletedAt),
	}
	if j.WorkerID != "" {
		resp.WorkerID = optional.Some(j.WorkerID)
	}
	if j.Failure != "" {
		resp.FailureReason = optional.Some(j.Failure)
	}
	if p := j.Probe; p != nil {
		probe := CreateJobResponseProbe{
			DurationSeconds: optional.Some(p.DurationSeconds),
			Width:           optional.Some(int32(p.Width)),  //nolint:gosec // A frame size.
			Height:          optional.Some(int32(p.Height)), //nolint:gosec // A frame size.
			FrameRate:       optional.Some(float32(p.FrameRate)),
			VideoCodec:      optional.Some(p.VideoCodec),
			BitrateBps:      optional.Some(p.BitrateBps),
			SizeBytes:       optional.Some(p.SizeBytes),
		}
		if p.AudioCodec != "" {
			probe.AudioCodec = optional.Some(p.AudioCodec)
		}
		resp.Probe = optional.Some(probe)
	}
	if j.Tasks != nil {
		tasks := make([]CreateJobResponseTasksItem, len(j.Tasks))
		for i, t := range j.Tasks {
			tasks[i] = CreateJobResponseTasksItem{
				Model:       schemas.Model{ID: t.ID},
				Profile:     t.Profile,
				State:       CreateJobResponseTasksItemState(t.State),
				Progress:    optional.Some(t.Progress),
				Attempts:    optional.Some(int32(t.Attempts)), //nolint:gosec // Bounded.
				StartedAt:   optional.FromPtr(t.StartedAt),
				CompletedAt: optional.FromPtr(t.CompletedAt),
			}
			if t.Failure != "" {
				tasks[i].FailureReason = optional.Some(t.Failure)
			}
		}
		resp.Tasks = optional.Some(tasks)
	}
	if j.Renditions != nil {
		rs := make([]CreateJobResponseRenditionsItem, len(j.Renditions))
		for i, r := range j.Renditions {
			rs[i] = CreateJobResponseRenditionsItem{
				Model:           schemas.Model{ID: r.ID},
				Profile:         r.Profile,
				Width:           optional.Some(int32(r.Width)),  //nolint:gosec // A frame size.
				Height:          optional.Some(int32(r.Height)), //nolint:gosec // A frame size.
				BitrateBps:      optional.Some(r.BitrateBps),
				VideoCodec:      optional.Some(r.VideoCodec),
				ObjectKey:       r.ObjectKey,
				DurationSeconds: optional.Some(r.DurationSeconds),
				SizeBytes:       optional.Some(r.SizeBytes),
			}
			if r.AudioCodec != "" {
				rs[i].AudioCodec = optional.Some(r.AudioCodec)
			}
		}
		resp.Renditions = optional.Some(rs)
	}

	return resp
}
