package services_test

import (
	"context"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"google.golang.org/protobuf/types/known/timestamppb"

	at "github.com/franco-grobler/streamy-backend/internal/analytics/analyticstest"
	"github.com/franco-grobler/streamy-backend/internal/analytics/models"
	"github.com/franco-grobler/streamy-backend/internal/analytics/services"
	"github.com/franco-grobler/streamy-backend/pkg/bus"
	commentscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/comments"
	engagementcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/engagement"
	notificationscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/notifications"
	playbackcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/playback"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
)

// heartbeats are n samples of one session, every interval from start,
// advancing position by the interval while playing.
func heartbeats(
	session, video uuid.UUID,
	start time.Time,
	interval time.Duration,
	n int,
	paused func(i int) bool,
) *playbackcontract.PlaybackHeartbeatRecorded {
	out := &playbackcontract.PlaybackHeartbeatRecorded{}
	position := 0.0
	for i := range n {
		p := paused != nil && paused(i)
		out.Heartbeats = append(out.Heartbeats, &playbackcontract.Heartbeat{
			SessionId: session.String(), VideoId: video.String(), PositionSeconds: position,
			Paused: p, Quality: "720p",
			RecordedAt: timestamppb.New(start.Add(time.Duration(i) * interval)),
		})
		if !p {
			position += interval.Seconds()
		}
	}

	return out
}

func raw(t *testing.T, e *at.Env, kind models.Kind) int64 {
	t.Helper()
	return e.Count(t, `select count(*) from analytics.raw_events where kind = $1`, string(kind))
}

// Every subject becomes the raw rows it should, with its own time, and a
// redelivery adds nothing — not to the raw store and not to the realtime
// window.
func TestIngestEverySubject(t *testing.T) {
	e := at.New(t)
	now := e.Clock.Now()
	video, channel, viewer := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	session := uuid.NewV7()

	e.Ingest(t, playbackcontract.SubjectSessionStarted, &playbackcontract.PlaybackSessionStarted{
		SessionId: session.String(), VideoId: video.String(), ViewerId: viewer.String(),
		Device: playbackcontract.Device_DEVICE_TV, Country: "ZA",
		OccurredAt: timestamppb.New(now.Add(-time.Minute)),
	})
	hb := e.Ingest(t, playbackcontract.SubjectHeartbeatRecorded,
		heartbeats(session, video, now.Add(-time.Minute), 10*time.Second, 5, nil))
	view := e.Ingest(
		t,
		playbackcontract.SubjectViewRecorded,
		&playbackcontract.PlaybackViewRecorded{
			SessionId: session.String(), VideoId: video.String(), ChannelId: channel.String(),
			ViewerId: viewer.String(),
		},
	)
	e.Ingest(
		t,
		engagementcontract.SubjectRatingChanged,
		&engagementcontract.EngagementRatingChanged{
			VideoId: video.String(), ViewerId: viewer.String(),
			Previous: engagementcontract.Rating_RATING_DISLIKE,
			Current:  engagementcontract.Rating_RATING_LIKE,
		},
	)
	e.Ingest(t, engagementcontract.SubjectSubscriptionCreated,
		&engagementcontract.EngagementSubscriptionCreated{
			ChannelId: channel.String(), SubscriberId: viewer.String(),
		})
	e.Ingest(t, engagementcontract.SubjectSubscriptionDeleted,
		&engagementcontract.EngagementSubscriptionDeleted{
			ChannelId: channel.String(), SubscriberId: viewer.String(),
		})
	e.Ingest(t, commentscontract.SubjectCommentCreated, &commentscontract.CommentsCommentCreated{
		CommentId: uuid.NewV7().String(), VideoId: video.String(), VideoChannelId: channel.String(),
	})
	e.Ingest(t, commentscontract.SubjectCommentDeleted, &commentscontract.CommentsCommentDeleted{
		CommentId: uuid.NewV7().String(), VideoId: video.String(), VideoChannelId: channel.String(),
	})
	e.Ingest(t, notificationscontract.SubjectNotificationSent,
		&notificationscontract.NotificationsNotificationSent{
			Kind: notificationscontract.Kind_KIND_VIDEO_PUBLISHED, SubjectId: video.String(),
			ChannelId: channel.String(), RecipientCount: 1000,
		})
	e.Ingest(t, notificationscontract.SubjectNotificationSent,
		&notificationscontract.NotificationsNotificationSent{
			Kind: notificationscontract.Kind_KIND_NEW_SUBSCRIBER, SubjectId: viewer.String(),
			RecipientCount: 1,
		})
	e.Ingest(t, userscontract.SubjectProfileCreated, &userscontract.UsersProfileCreated{
		UserId: viewer.String(), Country: "ZA",
	})
	e.Ingest(t, userscontract.SubjectChannelCreated, &userscontract.UsersChannelCreated{
		ChannelId: channel.String(), UserId: viewer.String(), Handle: "@viewer",
	})

	for kind, want := range map[models.Kind]int64{
		models.KindSession: 1, models.KindHeartbeat: 5, models.KindView: 1, models.KindRating: 1,
		models.KindSubscribe: 1, models.KindUnsubscribe: 1, models.KindComment: 1,
		models.KindUncomment: 1, models.KindNotification: 2, models.KindProfile: 1,
		models.KindChannel: 1,
	} {
		assert.Equal(t, want, raw(t, e, kind), kind)
	}

	assert.Equal(t, int64(1), e.Count(t, `select count(*) from analytics.raw_events
		where kind = 'session' and label = 'ZA' and device = 'tv' and user_id = $1`, viewer))
	assert.Equal(t, int64(1), e.Count(t, `select count(*) from analytics.raw_events
		where kind = 'rating' and likes = 1 and dislikes = -1`))
	assert.Equal(t, int64(1), e.Count(t, `select count(*) from analytics.raw_events
		where kind = 'heartbeat' and seq = 4 and position_seconds = 40 and playing
			and label = '720p' and occurred_at = $1`, now.Add(-time.Minute+40*time.Second)))
	assert.Equal(t, int64(1), e.Count(t, `select count(*) from analytics.raw_events
		where kind = 'notification' and amount = 1000 and video_id = $1`, video))

	rt := func() (views, watched int64) {
		require.NoError(t, e.DB.QueryRow(`select coalesce(sum(views), 0),
			coalesce(sum(watch_seconds), 0) from analytics.realtime_views`).Scan(&views, &watched))
		return views, watched
	}
	views, watched := rt()
	assert.Equal(t, int64(1), views)
	assert.Equal(t, int64(50), watched, "five playing samples at the nominal ten seconds")

	// Redelivered, the firehose and the view change nothing.
	e.Deliver(t, hb)
	e.Deliver(t, view)
	assert.Equal(t, int64(5), raw(t, e, models.KindHeartbeat))
	assert.Equal(t, int64(1), raw(t, e, models.KindView))
	views, watched = rt()
	assert.Equal(t, int64(1), views)
	assert.Equal(t, int64(50), watched)
}

// A payload that does not decode is dead-lettered, not retried.
func TestIngestDropsAMalformedPayload(t *testing.T) {
	e := at.New(t)
	handler := e.Service.IngestHandlers()[playbackcontract.SubjectHeartbeatRecorded]

	err := handler(t.Context(), bus.Message{
		ID: uuid.NewV7(), Subject: playbackcontract.SubjectHeartbeatRecorded, Data: []byte{0xff},
	})
	require.Error(t, err)
	assert.Equal(t, int64(0), raw(t, e, models.KindHeartbeat))

	// An empty batch is a no-op.
	e.Ingest(t, playbackcontract.SubjectHeartbeatRecorded,
		&playbackcontract.PlaybackHeartbeatRecorded{})
}

// Concurrent submissions are written in shared flushes, a flush's metrics
// are recorded, and a stopped buffer refuses rather than hangs.
func TestIngestBatchesConcurrentSubmissions(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	previous := otel.GetMeterProvider()
	otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	t.Cleanup(func() { otel.SetMeterProvider(previous) })

	config := at.TestConfig()
	config.Ingest.Linger = 50 * time.Millisecond
	e := at.NewWith(t, config)
	video := uuid.NewV7()

	const senders = 20
	errs := make(chan error, senders)
	for range senders {
		go func() {
			msg := e.Message(t, playbackcontract.SubjectHeartbeatRecorded,
				heartbeats(uuid.NewV7(), video, e.Clock.Now(), time.Second, 10, nil))
			errs <- e.Service.IngestHandlers()[msg.Subject](context.Background(), msg)
		}()
	}
	for range senders {
		require.NoError(t, <-errs)
	}
	assert.Equal(t, int64(200), raw(t, e, models.KindHeartbeat))

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))
	flushes, rows := uint64(0), int64(0)
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			switch m.Name {
			case "streamy.analytics.ingest.batch_size":
				for _, dp := range m.Data.(metricdata.Histogram[int64]).DataPoints {
					flushes += dp.Count
					rows += dp.Sum
				}
			case "streamy.analytics.ingest.lag":
				assert.NotEmpty(t, m.Data.(metricdata.Histogram[float64]).DataPoints)
			}
		}
	}
	assert.Equal(t, int64(200), rows)
	assert.Less(t, flushes, uint64(senders), "twenty messages share fewer flushes")
}

// A stopped buffer refuses submissions, and a cancelled submitter returns.
func TestSubmitAfterStop(t *testing.T) {
	e := at.New(t)
	svc := e.Build(t, e.Config)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err := svc.Submit(ctx, "s", time.Now(), []models.Row{{EventID: uuid.NewV7()}})
	require.ErrorIs(t, err, context.Canceled, "nobody is draining, and the caller gave up")

	stopped, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		svc.RunIngest(stopped)
		close(done)
	}()
	stop()
	<-done

	err = svc.Submit(t.Context(), "s", time.Now(), []models.Row{{EventID: uuid.NewV7()}})
	require.ErrorIs(t, err, models.ErrStopped)
	assert.False(t, svc.Offer("s", []models.Row{{EventID: uuid.NewV7()}}))
	require.NoError(t, svc.Submit(t.Context(), "s", time.Now(), nil), "nothing to submit")
}

// Submissions queued when the buffer stops are refused, not abandoned.
func TestQueuedSubmissionsAreRefusedOnStop(t *testing.T) {
	e := at.New(t)
	config := e.Config
	config.Ingest.Queue = 4
	svc := e.Build(t, config)

	errs := make(chan error, 2)
	for range 2 {
		go func() {
			errs <- svc.Submit(t.Context(), "s", time.Now(), []models.Row{{EventID: uuid.NewV7()}})
		}()
	}
	time.Sleep(50 * time.Millisecond)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	svc.RunIngest(ctx)
	for range 2 {
		assert.ErrorIs(t, <-errs, models.ErrStopped)
	}
}

// Offer refuses rather than blocks when the buffer is full.
func TestOfferWhenFull(t *testing.T) {
	e := at.New(t)
	config := e.Config
	config.Ingest.Queue = 1
	svc := e.Build(t, config)

	assert.True(t, svc.Offer("s", []models.Row{{EventID: uuid.NewV7()}}))
	assert.False(t, svc.Offer("s", []models.Row{{EventID: uuid.NewV7()}}))
}

// A flush that fails is reported to every waiting submitter, so the bus
// redelivers, and counts unacknowledged beacons as dropped.
func TestFlushFailureIsReturned(t *testing.T) {
	e := at.New(t)
	e.Exec(t, `drop table analytics.rollup_windows`)

	err := e.Service.Submit(t.Context(), "s", time.Now(), []models.Row{{
		EventID: uuid.NewV7(), Kind: models.KindView, OccurredAt: e.Clock.Now(),
	}})
	require.Error(t, err)

	assert.True(t, e.Service.Offer(services.SubjectBeacons, []models.Row{{
		EventID: uuid.NewV7(), Kind: models.KindImpression, OccurredAt: e.Clock.Now(),
	}}))
}
