// Package blob is object storage for content: source uploads, renditions,
// images and captions. See docs/design/storage.md.
//
// pkg/fs remains the abstraction for configuration and key material; it is
// the wrong shape for media, which needs multipart uploads, pre-signed URLs
// and ranged reads. Two implementations satisfy Store: s3, used by compose and
// every deployment, and local, used by tests and single-machine runs.
package blob

import (
	"context"
	"errors"
	"io"
	"iter"
	"strings"
	"time"
)

// ErrNotFound is returned when an object does not exist.
var ErrNotFound = errors.New("blob: object not found")

// Operation is what a pre-signed URL permits.
type Operation string

// The operations a URL can be signed for.
const (
	OpGet Operation = "GET"
	OpPut Operation = "PUT"
)

// UploadID identifies a multipart upload. The caller persists it, so a
// session survives a restart of the process that began it.
type UploadID string

// Object describes a stored object.
type Object struct {
	Key          string
	Size         int64
	ContentType  string
	ETag         string
	LastModified time.Time
	Metadata     map[string]string
}

// Part is one uploaded part of a multipart upload.
type Part struct {
	Number int
	ETag   string
	Size   int64
}

// PutOptions describes an object being written.
type PutOptions struct {
	ContentType string
	// Size, when known, lets a backend avoid buffering. -1 means unknown.
	Size     int64
	Metadata map[string]string
}

// Store is the storage interface every media module uses.
type Store interface {
	Put(ctx context.Context, key string, r io.Reader, opts PutOptions) (Object, error)
	Get(ctx context.Context, key string) (io.ReadCloser, Object, error)
	GetRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error)
	Stat(ctx context.Context, key string) (Object, error)
	Delete(ctx context.Context, key string) error
	List(ctx context.Context, prefix string) iter.Seq2[Object, error]

	// Presign issues a URL a client may use directly, so that bytes do not
	// pass through the application.
	Presign(ctx context.Context, key string, op Operation, ttl time.Duration) (string, error)
	// PresignPut issues a URL for a single-request upload whose
	// Content-Type is part of the signature: the client must send exactly
	// contentType, and the stored object carries it. An empty contentType
	// signs none, as Presign with OpPut does. Size cannot be signed into
	// the URL, so it is the caller's to check once the object has landed.
	PresignPut(ctx context.Context, key, contentType string, ttl time.Duration) (string, error)

	// Multipart backs resumable upload.
	CreateMultipart(ctx context.Context, key string, opts PutOptions) (UploadID, error)
	PutPart(ctx context.Context, key string, id UploadID, part int, r io.Reader) (Part, error)
	// PresignPart issues a URL the client PUTs one part to. It is what lets
	// upload bypass the application entirely; storage.md's Presign alone
	// cannot address a part. The ETag the store returns for the PUT is what
	// the client reports back for CompleteMultipart.
	PresignPart(
		ctx context.Context,
		key string,
		id UploadID,
		part int,
		ttl time.Duration,
	) (string, error)
	// ListParts reports the parts that have landed, so a resumed session
	// knows what remains.
	ListParts(ctx context.Context, key string, id UploadID) ([]Part, error)
	CompleteMultipart(ctx context.Context, key string, id UploadID, parts []Part) (Object, error)
	AbortMultipart(ctx context.Context, key string, id UploadID) error

	// PublicURL is the unsigned URL of an object under a public prefix, such
	// as images/. Thumbnails appear in every feed, and signing them would
	// defeat caching for no benefit.
	PublicURL(key string) string
}

// PublicPrefix is the one prefix whose objects are public: images, served
// unsigned. Every key under it comes from Keys.
const PublicPrefix = "images/"

// IsPublic reports whether key is under PublicPrefix.
func IsPublic(key string) bool { return strings.HasPrefix(key, PublicPrefix) }

// Keys derives object keys from identifiers already held in the database,
// never from user-supplied names. The four logical buckets of storage.md are
// prefixes here: one bucket in the monolith, one bucket each in
// micro-services, with the same keys.
var Keys = keys{}

type keys struct{}

// Source is the original uploaded file.
func (keys) Source(videoID string) string { return "source/" + videoID + "/original" }

// Master is a video's HLS master playlist.
func (keys) Master(videoID string) string { return "renditions/" + videoID + "/master.m3u8" }

// RenditionPrefix holds one profile's playlist and segments.
func (keys) RenditionPrefix(videoID, profile string) string {
	return "renditions/" + videoID + "/" + profile + "/"
}

// Renditions is everything transcode wrote for a video.
func (keys) Renditions(videoID string) string { return "renditions/" + videoID + "/" }

// Thumbnail is the nth thumbnail of a video. Generated and uploaded ones are
// distinguished by name, so video presents both as one set.
func (keys) Thumbnail(videoID, name string) string {
	return "images/videos/" + videoID + "/thumbnails/" + name + ".jpg"
}

// Storyboard is a video's sprite sheet.
func (keys) Storyboard(videoID string) string {
	return "images/videos/" + videoID + "/storyboard.jpg"
}

// ChannelImage is a channel's avatar or banner.
func (keys) ChannelImage(channelID, kind string) string {
	return "images/channels/" + channelID + "/" + kind + ".jpg"
}

// Caption is a subtitle track.
func (keys) Caption(
	videoID, lang string,
) string {
	return "captions/" + videoID + "/" + lang + ".vtt"
}
