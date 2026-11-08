package models

import (
	"errors"
	"time"
	"uuid"
)

// Rating is a viewer's rating of a video. The zero value is no rating.
type Rating string

// The ratings, as the API and the schema name them.
const (
	RatingNone    Rating = ""
	RatingLike    Rating = "like"
	RatingDislike Rating = "dislike"
)

// VideoStats are the counters of one video.
type VideoStats struct {
	VideoID  uuid.UUID
	Views    int64
	Likes    int64
	Dislikes int64
}

// Subscription is a viewer's subscription to a channel.
type Subscription struct {
	ID           uuid.UUID
	ChannelID    uuid.UUID
	SubscriberID uuid.UUID
	CreatedAt    time.Time
}

// HistoryEntry is a video a viewer watched, and when they last did.
type HistoryEntry struct {
	VideoID   uuid.UUID
	WatchedAt time.Time
}

// Page is one page of a cursor-paginated list. Next is empty on the last.
type Page[T any] struct {
	Items []T
	Next  string
}

// View is a view.recorded event as the counters see it.
type View struct {
	VideoID   uuid.UUID
	ChannelID *uuid.UUID
	// ViewerID is nil for an anonymous viewer, who has no history.
	ViewerID *uuid.UUID
	// RecordHistory is false when the video is not watchable by the viewer,
	// or that could not be established, so no history entry is written.
	RecordHistory bool
	OccurredAt    time.Time
}

// ProfileDeletion is a users.profile.deleted event: the user and the channels
// they owned.
type ProfileDeletion struct {
	UserID     uuid.UUID
	ChannelIDs []uuid.UUID
	OccurredAt time.Time
}

// Drift is how far each counter is from its source rows, summed over every
// row, as the reconciliation found it.
type Drift struct {
	Likes       int64
	Dislikes    int64
	Subscribers int64
}

// Errors the services return for expected failures.
var (
	// ErrInvalidCursor is a cursor this module did not issue.
	ErrInvalidCursor = errors.New("engagement: the cursor is invalid")
	// ErrErased is a write by a user whose account was deleted.
	ErrErased = errors.New("engagement: the account was deleted")
	// ErrNotSubscribed is a subscription asked for that does not exist.
	ErrNotSubscribed = errors.New("engagement: not subscribed to the channel")
)
