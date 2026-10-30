package services_test

import (
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	at "github.com/franco-grobler/streamy-backend/internal/analytics/analyticstest"
	"github.com/franco-grobler/streamy-backend/internal/analytics/models"
	commentscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/comments"
	engagementcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/engagement"
	playbackcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/playback"
)

type hourly struct {
	views, likes, dislikes, comments, impressions, clicks, shares int64
	watch                                                         float64
	channel                                                       *uuid.UUID
}

func readHourly(t *testing.T, e *at.Env, video uuid.UUID, hour time.Time) hourly {
	t.Helper()
	var h hourly
	var channel *string
	require.NoError(t, e.DB.QueryRow(`select views, watch_seconds, likes, dislikes, comments,
			impressions, clicks, shares, channel_id
		from analytics.video_hourly where video_id = $1 and hour = $2`, video, hour).Scan(
		&h.views, &h.watch, &h.likes, &h.dislikes, &h.comments, &h.impressions, &h.clicks,
		&h.shares, &channel))
	if channel != nil {
		id := uuid.MustParse(*channel)
		h.channel = &id
	}

	return h
}

// Watch time is the played seconds between samples, excluding paused ones
// and capping silences; views, ratings and comments are counted per hour
// and per day; and the channel comes from the catalogue.
func TestRollupComputesHourlyAndDailyFigures(t *testing.T) {
	e := at.New(t)
	hour := at.Start.Truncate(time.Hour)
	video, channel := uuid.NewV7(), uuid.NewV7()
	e.Publish(t, video, channel, 600)

	// Ten samples ten seconds apart, paused for samples 3 and 4: the
	// intervals after a playing sample count, 7 of 9, so 70 seconds.
	session := uuid.NewV7()
	e.Ingest(t, playbackcontract.SubjectHeartbeatRecorded, heartbeats(session, video,
		hour.Add(time.Minute), 10*time.Second, 10, func(i int) bool { return i == 3 || i == 4 }))
	// A second session goes quiet for five minutes: the silence is capped.
	quiet := uuid.NewV7()
	e.Ingest(
		t,
		playbackcontract.SubjectHeartbeatRecorded,
		&playbackcontract.PlaybackHeartbeatRecorded{
			Heartbeats: []*playbackcontract.Heartbeat{
				{
					SessionId: quiet.String(), VideoId: video.String(),
					RecordedAt: timestamppb.New(hour.Add(10 * time.Minute)),
				},
				{
					SessionId: quiet.String(), VideoId: video.String(), PositionSeconds: 300,
					RecordedAt: timestamppb.New(hour.Add(15 * time.Minute)),
				},
			},
		},
	)
	for range 3 {
		e.Ingest(t, playbackcontract.SubjectViewRecorded, &playbackcontract.PlaybackViewRecorded{
			SessionId: uuid.NewV7().String(), VideoId: video.String(),
			OccurredAt: timestamppb.New(hour.Add(5 * time.Minute)),
		})
	}
	e.Ingest(
		t,
		engagementcontract.SubjectRatingChanged,
		&engagementcontract.EngagementRatingChanged{
			VideoId: video.String(), Current: engagementcontract.Rating_RATING_LIKE,
			Previous: engagementcontract.Rating_RATING_NONE, OccurredAt: timestamppb.New(hour),
		},
	)
	e.Ingest(
		t,
		engagementcontract.SubjectRatingChanged,
		&engagementcontract.EngagementRatingChanged{
			VideoId: video.String(), Current: engagementcontract.Rating_RATING_DISLIKE,
			Previous: engagementcontract.Rating_RATING_NONE, OccurredAt: timestamppb.New(hour),
		},
	)
	e.Ingest(t, commentscontract.SubjectCommentCreated, &commentscontract.CommentsCommentCreated{
		VideoId: video.String(), OccurredAt: timestamppb.New(hour),
	})
	for _, s := range []string{"subscribe", "subscribe", "unsubscribe"} {
		if s == "subscribe" {
			e.Ingest(t, engagementcontract.SubjectSubscriptionCreated,
				&engagementcontract.EngagementSubscriptionCreated{
					ChannelId: channel.String(), OccurredAt: timestamppb.New(hour),
				})
		} else {
			e.Ingest(t, engagementcontract.SubjectSubscriptionDeleted,
				&engagementcontract.EngagementSubscriptionDeleted{
					ChannelId: channel.String(), OccurredAt: timestamppb.New(hour),
				})
		}
	}

	e.RollAll(t)

	h := readHourly(t, e, video, hour)
	assert.Equal(t, int64(3), h.views)
	assert.InDelta(t, 70+30, h.watch, 0.001, "seventy played, thirty for the capped silence")
	assert.Equal(t, int64(1), h.likes)
	assert.Equal(t, int64(1), h.dislikes)
	assert.Equal(t, int64(1), h.comments)
	require.NotNil(t, h.channel)
	assert.Equal(t, channel, *h.channel)

	var views, sessions int64
	var watch float64
	require.NoError(
		t,
		e.DB.QueryRow(`select views, watch_seconds, sessions from analytics.video_daily
		where video_id = $1 and day = '2026-10-28'`, video).Scan(&views, &watch, &sessions),
	)
	assert.Equal(t, int64(3), views)
	assert.InDelta(t, 100, watch, 0.001)
	assert.Equal(t, int64(2), sessions)

	var gained, lost int64
	require.NoError(t, e.DB.QueryRow(`select subscribers_gained, subscribers_lost
		from analytics.channel_daily where channel_id = $1`, channel).Scan(&gained, &lost))
	assert.Equal(t, int64(2), gained)
	assert.Equal(t, int64(1), lost)
	assert.Equal(t, int64(1), e.Count(t, `select count(*) from analytics.channel_hourly
		where channel_id = $1 and subscribers_gained = 2`, channel))

	// Retention: ten buckets of a 600 second video; both sessions start at
	// zero and the first reaches 70 seconds.
	assert.Equal(t, int64(2), e.Count(t, `select sessions from analytics.retention_daily
		where video_id = $1 and bucket = 0`, video))

	// Rolling again with nothing new does nothing, and recomputing gives
	// the same figures rather than doubling them.
	n, err := e.Service.Rollup(t.Context())
	require.NoError(t, err)
	assert.Zero(t, n)
	e.Exec(t, `update analytics.rollup_windows set rolled_version = 0`)
	e.RollAll(t)
	assert.Equal(t, int64(3), readHourly(t, e, video, hour).views)
}

// A view is attributed to the surface of the viewer's last click on the
// video within the window, by user or client, and to external otherwise;
// its geography and device come from its session.
func TestRollupTrafficAndDemographics(t *testing.T) {
	e := at.New(t)
	now := e.Clock.Now()
	video, viewer := uuid.NewV7(), uuid.NewV7()
	e.Publish(t, video, uuid.NewV7(), 60)

	_, _, err := e.Service.RecordBeacons(t.Context(), &viewer, "a", []models.Beacon{
		{
			Kind: models.KindThumbnailClick, OccurredAt: now.Add(-time.Hour), VideoID: &video,
			Surface: "search",
		},
		{
			Kind: models.KindThumbnailClick, OccurredAt: now.Add(-time.Minute), VideoID: &video,
			Surface: "feed",
		},
		{
			Kind: models.KindImpression, OccurredAt: now.Add(-time.Minute), VideoID: &video,
			Surface: "feed",
		},
	})
	require.NoError(t, err)
	_, _, err = e.Service.RecordBeacons(t.Context(), nil, "b", []models.Beacon{
		{
			Kind: models.KindCardClick, OccurredAt: now.Add(-time.Minute), VideoID: &video,
			Surface: "related", ClientID: "anon-1",
		},
	})
	require.NoError(t, err)

	session := uuid.NewV7()
	e.Ingest(t, playbackcontract.SubjectSessionStarted, &playbackcontract.PlaybackSessionStarted{
		SessionId: session.String(), VideoId: video.String(), ViewerId: viewer.String(),
		Country: "ZA", Device: playbackcontract.Device_DEVICE_MOBILE,
		OccurredAt: timestamppb.New(now.Add(-time.Minute)),
	})
	views := []*playbackcontract.PlaybackViewRecorded{
		{SessionId: session.String(), ViewerId: viewer.String()},
		{SessionId: uuid.NewV7().String(), ClientId: "anon-1"},
		{SessionId: uuid.NewV7().String(), ClientId: "anon-2"},
	}
	for _, v := range views {
		v.VideoId = video.String()
		e.Ingest(t, playbackcontract.SubjectViewRecorded, v)
	}

	require.Eventually(t, func() bool {
		return raw(t, e, models.KindImpression) == 1 && raw(t, e, models.KindCardClick) == 1
	},
		5*time.Second, 10*time.Millisecond, "beacons are flushed asynchronously")
	e.RollAll(t)

	traffic := map[string]int64{}
	rows, err := e.DB.Query(`select source, views from analytics.traffic_daily where video_id = $1`,
		video)
	require.NoError(t, err)
	for rows.Next() {
		var (
			source string
			n      int64
		)
		require.NoError(t, rows.Scan(&source, &n))
		traffic[source] = n
	}
	require.NoError(t, rows.Close())
	assert.Equal(t, map[string]int64{"feed": 1, "related": 1, "external": 1}, traffic)

	assert.Equal(t, int64(1), e.Count(t, `select views from analytics.demographic_daily
		where video_id = $1 and dimension = 'country' and value = 'ZA'`, video))
	assert.Equal(t, int64(2), e.Count(t, `select views from analytics.demographic_daily
		where video_id = $1 and dimension = 'country' and value = 'unknown'`, video))
	assert.Equal(t, int64(1), e.Count(t, `select views from analytics.demographic_daily
		where video_id = $1 and dimension = 'device' and value = 'mobile'`, video))

	h := readHourly(t, e, video, now.Truncate(time.Hour).Add(-time.Hour))
	assert.Equal(t, int64(3), h.clicks, "every click fell in the previous hour")
	assert.Equal(t, int64(1), h.impressions)
}

// An event for an hour already rolled up after it closed is late: it is
// counted, re-dirties the window, and the next rollup absorbs it.
func TestLateEventsAreAbsorbed(t *testing.T) {
	e := at.New(t)
	video := uuid.NewV7()
	earlier := at.Start.Add(-3 * time.Hour).Truncate(time.Hour)

	e.Ingest(t, playbackcontract.SubjectViewRecorded, &playbackcontract.PlaybackViewRecorded{
		VideoId: video.String(), OccurredAt: timestamppb.New(earlier.Add(time.Minute)),
	})
	e.RollAll(t)
	assert.Equal(t, int64(1), readHourly(t, e, video, earlier).views)

	written, late, err := e.Service.Ingest(t.Context(), []models.Row{{
		EventID: uuid.NewV7(), Kind: models.KindView, VideoID: &video,
		OccurredAt: earlier.Add(2 * time.Minute),
	}})
	require.NoError(t, err)
	assert.Equal(t, int64(1), written)
	assert.Equal(t, int64(1), late)

	e.RollAll(t)
	assert.Equal(t, int64(2), readHourly(t, e, video, earlier).views)
}

// Two instances rolling at once share the windows rather than repeating
// them, and a window is rolled no more often than its stage allows.
func TestRollupWindowsAreClaimedOnce(t *testing.T) {
	config := at.TestConfig()
	config.Rollup.Batch = 1
	config.Rollup.DailyEvery = time.Hour
	e := at.NewWith(t, config)
	other := e.Build(t, config)
	video := uuid.NewV7()

	for h := range 3 {
		e.Ingest(t, playbackcontract.SubjectViewRecorded, &playbackcontract.PlaybackViewRecorded{
			VideoId:    video.String(),
			OccurredAt: timestamppb.New(at.Start.Add(-time.Duration(h) * time.Hour)),
		})
	}
	assert.Equal(t, int64(4), e.Count(t, `select count(*) from analytics.rollup_windows
		where version > rolled_version`), "three hours and their day")

	a, err := e.Service.Rollup(t.Context())
	require.NoError(t, err)
	b, err := other.Rollup(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, a)
	assert.Equal(t, 1, b)
	assert.Equal(t, int64(2), e.Count(t, `select count(*) from analytics.rollup_windows
		where version = rolled_version`))

	e.RollAll(t)
	// The day was rolled; new events dirty it, but not until DailyEvery
	// has passed is it rolled again.
	e.Ingest(t, playbackcontract.SubjectViewRecorded, &playbackcontract.PlaybackViewRecorded{
		VideoId: video.String(), OccurredAt: timestamppb.New(at.Start),
	})
	e.RollAll(t)
	assert.Equal(t, int64(1), e.Count(t, `select count(*) from analytics.rollup_windows
		where kind = 'day' and version > rolled_version`))
	e.Clock.Advance(time.Hour)
	e.RollAll(t)
	assert.Equal(t, int64(4), e.Count(t, `select views from analytics.video_daily
		where video_id = $1`, video))
}

// A window whose recomputation fails stays dirty and leased until the lease
// lapses, and the error is reported.
func TestRollupFailureIsReported(t *testing.T) {
	e := at.New(t)
	e.Ingest(t, playbackcontract.SubjectViewRecorded, &playbackcontract.PlaybackViewRecorded{
		VideoId: uuid.NewV7().String(),
	})
	e.Exec(t, `drop table analytics.traffic_daily`)

	_, err := e.Service.Rollup(t.Context())
	require.Error(t, err)
	assert.Equal(t, int64(1), e.Count(t, `select count(*) from analytics.rollup_windows
		where kind = 'day' and version > rolled_version and lease_until is not null`))

	e.Exec(t, `drop table analytics.rollup_windows`)
	_, err = e.Service.Rollup(t.Context())
	require.Error(t, err)
}
