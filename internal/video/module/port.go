package module

import (
	"context"
	"uuid"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/franco-grobler/streamy-backend/internal/video/models"
	"github.com/franco-grobler/streamy-backend/internal/video/services"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
)

// batchReader is what the port needs of the service.
type batchReader interface {
	GetVideosByID(ctx context.Context, ids []uuid.UUID) ([]*models.Video, error)
	RecordHydration(ctx context.Context, n int)
	RestrictedMode(ctx context.Context, viewer uuid.UUID) bool
}

// port implements the published contract over the module's own service.
// Failures are gRPC status errors, as every port's are.
type port struct {
	service   batchReader
	publicURL func(string) string
}

var _ videocontract.Port = port{}

// parseIDs collapses duplicates and drops malformed identifiers: an id that
// cannot name a video is simply not found, so one bad entry cannot fail a
// whole page.
func parseIDs(raw []string) []uuid.UUID {
	seen := make(map[uuid.UUID]bool, len(raw))
	ids := make([]uuid.UUID, 0, len(raw))
	for _, r := range raw {
		id, err := uuid.Parse(r)
		if err != nil || seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}

	return ids
}

var statuses = map[models.Status]videocontract.Status{
	models.StatusDraft:      videocontract.Status_STATUS_DRAFT,
	models.StatusUploading:  videocontract.Status_STATUS_UPLOADING,
	models.StatusUploaded:   videocontract.Status_STATUS_UPLOADED,
	models.StatusProcessing: videocontract.Status_STATUS_PROCESSING,
	models.StatusReady:      videocontract.Status_STATUS_READY,
	models.StatusPublished:  videocontract.Status_STATUS_PUBLISHED,
	models.StatusFailed:     videocontract.Status_STATUS_FAILED,
	models.StatusDeleted:    videocontract.Status_STATUS_DELETED,
}

func (p port) toContract(v *models.Video) *videocontract.Video {
	out := &videocontract.Video{
		Id:              v.ID.String(),
		ChannelId:       v.ChannelID.String(),
		Title:           v.Title,
		Description:     v.Description,
		Status:          statuses[v.Status],
		Visibility:      services.ContractVisibility(v.Visibility),
		DurationSeconds: v.Duration,
		Tags:            v.Tags,
		UpdatedAt:       timestamppb.New(v.UpdatedAt),
		AgeRestricted:   v.AgeRestricted,
	}
	if v.CategoryID != nil {
		out.CategoryId = v.CategoryID.String()
	}
	if v.ThumbnailKey != "" {
		out.ThumbnailUrl = p.publicURL(v.ThumbnailKey)
	}
	if v.PublishedAt != nil {
		out.PublishedAt = timestamppb.New(*v.PublishedAt)
	}

	return out
}

// GetVideos hydrates a batch. Deleted and unknown videos are absent;
// presence says nothing about who may watch one.
func (p port) GetVideos(
	ctx context.Context,
	req *videocontract.GetVideosRequest,
) (*videocontract.GetVideosResponse, error) {
	p.service.RecordHydration(ctx, len(req.GetVideoIds()))

	videos, err := p.service.GetVideosByID(ctx, parseIDs(req.GetVideoIds()))
	if err != nil {
		return nil, status.Errorf(codes.Internal, "get videos: %v", err)
	}

	res := &videocontract.GetVideosResponse{
		Videos: make(map[string]*videocontract.Video, len(videos)),
	}
	for _, v := range videos {
		res.Videos[v.ID.String()] = p.toContract(v)
	}

	return res, nil
}

// IsVisibleTo decides, for each video, whether the viewer may watch it. A
// video absent from the answer is not visible. Restricted mode is applied
// here, so every module that asks honours it: users is asked once, and only
// when an age-restricted video the viewer does not own would otherwise be
// visible.
func (p port) IsVisibleTo(
	ctx context.Context,
	req *videocontract.IsVisibleToRequest,
) (*videocontract.IsVisibleToResponse, error) {
	var viewer *uuid.UUID
	if raw := req.GetViewerId(); raw != "" {
		id, err := uuid.Parse(raw)
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, "viewer_id is not a UUID")
		}
		viewer = &id
	}

	videos, err := p.service.GetVideosByID(ctx, parseIDs(req.GetVideoIds()))
	if err != nil {
		return nil, status.Errorf(codes.Internal, "is visible to: %v", err)
	}

	res := &videocontract.IsVisibleToResponse{Visible: make(map[string]bool, len(videos))}
	var restricted []string
	for _, v := range videos {
		visible := v.VisibleTo(viewer)
		res.Visible[v.ID.String()] = visible
		if visible && v.RestrictedFor(viewer) {
			restricted = append(restricted, v.ID.String())
		}
	}
	if len(restricted) > 0 && p.service.RestrictedMode(ctx, *viewer) {
		for _, id := range restricted {
			res.Visible[id] = false
		}
	}

	return res, nil
}
