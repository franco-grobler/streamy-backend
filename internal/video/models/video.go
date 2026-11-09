package models

import (
	"time"
	"uuid"
)

// Visibility is who may see a published video.
type Visibility string

// The visibilities.
const (
	VisibilityPublic   Visibility = "public"
	VisibilityUnlisted Visibility = "unlisted"
	VisibilityPrivate  Visibility = "private"
)

// Video is the record of a video.
type Video struct {
	ID        uuid.UUID
	ChannelID uuid.UUID
	// OwnerID is the user who owns ChannelID.
	OwnerID     uuid.UUID
	Title       string
	Description string
	CategoryID  *uuid.UUID
	Tags        []string
	Status      Status
	Visibility  Visibility
	// AgeRestricted is set by the creator: the video is hidden from a viewer
	// whose restricted mode is on, other than its owner.
	AgeRestricted bool
	Duration      int32
	// FailureReason is set when the encode failed.
	FailureReason string
	// TranscodeState and TranscodeProgress mirror the job's last report.
	TranscodeState    string
	TranscodeProgress float32
	// TranscodeEventAt is the occurred_at of the newest transcode event
	// applied.
	TranscodeEventAt *time.Time
	// PublishRequested is set when the creator asked for publication that
	// has not happened yet: when ready, or at ScheduledAt.
	PublishRequested bool
	ScheduledAt      *time.Time
	PublishedAt      *time.Time
	SourceKey        string
	Filename         string
	ContentType      string
	// ThumbnailKey is the selected thumbnail's object key, if any.
	ThumbnailKey string
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

// OwnedBy reports whether user owns the video.
func (v *Video) OwnedBy(user uuid.UUID) bool {
	return v.OwnerID == user
}

// VisibleTo reports whether viewer may watch the video. The owner always
// may; anyone else only once it is published and not private. A nil viewer
// is anonymous.
func (v *Video) VisibleTo(viewer *uuid.UUID) bool {
	if viewer != nil && v.OwnedBy(*viewer) {
		return true
	}

	return v.Status == StatusPublished && v.Visibility != VisibilityPrivate
}

// RestrictedFor reports whether restricted mode decides if viewer may see
// the video: it is age-restricted, and viewer is signed in and does not own
// it. Whether it is then hidden is the viewer's preference, which users
// holds. An anonymous viewer has no preference, so nothing is hidden from
// them, and an owner always sees their own videos.
func (v *Video) RestrictedFor(viewer *uuid.UUID) bool {
	return v.AgeRestricted && viewer != nil && !v.OwnedBy(*viewer)
}

// UploadStatus is where an upload session is.
type UploadStatus string

// The upload session states.
const (
	UploadOpen      UploadStatus = "open"
	UploadCompleted UploadStatus = "completed"
	UploadAborted   UploadStatus = "aborted"
	UploadExpired   UploadStatus = "expired"
)

// Part is one part of a multipart upload, as the object store reports it.
type Part struct {
	Number int    `json:"partNumber"`
	ETag   string `json:"etag"`
	Size   int64  `json:"size,omitempty"`
}

// PresignedPart is a URL a client PUTs one part to.
type PresignedPart struct {
	Number    int
	URL       string
	ExpiresAt time.Time
}

// MediaUpload is what a creator declares about a thumbnail or caption file
// before uploading it.
type MediaUpload struct {
	ContentType string
	// SizeBytes is advisory: a pre-signed PUT cannot enforce it, so the
	// stored object is checked again when the creator confirms the upload.
	SizeBytes int64
}

// PresignedUpload is where a client sends one whole file: Method to URL
// with Headers, before ExpiresAt.
type PresignedUpload struct {
	Key       string
	URL       string
	Method    string
	Headers   map[string]string
	ExpiresAt time.Time
}

// Upload is a resumable multipart upload of a video's source.
type Upload struct {
	ID          uuid.UUID
	VideoID     uuid.UUID
	OwnerID     uuid.UUID
	MultipartID string
	ObjectKey   string
	Status      UploadStatus
	SizeBytes   int64
	PartSize    int64
	PartCount   int
	ContentType string
	// Parts is the manifest the upload was completed with.
	Parts       []Part
	ExpiresAt   time.Time
	CompletedAt *time.Time
	CreatedAt   time.Time
	UpdatedAt   time.Time

	// Presigned are URLs for parts not yet landed. Filled by the service,
	// not stored.
	Presigned []PresignedPart
	// Received are the parts that have landed. Filled by the service, not
	// stored.
	Received []Part
}

// Caption is one subtitle track.
type Caption struct {
	VideoID   uuid.UUID
	Language  string
	Label     string
	Automatic bool
	ObjectKey string
	// URL is a pre-signed GET, filled by the service.
	URL       string
	CreatedAt time.Time
	UpdatedAt time.Time
}

// ThumbnailKind is where a thumbnail came from.
type ThumbnailKind string

// The thumbnail kinds.
const (
	ThumbnailGenerated ThumbnailKind = "generated"
	ThumbnailUploaded  ThumbnailKind = "uploaded"
)

// Thumbnail is a candidate image for a video.
type Thumbnail struct {
	ID        uuid.UUID
	VideoID   uuid.UUID
	Kind      ThumbnailKind
	ObjectKey string
	Selected  bool
	// URL is the public URL, filled by the service.
	URL       string
	CreatedAt time.Time
}

// Category is one entry of the fixed category list.
type Category struct {
	ID       uuid.UUID
	Name     string
	Slug     string
	Position int
}
