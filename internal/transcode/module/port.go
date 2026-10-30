package module

import (
	"context"
	"errors"
	"uuid"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/franco-grobler/streamy-backend/internal/transcode/models"
	"github.com/franco-grobler/streamy-backend/internal/transcode/services"
	contract "github.com/franco-grobler/streamy-backend/pkg/contracts/transcode"
)

// Port implements the published contract over the job store. Failures are
// gRPC status errors, as every port's are.
type Port struct {
	jobs models.JobStore
}

var _ contract.Port = Port{}

// NewPort returns the port over jobs.
func NewPort(jobs models.JobStore) Port { return Port{jobs: jobs} }

func videoID(raw string) (uuid.UUID, error) {
	id, err := uuid.Parse(raw)
	if err != nil {
		return uuid.UUID{}, status.Error(codes.InvalidArgument, "video_id is not a UUID")
	}

	return id, nil
}

// GetJobStatus reports the video's most recent job. A video without one is
// not an error: the response carries no job.
func (p Port) GetJobStatus(
	ctx context.Context,
	req *contract.GetJobStatusRequest,
) (*contract.GetJobStatusResponse, error) {
	id, err := videoID(req.GetVideoId())
	if err != nil {
		return nil, err
	}

	job, err := p.jobs.Latest(ctx, id)
	if errors.Is(err, models.ErrNotFound) {
		return &contract.GetJobStatusResponse{}, nil
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "get job status: %v", err)
	}

	st := &contract.JobStatus{
		JobId:         job.ID.String(),
		VideoId:       job.VideoID.String(),
		State:         services.ContractState(job.State),
		Progress:      job.Progress,
		Attempts:      int32(job.Attempts), //nolint:gosec // Bounded by max_attempts.
		FailureReason: job.Failure,
	}
	if job.StartedAt != nil {
		st.StartedAt = timestamppb.New(*job.StartedAt)
	}
	if job.CompletedAt != nil {
		st.CompletedAt = timestamppb.New(*job.CompletedAt)
	}

	return &contract.GetJobStatusResponse{Job: st}, nil
}

// GetRenditions lists the variants of the video's latest completed job,
// lowest rung first. It is empty until a job completes.
func (p Port) GetRenditions(
	ctx context.Context,
	req *contract.GetRenditionsRequest,
) (*contract.GetRenditionsResponse, error) {
	id, err := videoID(req.GetVideoId())
	if err != nil {
		return nil, err
	}

	job, err := p.jobs.LatestCompleted(ctx, id)
	if errors.Is(err, models.ErrNotFound) {
		return &contract.GetRenditionsResponse{}, nil
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "get renditions: %v", err)
	}

	resp := &contract.GetRenditionsResponse{
		JobId:           job.ID.String(),
		HlsManifestKey:  job.HLSManifestKey,
		DashManifestKey: job.DASHManifestKey,
	}
	for _, r := range job.Renditions {
		resp.Renditions = append(resp.Renditions, &contract.Rendition{
			Profile:         r.Profile,
			Width:           int32(r.Width),  //nolint:gosec // A frame size.
			Height:          int32(r.Height), //nolint:gosec // A frame size.
			BitrateBps:      r.BitrateBps,
			VideoCodec:      r.VideoCodec,
			AudioCodec:      r.AudioCodec,
			ObjectKey:       r.ObjectKey,
			DurationSeconds: r.DurationSeconds,
		})
	}

	return resp, nil
}
