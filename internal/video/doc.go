// Package video owns the record of a video: what it is called, who made it,
// who may see it, and where its source file went. It also owns resumable
// upload, captions, creator thumbnails and the category list. See
// docs/design/video.md.
//
// The root package holds the module's configuration and telemetry; the
// module itself is assembled in internal/video/module.
package video
