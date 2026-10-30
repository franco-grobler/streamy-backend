package module

import (
	"context"
	"database/sql"
	"fmt"
	"time"
	"uuid"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/franco-grobler/streamy-backend/internal/recommendations/models"
	"github.com/franco-grobler/streamy-backend/internal/recommendations/services"
	"github.com/franco-grobler/streamy-backend/pkg/bus"
	engagementcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/engagement"
	playbackcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/playback"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/outbox"
)

// Consumer names, which distinguish this module's reactions in
// processed_events.
const (
	consumerPublished      = "recommendations.video-published"
	consumerUpdated        = "recommendations.video-updated"
	consumerVisibility     = "recommendations.visibility-changed"
	consumerDeleted        = "recommendations.video-deleted"
	consumerView           = "recommendations.view-recorded"
	consumerRating         = "recommendations.rating-changed"
	consumerSubscribed     = "recommendations.subscription-created"
	consumerUnsubscribed   = "recommendations.subscription-deleted"
	consumerChannelUpdated = "recommendations.channel-updated"
	consumerProfileDeleted = "recommendations.profile-deleted"
)

func (m *Module) subscriptions() []subscriber {
	db := m.deps.DB

	return []subscriber{
		{videocontract.SubjectPublished, outbox.On(m.outbox, db, consumerPublished, m.onPublished)},
		{videocontract.SubjectUpdated, outbox.On(m.outbox, db, consumerUpdated, m.onUpdated)},
		{
			videocontract.SubjectVisibilityChanged,
			outbox.On(m.outbox, db, consumerVisibility, m.onVisibility),
		},
		{videocontract.SubjectDeleted, outbox.On(m.outbox, db, consumerDeleted, m.onDeleted)},
		{playbackcontract.SubjectViewRecorded, outbox.On(m.outbox, db, consumerView, m.onView)},
		{
			engagementcontract.SubjectRatingChanged,
			outbox.On(m.outbox, db, consumerRating, m.onRating),
		},
		{
			engagementcontract.SubjectSubscriptionCreated,
			outbox.On(m.outbox, db, consumerSubscribed, m.onSubscribed),
		},
		{
			engagementcontract.SubjectSubscriptionDeleted,
			outbox.On(m.outbox, db, consumerUnsubscribed, m.onUnsubscribed),
		},
		{
			userscontract.SubjectChannelUpdated,
			outbox.On(m.outbox, db, consumerChannelUpdated, m.onChannelUpdated),
		},
		{
			userscontract.SubjectProfileDeleted,
			outbox.On(m.outbox, db, consumerProfileDeleted, m.onProfileDeleted),
		},
	}
}

func parseID(field, raw string) (uuid.UUID, error) {
	id, err := uuid.Parse(raw)
	if err != nil {
		return uuid.UUID{}, bus.Permanent(fmt.Errorf("%s: %w", field, err))
	}

	return id, nil
}

func parseOptionalID(field, raw string) (*uuid.UUID, error) {
	if raw == "" {
		return nil, nil
	}
	id, err := parseID(field, raw)

	return &id, err
}

// occurred is when the event's change happened: its payload's occurred_at,
// or the envelope's when the payload omits it.
func occurred(ts *timestamppb.Timestamp, msg bus.Message) time.Time {
	if ts.IsValid() && !ts.AsTime().IsZero() && ts.AsTime().Unix() != 0 {
		return ts.AsTime()
	}

	return msg.OccurredAt
}

// staleness records how old an event that changes a viewer model is when
// it is applied.
func (m *Module) staleness(ctx context.Context, at time.Time, kind string) {
	m.metrics.SignalsStaleness.Record(ctx, max(m.now().Sub(at), 0).Seconds(),
		metric.WithAttributes(attribute.String("event", kind)))
}

func visibility(v videocontract.Visibility) models.Visibility {
	switch v {
	case videocontract.Visibility_VISIBILITY_PUBLIC:
		return models.VisibilityPublic
	case videocontract.Visibility_VISIBILITY_UNLISTED:
		return models.VisibilityUnlisted
	default:
		// Unknown is treated as private: the pool must not guess a video
		// into public view.
		return models.VisibilityPrivate
	}
}

func (m *Module) onPublished(
	ctx context.Context, tx *sql.Tx, msg bus.Message, ev *videocontract.VideoPublished,
) error {
	video, err := parseID("video_id", ev.GetVideoId())
	if err != nil {
		return err
	}
	channel, err := parseID("channel_id", ev.GetChannelId())
	if err != nil {
		return err
	}
	category, err := parseOptionalID("category_id", ev.GetCategoryId())
	if err != nil {
		return err
	}
	at := occurred(ev.GetOccurredAt(), msg)
	published := at
	if ev.GetPublishedAt().IsValid() && ev.GetPublishedAt().AsTime().Unix() != 0 {
		published = ev.GetPublishedAt().AsTime()
	}

	return m.store.ApplyPublished(ctx, tx, services.Published{
		VideoID: video, ChannelID: channel, CategoryID: category,
		DurationSeconds: ev.GetDurationSeconds(), PublishedAt: published,
		Visibility: visibility(ev.GetVisibility()), OccurredAt: at,
	})
}

func (m *Module) onUpdated(
	ctx context.Context, tx *sql.Tx, msg bus.Message, ev *videocontract.VideoUpdated,
) error {
	video, err := parseID("video_id", ev.GetVideoId())
	if err != nil {
		return err
	}
	category, err := parseOptionalID("category_id", ev.GetCategoryId())
	if err != nil {
		return err
	}

	return m.store.ApplyUpdated(ctx, tx, video, category, ev.GetDurationSeconds(),
		occurred(ev.GetOccurredAt(), msg))
}

func (m *Module) onVisibility(
	ctx context.Context, tx *sql.Tx, msg bus.Message, ev *videocontract.VideoVisibilityChanged,
) error {
	video, err := parseID("video_id", ev.GetVideoId())
	if err != nil {
		return err
	}
	channel, err := parseOptionalID("channel_id", ev.GetChannelId())
	if err != nil {
		return err
	}

	return m.store.ApplyVisibility(ctx, tx, video, channel, visibility(ev.GetCurrent()),
		occurred(ev.GetOccurredAt(), msg))
}

func (m *Module) onDeleted(
	ctx context.Context, tx *sql.Tx, msg bus.Message, ev *videocontract.VideoDeleted,
) error {
	video, err := parseID("video_id", ev.GetVideoId())
	if err != nil {
		return err
	}

	return m.store.ApplyDeleted(ctx, tx, video, occurred(ev.GetOccurredAt(), msg))
}

func (m *Module) onView(
	ctx context.Context, tx *sql.Tx, msg bus.Message, ev *playbackcontract.PlaybackViewRecorded,
) error {
	video, err := parseID("video_id", ev.GetVideoId())
	if err != nil {
		return err
	}
	channel, err := parseOptionalID("channel_id", ev.GetChannelId())
	if err != nil {
		return err
	}
	viewer, err := parseOptionalID("viewer_id", ev.GetViewerId())
	if err != nil {
		return err
	}
	if viewer == nil && ev.GetClientId() == "" {
		return bus.Permanent(fmt.Errorf("view of %s names neither a viewer nor a client", video))
	}
	at := occurred(ev.GetOccurredAt(), msg)
	if viewer != nil {
		m.staleness(ctx, at, "view")
	}

	return m.store.ApplyView(ctx, tx, services.View{
		EventID: msg.ID, VideoID: video, ChannelID: channel, ViewerID: viewer,
		ClientID: ev.GetClientId(), At: at,
	})
}

func rating(r engagementcontract.Rating) services.Rating {
	switch r {
	case engagementcontract.Rating_RATING_LIKE:
		return services.RatingLike
	case engagementcontract.Rating_RATING_DISLIKE:
		return services.RatingDislike
	default:
		return services.RatingNone
	}
}

func (m *Module) onRating(
	ctx context.Context,
	tx *sql.Tx,
	msg bus.Message,
	ev *engagementcontract.EngagementRatingChanged,
) error {
	video, err := parseID("video_id", ev.GetVideoId())
	if err != nil {
		return err
	}
	viewer, err := parseID("viewer_id", ev.GetViewerId())
	if err != nil {
		return err
	}
	at := occurred(ev.GetOccurredAt(), msg)
	m.staleness(ctx, at, "rating")

	return m.store.ApplyRating(
		ctx,
		tx,
		viewer,
		video,
		rating(ev.GetPrevious()),
		rating(ev.GetCurrent()),
		at,
	)
}

func (m *Module) subscription(
	ctx context.Context, tx *sql.Tx, msg bus.Message, channelID, subscriberID string,
	ts *timestamppb.Timestamp, active bool,
) error {
	channel, err := parseID("channel_id", channelID)
	if err != nil {
		return err
	}
	viewer, err := parseID("subscriber_id", subscriberID)
	if err != nil {
		return err
	}
	at := occurred(ts, msg)
	m.staleness(ctx, at, "subscription")

	return m.store.ApplySubscription(ctx, tx, viewer, channel, active, at)
}

func (m *Module) onSubscribed(
	ctx context.Context,
	tx *sql.Tx,
	msg bus.Message,
	ev *engagementcontract.EngagementSubscriptionCreated,
) error {
	return m.subscription(
		ctx,
		tx,
		msg,
		ev.GetChannelId(),
		ev.GetSubscriberId(),
		ev.GetOccurredAt(),
		true,
	)
}

func (m *Module) onUnsubscribed(
	ctx context.Context,
	tx *sql.Tx,
	msg bus.Message,
	ev *engagementcontract.EngagementSubscriptionDeleted,
) error {
	return m.subscription(
		ctx,
		tx,
		msg,
		ev.GetChannelId(),
		ev.GetSubscriberId(),
		ev.GetOccurredAt(),
		false,
	)
}

// onChannelUpdated acknowledges a channel change. The payload names the
// fields that changed and carries none of their values, and this module
// keeps no channel features beyond the identifiers the video events give
// it, so there is nothing to refresh: the handler validates the event and
// records it as processed.
func (m *Module) onChannelUpdated(
	_ context.Context, _ *sql.Tx, _ bus.Message, ev *userscontract.UsersChannelUpdated,
) error {
	_, err := parseID("channel_id", ev.GetChannelId())

	return err
}

// onProfileDeleted erases the viewer's signals, sources and suppressions.
func (m *Module) onProfileDeleted(
	ctx context.Context, tx *sql.Tx, _ bus.Message, ev *userscontract.UsersProfileDeleted,
) error {
	user, err := parseID("user_id", ev.GetUserId())
	if err != nil {
		return err
	}
	channels := make([]uuid.UUID, 0, len(ev.GetChannelIds()))
	for _, raw := range ev.GetChannelIds() {
		id, err := parseID("channel_ids", raw)
		if err != nil {
			return err
		}
		channels = append(channels, id)
	}

	return m.store.DeleteViewer(ctx, tx, user, channels)
}
