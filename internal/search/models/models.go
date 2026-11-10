package models

import (
	"time"
	"uuid"

	engagementcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/engagement"
	playlistscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/playlists"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
)

// EntityType is the kind of thing a document indexes.
type EntityType string

// The entity types.
const (
	TypeVideo    EntityType = "video"
	TypeChannel  EntityType = "channel"
	TypePlaylist EntityType = "playlist"
)

// Types lists every entity type.
var Types = []EntityType{TypeVideo, TypeChannel, TypePlaylist}

// Document is one entity's entry in the index.
type Document struct {
	EntityID    uuid.UUID
	Type        EntityType
	Title       string
	Description string
	// Keywords are a video's tags, or a channel's handle and keywords.
	Keywords string
	// ChannelID is the channel a video or playlist belongs to.
	ChannelID *uuid.UUID
	// OwnerID is the user owning a channel or playlist.
	OwnerID *uuid.UUID
	// PublishedAt is what the date sort uses: a video's publication, a
	// channel's creation, a playlist's last change.
	PublishedAt     time.Time
	DurationSeconds *int32
	HasCaptions     *bool
	MaxResolution   *int32
	// AgeRestricted is a video its creator marked age-restricted.
	AgeRestricted bool
	Views         int64
	Likes         int64
	IndexedAt     time.Time

	// SourceUpdatedAt is when the owner last changed the entity, where its
	// contract says; zero where it does not. Fetched, not stored.
	SourceUpdatedAt time.Time
	// Text is the indexed text as it was tokenised. Read back, not written.
	Text string
	// State is the last event applied to the entity. Read back, not written.
	State *IndexState
}

// IndexState is the last event applied to one entity.
type IndexState struct {
	LastEventID *uuid.UUID
	LastEventAt time.Time
	AppliedAt   time.Time
	// Removed is set when the entity is not in the index as of that event.
	Removed bool
	// Deleted is set once the entity has been deleted; it is terminal.
	Deleted bool
}

// Sort orders results.
type Sort string

// The sort orders.
const (
	SortRelevance Sort = "relevance"
	SortDate      Sort = "date"
	SortViews     Sort = "views"
	SortRating    Sort = "rating"
)

// Cursor resumes a page of hits after this sort key and entity.
type Cursor struct {
	Key string `json:"k"`
	ID  string `json:"i"`
}

// Query is a full-text query with its filters. The video filters (dates,
// durations, captions, resolution) restrict the results to videos.
type Query struct {
	Text           string
	Types          []EntityType
	UploadedAfter  *time.Time
	UploadedBefore *time.Time
	MinDuration    *int32
	MaxDuration    *int32
	HasCaptions    *bool
	// MinResolution is a height in lines, e.g. 720.
	MinResolution *int32
	Sort          Sort
	After         *Cursor
	Limit         int
	// Restricted leaves out age-restricted videos, other than those on
	// OwnChannel: the viewer's restricted mode is on.
	Restricted bool
	OwnChannel *uuid.UUID
}

// VideoFiltered reports whether a video-only filter is set.
func (q Query) VideoFiltered() bool {
	return q.UploadedAfter != nil || q.UploadedBefore != nil || q.MinDuration != nil ||
		q.MaxDuration != nil || q.HasCaptions != nil || q.MinResolution != nil
}

// Hit is one match from the index, before hydration.
type Hit struct {
	ID          uuid.UUID
	Type        EntityType
	Score       float32
	Title       string
	Description string
	ChannelID   *uuid.UUID
	PublishedAt time.Time
	// AgeRestricted is a video its creator marked age-restricted.
	AgeRestricted bool
	// key is the sort key, for the next page's cursor.
	Key string
}

// HitPage is one page of hits.
type HitPage struct {
	Hits []*Hit
	// Next resumes after this page; nil on the last one.
	Next *Cursor
}

// Result is a hit hydrated from the modules that own its entity. A field
// whose provider could not answer is nil, and the result is served with what
// the index holds.
type Result struct {
	*Hit
	Video        *videocontract.Video
	Channel      *userscontract.Channel
	ChannelTitle string
	Playlist     *playlistscontract.Playlist
	Stats        *engagementcontract.VideoStats
}

// Results is a hydrated page.
type Results struct {
	Items []*Result
	Next  *Cursor
	// Degraded names the providers whose hydration call failed.
	Degraded []string
}

// Suggestions are completions of a prefix.
type Suggestions struct {
	Terms []string
	// Personalised is set when recommendations ordered the terms in time.
	Personalised bool
}

// JobState is where a rebuild is.
type JobState string

// The rebuild states.
const (
	JobQueued    JobState = "queued"
	JobRunning   JobState = "running"
	JobCompleted JobState = "completed"
	JobFailed    JobState = "failed"
)

// ReindexJob is a rebuild of all or part of the index.
type ReindexJob struct {
	ID               uuid.UUID
	State            JobState
	Type             *EntityType
	Since            *time.Time
	DocumentsIndexed int64
	StartedAt        *time.Time
	CompletedAt      *time.Time
	FailureReason    string
	CreatedAt        time.Time
}
