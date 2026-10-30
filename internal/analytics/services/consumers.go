package services

import (
	"context"
	"database/sql"
	"time"
	"uuid"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"google.golang.org/protobuf/proto"

	"github.com/franco-grobler/streamy-backend/internal/analytics"
	"github.com/franco-grobler/streamy-backend/internal/analytics/models"
	"github.com/franco-grobler/streamy-backend/pkg/bus"
	commentscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/comments"
	engagementcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/engagement"
	notificationscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/notifications"
	playbackcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/playback"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
)

// Ingest consumers decode a message into raw rows and submit them to the
// buffer. They are plain bus handlers rather than outbox consumers: the raw
// store's key, not the processed-events table, is what makes a redelivery
// harmless, which keeps the firehose to one write per flush instead of one
// per message.

// rows is a decoder from a message to the raw rows it contributes.
type rows[PT proto.Message] func(msg bus.Message, p PT) []models.Row

// ingestHandler adapts a decoder to a bus handler that submits its rows and
// returns once they are persisted. A payload that does not decode is
// dropped, counted, and dead-lettered rather than retried.
func ingestHandler[T any, PT interface {
	*T
	proto.Message
}](s *Service, decode rows[PT]) bus.Handler {
	return func(ctx context.Context, msg bus.Message) error {
		payload, err := bus.Decode[T, PT](msg)
		if err != nil {
			analytics.IngestDropped.Add(ctx, 1,
				metric.WithAttributes(attribute.String("subject", msg.Subject)))
			return bus.Permanent(err)
		}

		return s.Submit(ctx, msg.Subject, msg.OccurredAt, decode(msg, payload))
	}
}

func ptr[T any](v T) *T { return &v }

// base is the row every event starts from.
func base(msg bus.Message, kind models.Kind, at time.Time) models.Row {
	return models.Row{EventID: msg.ID, Kind: kind, OccurredAt: at}
}

func sessionRows(msg bus.Message, p *playbackcontract.PlaybackSessionStarted) []models.Row {
	r := base(msg, models.KindSession, occurredAt(p.GetOccurredAt(), msg))
	r.SessionID, r.VideoID = optionalID(p.GetSessionId()), optionalID(p.GetVideoId())
	r.UserID, r.ClientID = optionalID(p.GetViewerId()), p.GetClientId()
	r.Label = p.GetCountry()
	if p.GetDevice() != playbackcontract.Device_DEVICE_UNSPECIFIED {
		r.Device = deviceName(p.GetDevice())
	}

	return []models.Row{r}
}

// deviceName is the reported name of a device.
func deviceName(d playbackcontract.Device) string {
	switch d {
	case playbackcontract.Device_DEVICE_WEB:
		return "web"
	case playbackcontract.Device_DEVICE_MOBILE:
		return "mobile"
	case playbackcontract.Device_DEVICE_TABLET:
		return "tablet"
	case playbackcontract.Device_DEVICE_TV:
		return "tv"
	}

	return "other"
}

// heartbeatRows turns one firehose message into a row per sample, each at
// the time the player took it.
func heartbeatRows(msg bus.Message, p *playbackcontract.PlaybackHeartbeatRecorded) []models.Row {
	out := make([]models.Row, 0, len(p.GetHeartbeats()))
	for i, h := range p.GetHeartbeats() {
		r := base(msg, models.KindHeartbeat, occurredAt(h.GetRecordedAt(), msg))
		r.Seq = int32(min(i, 1<<31-1))
		r.SessionID, r.VideoID = optionalID(h.GetSessionId()), optionalID(h.GetVideoId())
		r.Position = ptr(h.GetPositionSeconds())
		r.Playing = ptr(!h.GetPaused() && !h.GetBuffering())
		r.Label = h.GetQuality()
		out = append(out, r)
	}

	return out
}

func viewRows(msg bus.Message, p *playbackcontract.PlaybackViewRecorded) []models.Row {
	r := base(msg, models.KindView, occurredAt(p.GetOccurredAt(), msg))
	r.SessionID, r.VideoID = optionalID(p.GetSessionId()), optionalID(p.GetVideoId())
	r.ChannelID, r.UserID = optionalID(p.GetChannelId()), optionalID(p.GetViewerId())
	r.ClientID = p.GetClientId()

	return []models.Row{r}
}

// ratingDelta is what a change of rating does to one counter.
func ratingDelta(previous, current, of engagementcontract.Rating) int16 {
	var d int16
	if current == of {
		d++
	}
	if previous == of {
		d--
	}

	return d
}

func ratingRows(msg bus.Message, p *engagementcontract.EngagementRatingChanged) []models.Row {
	r := base(msg, models.KindRating, occurredAt(p.GetOccurredAt(), msg))
	r.VideoID, r.UserID = optionalID(p.GetVideoId()), optionalID(p.GetViewerId())
	like, dislike := engagementcontract.Rating_RATING_LIKE, engagementcontract.Rating_RATING_DISLIKE
	r.Likes = ptr(ratingDelta(p.GetPrevious(), p.GetCurrent(), like))
	r.Dislikes = ptr(ratingDelta(p.GetPrevious(), p.GetCurrent(), dislike))

	return []models.Row{r}
}

func subscribedRows(
	msg bus.Message,
	p *engagementcontract.EngagementSubscriptionCreated,
) []models.Row {
	r := base(msg, models.KindSubscribe, occurredAt(p.GetOccurredAt(), msg))
	r.ChannelID, r.UserID = optionalID(p.GetChannelId()), optionalID(p.GetSubscriberId())

	return []models.Row{r}
}

func unsubscribedRows(
	msg bus.Message,
	p *engagementcontract.EngagementSubscriptionDeleted,
) []models.Row {
	r := base(msg, models.KindUnsubscribe, occurredAt(p.GetOccurredAt(), msg))
	r.ChannelID, r.UserID = optionalID(p.GetChannelId()), optionalID(p.GetSubscriberId())

	return []models.Row{r}
}

func commentRows(msg bus.Message, p *commentscontract.CommentsCommentCreated) []models.Row {
	r := base(msg, models.KindComment, occurredAt(p.GetOccurredAt(), msg))
	r.VideoID, r.ChannelID = optionalID(p.GetVideoId()), optionalID(p.GetVideoChannelId())

	return []models.Row{r}
}

func uncommentRows(msg bus.Message, p *commentscontract.CommentsCommentDeleted) []models.Row {
	r := base(msg, models.KindUncomment, occurredAt(p.GetOccurredAt(), msg))
	r.VideoID, r.ChannelID = optionalID(p.GetVideoId()), optionalID(p.GetVideoChannelId())

	return []models.Row{r}
}

func notificationRows(
	msg bus.Message,
	p *notificationscontract.NotificationsNotificationSent,
) []models.Row {
	r := base(msg, models.KindNotification, occurredAt(p.GetOccurredAt(), msg))
	r.ChannelID, r.Label = optionalID(p.GetChannelId()), p.GetKind().String()
	r.Amount = ptr(p.GetRecipientCount())
	if p.GetKind() == notificationscontract.Kind_KIND_VIDEO_PUBLISHED {
		r.VideoID = optionalID(p.GetSubjectId())
	}

	return []models.Row{r}
}

func profileRows(msg bus.Message, p *userscontract.UsersProfileCreated) []models.Row {
	r := base(msg, models.KindProfile, occurredAt(p.GetOccurredAt(), msg))
	r.UserID, r.Label = optionalID(p.GetUserId()), p.GetCountry()

	return []models.Row{r}
}

func channelRows(msg bus.Message, p *userscontract.UsersChannelCreated) []models.Row {
	r := base(msg, models.KindChannel, occurredAt(p.GetOccurredAt(), msg))
	r.ChannelID, r.UserID = optionalID(p.GetChannelId()), optionalID(p.GetUserId())
	r.Label = p.GetHandle()

	return []models.Row{r}
}

// IngestHandlers are the bus handlers for every subject that feeds the raw
// store, keyed by subject.
func (s *Service) IngestHandlers() map[string]bus.Handler {
	return map[string]bus.Handler{
		playbackcontract.SubjectSessionStarted:        ingestHandler(s, sessionRows),
		playbackcontract.SubjectHeartbeatRecorded:     ingestHandler(s, heartbeatRows),
		playbackcontract.SubjectViewRecorded:          ingestHandler(s, viewRows),
		engagementcontract.SubjectRatingChanged:       ingestHandler(s, ratingRows),
		engagementcontract.SubjectSubscriptionCreated: ingestHandler(s, subscribedRows),
		engagementcontract.SubjectSubscriptionDeleted: ingestHandler(s, unsubscribedRows),
		commentscontract.SubjectCommentCreated:        ingestHandler(s, commentRows),
		commentscontract.SubjectCommentDeleted:        ingestHandler(s, uncommentRows),
		notificationscontract.SubjectNotificationSent: ingestHandler(s, notificationRows),
		userscontract.SubjectProfileCreated:           ingestHandler(s, profileRows),
		userscontract.SubjectChannelCreated:           ingestHandler(s, channelRows),
	}
}

// OnVideoPublished records the video in the catalogue, which rollups read
// to attribute a video to its channel and to bucket retention by duration.
// An event older than the one applied is ignored.
func (s *Service) OnVideoPublished(
	ctx context.Context,
	tx *sql.Tx,
	msg bus.Message,
	p *videocontract.VideoPublished,
) error {
	video, ok1 := parseID(p.GetVideoId())
	channel, ok2 := parseID(p.GetChannelId())
	if !ok1 || !ok2 {
		s.logger.WarnContext(ctx, "video.published names no valid video or channel",
			"video_id", p.GetVideoId())
		return nil
	}

	var published any
	if p.GetPublishedAt().IsValid() {
		published = p.GetPublishedAt().AsTime()
	}

	_, err := tx.ExecContext(ctx, `insert into analytics.videos
			(video_id, channel_id, duration_seconds, published_at, event_at)
		values ($1, $2, $3, $4, $5)
		on conflict (video_id) do update set channel_id = excluded.channel_id,
			duration_seconds = excluded.duration_seconds,
			published_at = coalesce(excluded.published_at, analytics.videos.published_at),
			event_at = excluded.event_at
		where analytics.videos.event_at <= excluded.event_at
			and analytics.videos.deleted_at is null`,
		video.String(), channel.String(), p.GetDurationSeconds(), published,
		occurredAt(p.GetOccurredAt(), msg))

	return wrap("record published video", err)
}

// OnVideoDeleted retires a video's series: it leaves reports, its realtime
// window is dropped, and a publication arriving after the deletion cannot
// revive it. Its rollups stay, as a channel's history.
func (s *Service) OnVideoDeleted(
	ctx context.Context,
	tx *sql.Tx,
	msg bus.Message,
	p *videocontract.VideoDeleted,
) error {
	video, ok := parseID(p.GetVideoId())
	if !ok {
		s.logger.WarnContext(ctx, "video.deleted names no valid video", "video_id", p.GetVideoId())
		return nil
	}
	channel := optionalID(p.GetChannelId())
	if channel == nil {
		channel = &uuid.UUID{}
	}
	at := occurredAt(p.GetOccurredAt(), msg)

	if _, err := tx.ExecContext(ctx, `insert into analytics.videos
			(video_id, channel_id, deleted_at, event_at) values ($1, $2, $3, $3)
		on conflict (video_id) do update set deleted_at = excluded.deleted_at,
			event_at = greatest(analytics.videos.event_at, excluded.event_at)`,
		video.String(), channel.String(), at); err != nil {
		return wrap("retire video", err)
	}

	_, err := tx.ExecContext(ctx,
		`delete from analytics.realtime_views where video_id = $1`, video.String())

	return wrap("retire video", err)
}

// OnProfileDeleted erases the user's raw events: everything that names
// them. Heartbeats carry only a session, and the session's start — the
// one row linking it to the viewer — is erased, so what remains is
// anonymous. Rollups are aggregates and stay.
func (s *Service) OnProfileDeleted(
	ctx context.Context,
	tx *sql.Tx,
	_ bus.Message,
	p *userscontract.UsersProfileDeleted,
) error {
	user, ok := parseID(p.GetUserId())
	if !ok {
		s.logger.WarnContext(ctx, "profile.deleted names no valid user", "user_id", p.GetUserId())
		return nil
	}

	_, err := tx.ExecContext(ctx,
		`delete from analytics.raw_events where user_id = $1`, user.String())

	return wrap("erase raw events", err)
}

// RawCount counts raw events of a kind, for tests and diagnostics.
func (s *Service) RawCount(ctx context.Context, kind models.Kind) (int64, error) {
	var n int64
	err := s.db.QueryRowContext(ctx,
		`select count(*) from analytics.raw_events where kind = $1`, string(kind)).Scan(&n)

	return n, wrap("count raw events", err)
}
