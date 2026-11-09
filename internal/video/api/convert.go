package api

import (
	"uuid"

	"github.com/franco-grobler/go-api-gen/runtime/optional"

	"github.com/franco-grobler/streamy-backend/internal/video/models"
	"github.com/franco-grobler/streamy-backend/internal/video/services"
	transcodecontract "github.com/franco-grobler/streamy-backend/pkg/contracts/transcode"
	"github.com/franco-grobler/streamy-backend/pkg/schemas"
)

func (s *Service) toVideo(v *models.Video) GetVideoResponse {
	res := GetVideoResponse{
		ChannelID:     v.ChannelID,
		Title:         v.Title,
		Status:        ListVideosQueryParamsStatus(v.Status),
		Visibility:    GetVideoResponseVisibility(v.Visibility),
		AgeRestricted: v.AgeRestricted,
		Tags:          optional.Some(v.Tags),
		CategoryID:    optional.FromPtr(v.CategoryID),
		PublishedAt:   optional.FromPtr(v.PublishedAt),
	}
	res.ID = v.ID
	res.CreatedAt = v.CreatedAt
	res.UpdatedAt = v.UpdatedAt

	if v.Description != "" {
		res.Description = optional.Some(v.Description)
	}
	if v.Duration > 0 {
		res.DurationSeconds = optional.Some(v.Duration)
	}
	if v.ThumbnailKey != "" {
		res.ThumbnailURL = optional.Some(s.publicURL(v.ThumbnailKey))
	}
	if v.PublishRequested && v.ScheduledAt != nil {
		res.ScheduledAt = optional.Some(*v.ScheduledAt)
	}

	return res
}

func toPresigned(parts []models.PresignedPart) []CreateUploadResponsePartsItem {
	out := make([]CreateUploadResponsePartsItem, 0, len(parts))
	for _, p := range parts {
		out = append(out, CreateUploadResponsePartsItem{
			PartNumber: int32(p.Number), //nolint:gosec // At most 10,000.
			URL:        p.URL,
			ExpiresAt:  p.ExpiresAt,
		})
	}

	return out
}

func toUpload(up *models.Upload) CreateUploadResponse {
	res := CreateUploadResponse{
		VideoID:       up.VideoID,
		Status:        CreateUploadResponseStatus(up.Status),
		SizeBytes:     optional.Some(up.SizeBytes),
		PartSizeBytes: optional.Some(up.PartSize),
		ExpiresAt:     up.ExpiresAt,
		Parts:         optional.Some(toPresigned(up.Presigned)),
	}
	res.ID = up.ID
	res.CreatedAt = up.CreatedAt
	res.UpdatedAt = up.UpdatedAt

	received := make([]CreateUploadResponseReceivedPartsItem, 0, len(up.Received))
	for _, p := range up.Received {
		received = append(received, CreateUploadResponseReceivedPartsItem{
			PartNumber: int32(p.Number), //nolint:gosec // At most 10,000.
			Etag:       p.ETag,
		})
	}
	res.ReceivedParts = optional.Some(received)

	if up.Status == models.UploadCompleted {
		res.ObjectKey = optional.Some(up.ObjectKey)
	}

	return res
}

func toThumbnail(t *models.Thumbnail) SetThumbnailResponse {
	res := SetThumbnailResponse{
		Kind:     SetThumbnailResponseKind(t.Kind),
		URL:      t.URL,
		Selected: t.Selected,
	}
	res.ID = t.ID

	return res
}

func toCaption(c *models.Caption) CreateCaptionResponse {
	res := CreateCaptionResponse{
		Language:  c.Language,
		Automatic: c.Automatic,
		ObjectKey: optional.Some(c.ObjectKey),
		URL:       optional.Some(c.URL),
	}
	if c.Label != "" {
		res.Label = optional.Some(c.Label)
	}

	return res
}

func toTranscodeStatus(
	videoID uuid.UUID,
	job *transcodecontract.JobStatus,
) *GetVideoTranscodeStatusResponse {
	res := &GetVideoTranscodeStatusResponse{
		VideoID:  schemas.UUID(videoID),
		State:    GetVideoTranscodeStatusResponseState(services.JobStateName(job.GetState())),
		Progress: optional.Some(job.GetProgress()),
		Attempts: optional.Some(job.GetAttempts()),
	}
	if !res.State.Valid() {
		res.State = GetVideoTranscodeStatusResponseStateQueued
	}
	if id, err := uuid.Parse(job.GetJobId()); err == nil {
		res.JobID = optional.Some(id)
	}
	if reason := job.GetFailureReason(); reason != "" {
		res.FailureReason = optional.Some(reason)
	}
	if ts := job.GetStartedAt(); ts != nil {
		res.StartedAt = optional.Some(ts.AsTime())
	}
	if ts := job.GetCompletedAt(); ts != nil {
		res.CompletedAt = optional.Some(ts.AsTime())
	}

	return res
}

func toPresignedUpload(u *models.PresignedUpload) *CreateThumbnailUploadResponse {
	return &CreateThumbnailUploadResponse{
		Key:       u.Key,
		URL:       u.URL,
		Method:    CreateThumbnailUploadResponseMethod(u.Method),
		Headers:   u.Headers,
		ExpiresAt: u.ExpiresAt,
	}
}
