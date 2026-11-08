package models

import (
	"context"
	"uuid"
)

// Ratings writes ratings and reads the counters they move.
type Ratings interface {
	// SetRating sets or, with RatingNone, clears the viewer's rating, and
	// returns the video's counters afterwards. Setting the rating a viewer
	// already has changes nothing and publishes nothing.
	SetRating(ctx context.Context, viewer, video uuid.UUID, r Rating) (*VideoStats, error)
	// GetStats returns counters for every requested video, zero for one
	// nobody has interacted with.
	GetStats(ctx context.Context, videos []uuid.UUID) (map[uuid.UUID]*VideoStats, error)
	// GetViewerRatings returns the viewer's ratings of the videos they rated.
	GetViewerRatings(
		ctx context.Context,
		viewer uuid.UUID,
		videos []uuid.UUID,
	) (map[uuid.UUID]Rating, error)
}

// Subscriptions writes and reads subscriptions.
type Subscriptions interface {
	// Subscribe is idempotent: a second call returns the first subscription
	// and publishes nothing.
	Subscribe(ctx context.Context, subscriber, channel uuid.UUID) (*Subscription, error)
	// Unsubscribe is idempotent too.
	Unsubscribe(ctx context.Context, subscriber, channel uuid.UUID) error
	// SubscriberCount reads the counter row, not the subscriptions.
	SubscriberCount(ctx context.Context, channel uuid.UUID) (int64, error)
	// SubscriberIDs walks a channel's subscribers in a stable order.
	SubscriberIDs(
		ctx context.Context,
		channel uuid.UUID,
		cursor string,
		limit int,
	) (Page[uuid.UUID], error)
	// GetSubscription returns the subscriber's subscription to one channel,
	// or ErrNotSubscribed when there is none.
	GetSubscription(ctx context.Context, subscriber, channel uuid.UUID) (*Subscription, error)
	// ListSubscriptions is the subscriber's own list, newest first.
	ListSubscriptions(
		ctx context.Context,
		subscriber uuid.UUID,
		cursor string,
		limit int,
	) (Page[Subscription], error)
	// Subscribed reports, for every requested channel, whether the
	// subscriber subscribes to it.
	Subscribed(
		ctx context.Context,
		subscriber uuid.UUID,
		channels []uuid.UUID,
	) (map[uuid.UUID]bool, error)
}

// History reads and edits a viewer's watch history.
type History interface {
	// ListHistory is most recent first.
	ListHistory(
		ctx context.Context,
		viewer uuid.UUID,
		cursor string,
		limit int,
	) (Page[HistoryEntry], error)
	DeleteHistoryEntry(ctx context.Context, viewer, video uuid.UUID) error
	ClearHistory(ctx context.Context, viewer uuid.UUID) error
	// SetHistoryPaused stores the setting and returns it.
	SetHistoryPaused(ctx context.Context, viewer uuid.UUID, paused bool) (bool, error)
	// HistoryPaused reads the setting: false for a viewer who never set it.
	HistoryPaused(ctx context.Context, viewer uuid.UUID) (bool, error)
}
