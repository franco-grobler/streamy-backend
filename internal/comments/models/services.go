package models

import (
	"context"
	"uuid"
)

// Comments writes and reads comments.
type Comments interface {
	// Create writes a comment, published or held as the channel's settings
	// decide.
	Create(ctx context.Context, c NewComment) (*Comment, error)
	// Get returns a comment in any state, with viewer's own rating when
	// viewer is set.
	Get(ctx context.Context, id uuid.UUID, viewer *uuid.UUID) (*Comment, error)
	// ListThread is a video's top-level comments: published ones, and
	// deleted ones that still have replies.
	ListThread(ctx context.Context, q ThreadQuery) (Page[Comment], error)
	// ListReplies is a top-level comment's published replies, oldest first.
	ListReplies(
		ctx context.Context,
		parent uuid.UUID,
		cursor string,
		limit int,
		viewer *uuid.UUID,
	) (Page[Comment], error)
	// Edit replaces a published or held comment's text.
	Edit(ctx context.Context, id uuid.UUID, text string) (*Comment, error)
	// Delete moves a published or held comment to deleted.
	Delete(ctx context.Context, id uuid.UUID) error
	// SetRating sets or, with RatingNone, clears user's rating.
	SetRating(ctx context.Context, id, user uuid.UUID, r Rating) (*Comment, error)
	SetPinned(ctx context.Context, id uuid.UUID, pinned bool) (*Comment, error)
	SetHearted(ctx context.Context, id uuid.UUID, hearted bool) (*Comment, error)
	// Counts returns the published comments of every requested video.
	Counts(ctx context.Context, videos []uuid.UUID) (map[uuid.UUID]int64, error)
}

// Moderation runs the creator's controls and the queue.
type Moderation interface {
	// GetSettings returns the defaults for a channel that never saved any.
	GetSettings(ctx context.Context, channel uuid.UUID) (*Settings, error)
	ReplaceSettings(ctx context.Context, s Settings) (*Settings, error)
	// Report records a report and queues a published comment.
	Report(ctx context.Context, r Report) error
	// Queue is a channel's pending items, oldest first, optionally of one
	// reason.
	Queue(
		ctx context.Context,
		channel uuid.UUID,
		reason *Reason,
		cursor string,
		limit int,
	) (Page[ModerationItem], error)
	// Approve publishes a held comment, or clears a reported one.
	Approve(ctx context.Context, comment uuid.UUID) (*Comment, error)
	// Reject rejects a queued comment and optionally blocks its author.
	Reject(ctx context.Context, comment uuid.UUID, blockAuthor bool) (*Comment, error)
}
