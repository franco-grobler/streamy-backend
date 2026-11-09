package models

import (
	"context"
	"time"
	"uuid"

	transcodecontract "github.com/franco-grobler/streamy-backend/pkg/contracts/transcode"
)

// NewVideo is what a creator supplies for a draft.
type NewVideo struct {
	Title       string
	Description string
	CategoryID  *uuid.UUID
	Tags        []string
	// AgeRestricted hides the video from viewers whose restricted mode is on.
	AgeRestricted bool
	Filename      string
	SizeBytes     int64
	ContentType   string
}

// NewUpload opens a session against an existing draft.
type NewUpload struct {
	VideoID     uuid.UUID
	SizeBytes   int64
	ContentType string
	// PartCount is how many URLs to issue up front; zero for the default.
	PartCount int
}

// VideoPatch is a partial update; nil fields are left alone.
type VideoPatch struct {
	Title         *string
	Description   *string
	CategoryID    *uuid.UUID
	Tags          *[]string
	AgeRestricted *bool
}

// PublishRequest publishes now, or schedules publication.
type PublishRequest struct {
	// ScheduledAt is when to publish; nil, or a time already past, means as
	// soon as the video is ready.
	ScheduledAt *time.Time
	// Visibility at publication; nil keeps the current one, except that a
	// private video is published as public.
	Visibility *Visibility
}

// VideoFilter narrows a listing.
type VideoFilter struct {
	ChannelID  *uuid.UUID
	Status     *Status
	CategoryID *uuid.UUID
	// After is the id the previous page ended on.
	After *uuid.UUID
	Limit int
	// Viewer sees their own videos in every state; others see public,
	// published ones only, and no age-restricted ones while their restricted
	// mode is on. Nil is anonymous.
	Viewer *uuid.UUID
}

// VideoService is what the module's handlers depend on.
type VideoService interface {
	CreateVideo(ctx context.Context, owner uuid.UUID, in NewVideo) (*Video, *Upload, error)
	// ListVideos returns a page, and whether another follows it.
	ListVideos(ctx context.Context, filter VideoFilter) ([]*Video, bool, error)
	// GetVideo returns a video whatever its visibility; callers decide.
	GetVideo(ctx context.Context, id uuid.UUID) (*Video, error)
	// RestrictedMode reports whether viewer's restricted mode is on. It is
	// true when users cannot say: restricted mode fails safe.
	RestrictedMode(ctx context.Context, viewer uuid.UUID) bool
	UpdateVideo(ctx context.Context, id uuid.UUID, patch VideoPatch) (*Video, error)
	DeleteVideo(ctx context.Context, id uuid.UUID) error
	PublishVideo(ctx context.Context, id uuid.UUID, req PublishRequest) (*Video, error)
	SetVisibility(ctx context.Context, id uuid.UUID, visibility Visibility) (*Video, error)
	TranscodeStatus(ctx context.Context, id uuid.UUID) (*transcodecontract.JobStatus, error)

	CreateUpload(ctx context.Context, owner uuid.UUID, in NewUpload) (*Upload, error)
	// FindUpload returns a session's record alone, for an ownership check.
	FindUpload(ctx context.Context, id uuid.UUID) (*Upload, error)
	// GetUpload returns a session with its received parts and, while open,
	// URLs for the parts still missing.
	GetUpload(ctx context.Context, id uuid.UUID) (*Upload, error)
	PresignParts(ctx context.Context, id uuid.UUID, parts []int) ([]PresignedPart, error)
	CompleteUpload(ctx context.Context, id uuid.UUID, parts []Part) (*Video, *Upload, error)
	AbortUpload(ctx context.Context, id uuid.UUID) error

	// PresignThumbnailUpload issues a URL for a new custom thumbnail, at a
	// fresh key under the video's thumbnail prefix.
	PresignThumbnailUpload(
		ctx context.Context,
		videoID uuid.UUID,
		in MediaUpload,
	) (*PresignedUpload, error)
	ListThumbnails(ctx context.Context, videoID uuid.UUID) ([]*Thumbnail, error)
	SetThumbnail(ctx context.Context, videoID uuid.UUID, objectKey string) (*Thumbnail, error)
	ResetThumbnail(ctx context.Context, videoID uuid.UUID) (*Thumbnail, error)

	// PresignCaptionUpload issues a URL for a language's track, at the key
	// derived for it.
	PresignCaptionUpload(
		ctx context.Context,
		videoID uuid.UUID,
		lang string,
		in MediaUpload,
	) (*PresignedUpload, error)
	ListCaptions(ctx context.Context, videoID uuid.UUID) ([]*Caption, error)
	CreateCaption(ctx context.Context, videoID uuid.UUID, c Caption) (*Caption, error)
	ReplaceCaption(ctx context.Context, videoID uuid.UUID, c Caption) (*Caption, error)
	DeleteCaption(ctx context.Context, videoID uuid.UUID, lang string) error

	ListCategories(ctx context.Context) ([]*Category, error)
}
