// Package video is the published contract of the video module: video metadata,
// the visibility decision, and the events every module caching a video keys
// its invalidation on.
package video

import "context"

// Port is the interface other modules hold for video. IsVisibleTo is kept apart
// from GetVideos because it is an authorisation question: its answer must be
// asked every time and never served from a cache another module keeps, while a
// video's metadata may be cached freely.
type Port interface {
	GetVideos(ctx context.Context, req *GetVideosRequest) (*GetVideosResponse, error)
	IsVisibleTo(ctx context.Context, req *IsVisibleToRequest) (*IsVisibleToResponse, error)
}

// Subjects video publishes on, each carrying the payload named after it.
const (
	// SubjectUploadCompleted carries a VideoUploadCompleted.
	SubjectUploadCompleted = "streamy.video.upload.completed"
	// SubjectPublished carries a VideoPublished.
	SubjectPublished = "streamy.video.published"
	// SubjectUpdated carries a VideoUpdated.
	SubjectUpdated = "streamy.video.updated"
	// SubjectVisibilityChanged carries a VideoVisibilityChanged. It is
	// published when a video is hidden as well as when it is shown, and
	// especially then, since a private video left in a feed or an index is a
	// privacy failure.
	SubjectVisibilityChanged = "streamy.video.visibility.changed"
	// SubjectDeleted carries a VideoDeleted.
	SubjectDeleted = "streamy.video.deleted"
)
