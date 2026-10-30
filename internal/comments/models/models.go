package models

import (
	"errors"
	"time"
	"uuid"
)

// State is where a comment is in moderation.
type State string

// The states, as the API and the schema name them.
const (
	StatePublished State = "published"
	StateHeld      State = "held"
	StateRejected  State = "rejected"
	StateDeleted   State = "deleted"
)

// Rating is a viewer's rating of a comment. The zero value is no rating.
type Rating string

// The ratings, as the API and the schema name them.
const (
	RatingNone    Rating = ""
	RatingLike    Rating = "like"
	RatingDislike Rating = "dislike"
)

// Reason is why a comment is in the moderation queue.
type Reason string

// The reasons, as the API and the schema name them.
const (
	ReasonPolicy        Reason = "policy"
	ReasonBlockedWord   Reason = "blocked-word"
	ReasonBlockedAuthor Reason = "blocked-author"
	ReasonReported      Reason = "reported"
)

// Policy is a channel's comment policy.
type Policy string

// The policies, as the API and the schema name them.
const (
	PolicyOpen     Policy = "open"
	PolicyHoldAll  Policy = "hold-all"
	PolicyDisabled Policy = "disabled"
)

// Sort orders a thread.
type Sort string

// The orders, as the API names them.
const (
	SortRelevance Sort = "relevance"
	SortRecency   Sort = "recency"
)

// Comment is one comment or reply.
type Comment struct {
	ID              uuid.UUID
	VideoID         uuid.UUID
	VideoChannelID  uuid.UUID
	AuthorChannelID uuid.UUID
	AuthorUserID    uuid.UUID
	// ParentID is nil on a top-level comment.
	ParentID *uuid.UUID
	// ReplyToChannelID is who a reply answers, when that is another reply.
	ReplyToChannelID *uuid.UUID
	Text             string
	State            State
	Edited           bool
	Pinned           bool
	Hearted          bool
	Likes            int64
	Dislikes         int64
	ReplyCount       int64
	CreatedAt        time.Time
	UpdatedAt        time.Time
	// ViewerRating is the asking viewer's own rating.
	ViewerRating Rating
}

// NewComment is a comment being written. The handler has already resolved
// the video's channel, the author's channel and, for a reply, the top-level
// parent.
type NewComment struct {
	VideoID          uuid.UUID
	VideoChannelID   uuid.UUID
	AuthorChannelID  uuid.UUID
	AuthorUserID     uuid.UUID
	ParentID         *uuid.UUID
	ReplyToChannelID *uuid.UUID
	Text             string
}

// Settings are a channel's comment policy.
type Settings struct {
	ChannelID         uuid.UUID
	Policy            Policy
	HoldSuspected     bool
	BlockedWords      []string
	BlockedChannelIDs []uuid.UUID
}

// ModerationItem is a comment awaiting a creator's decision.
type ModerationItem struct {
	ID            uuid.UUID
	Comment       Comment
	Reason        Reason
	ReportCount   int32
	ReportReasons []string
	QueuedAt      time.Time
}

// Report is a viewer's report of a comment.
type Report struct {
	CommentID  uuid.UUID
	ReporterID uuid.UUID
	Reason     string
	Detail     *string
}

// ThreadQuery asks for a page of a video's top-level comments.
type ThreadQuery struct {
	VideoID uuid.UUID
	Sort    Sort
	Cursor  string
	Limit   int
	// Viewer is nil for an anonymous caller.
	Viewer *uuid.UUID
}

// Page is one page of a cursor-paginated list. Next is empty on the last.
type Page[T any] struct {
	Items []T
	Next  string
}

// Errors the services return for expected failures.
var (
	// ErrNotFound is a missing comment, or one in a state the operation
	// does not apply to.
	ErrNotFound = errors.New("comments: not found")
	// ErrInvalidCursor is a cursor this module did not issue.
	ErrInvalidCursor = errors.New("comments: the cursor is invalid")
	// ErrCommentsDisabled is a comment on a channel that accepts none.
	ErrCommentsDisabled = errors.New("comments: comments are disabled on this channel")
	// ErrNotTopLevel is an operation only a top-level comment supports,
	// asked of a reply.
	ErrNotTopLevel = errors.New("comments: only a top-level comment supports this")
	// ErrAlreadyDecided is a moderation decision on a comment whose queue
	// item has already been decided.
	ErrAlreadyDecided = errors.New("comments: the comment has already been decided")
	// ErrErased is a write by a user whose account was deleted.
	ErrErased = errors.New("comments: the account was deleted")
)
