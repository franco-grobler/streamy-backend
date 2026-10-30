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
	playbackcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/playback"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
)

// The catalogue keeps the newest publication, ignores a stale one, and a
// deletion — even one that arrives before the publication — retires the
// video for good.
func TestCatalogueOrdering(t *testing.T) {
	e := at.New(t)
	video, channel := uuid.NewV7(), uuid.NewV7()
	published := func(duration int32, when time.Time) *videocontract.VideoPublished {
		return &videocontract.VideoPublished{
			VideoId: video.String(), ChannelId: channel.String(), DurationSeconds: duration,
			PublishedAt: timestamppb.New(when), OccurredAt: timestamppb.New(when),
		}
	}
	duration := func() int64 {
		return e.Count(
			t,
			`select duration_seconds from analytics.videos where video_id = $1`,
			video,
		)
	}

	at.Apply(
		t,
		e,
		videocontract.SubjectPublished,
		published(60, at.Start),
		e.Service.OnVideoPublished,
	)
	at.Apply(t, e, videocontract.SubjectPublished, published(30, at.Start.Add(-time.Hour)),
		e.Service.OnVideoPublished)
	assert.Equal(t, int64(60), duration(), "a stale publication is ignored")
	at.Apply(t, e, videocontract.SubjectPublished, published(90, at.Start.Add(time.Hour)),
		e.Service.OnVideoPublished)
	assert.Equal(t, int64(90), duration())

	view(t, e, video, at.Start)
	assert.Equal(t, int64(1), e.Count(t, `select count(*) from analytics.realtime_views`))
	at.Apply(
		t,
		e,
		videocontract.SubjectDeleted,
		&videocontract.VideoDeleted{VideoId: video.String()},
		e.Service.OnVideoDeleted,
	)
	assert.Equal(t, int64(0), e.Count(t, `select count(*) from analytics.realtime_views`))
	at.Apply(t, e, videocontract.SubjectPublished, published(10, at.Start.Add(2*time.Hour)),
		e.Service.OnVideoPublished)
	assert.Equal(t, int64(90), duration(), "a deleted video is not revived")

	early := uuid.NewV7()
	at.Apply(
		t,
		e,
		videocontract.SubjectDeleted,
		&videocontract.VideoDeleted{VideoId: early.String()},
		e.Service.OnVideoDeleted,
	)
	at.Apply(t, e, videocontract.SubjectPublished, &videocontract.VideoPublished{
		VideoId: early.String(), ChannelId: channel.String(), DurationSeconds: 5,
	}, e.Service.OnVideoPublished)
	assert.Equal(t, int64(1), e.Count(t, `select count(*) from analytics.videos
		where video_id = $1 and deleted_at is not null and duration_seconds = 0`, early))

	for _, p := range []*videocontract.VideoPublished{{VideoId: "x"}, {VideoId: video.String()}} {
		at.Apply(t, e, videocontract.SubjectPublished, p, e.Service.OnVideoPublished)
	}
	at.Apply(t, e, videocontract.SubjectDeleted, &videocontract.VideoDeleted{VideoId: "x"},
		e.Service.OnVideoDeleted)
}

// A deleted profile's events are erased; anonymous heartbeats stay.
func TestProfileDeletedErasesRawEvents(t *testing.T) {
	e := at.New(t)
	viewer, other := uuid.NewV7(), uuid.NewV7()
	session := uuid.NewV7()
	e.Ingest(t, playbackcontract.SubjectSessionStarted, &playbackcontract.PlaybackSessionStarted{
		SessionId: session.String(), ViewerId: viewer.String(),
	})
	e.Ingest(t, playbackcontract.SubjectHeartbeatRecorded,
		heartbeats(session, uuid.NewV7(), at.Start, time.Second, 3, nil))
	e.Ingest(t, userscontract.SubjectProfileCreated, &userscontract.UsersProfileCreated{
		UserId: other.String(),
	})

	at.Apply(t, e, userscontract.SubjectProfileDeleted,
		&userscontract.UsersProfileDeleted{UserId: viewer.String()}, e.Service.OnProfileDeleted)
	assert.Equal(t, int64(0), raw(t, e, models.KindSession))
	assert.Equal(t, int64(3), raw(t, e, models.KindHeartbeat))
	assert.Equal(t, int64(1), raw(t, e, models.KindProfile))

	at.Apply(t, e, userscontract.SubjectProfileDeleted,
		&userscontract.UsersProfileDeleted{UserId: "x"}, e.Service.OnProfileDeleted)

	n, err := e.Service.RawCount(t.Context(), models.KindHeartbeat)
	require.NoError(t, err)
	assert.Equal(t, int64(3), n)
}

// Beacons are rate-limited per client, and implausible ones rejected.
func TestBeacons(t *testing.T) {
	config := at.TestConfig()
	config.Beacons.PerMinute = 3
	e := at.NewWith(t, config)
	ctx := t.Context()
	video := uuid.NewV7()
	now := e.Clock.Now()

	accepted, rejected, err := e.Service.RecordBeacons(ctx, nil, "c", []models.Beacon{
		{Kind: models.KindImpression, OccurredAt: now, VideoID: &video, Surface: "feed"},
		{Kind: models.KindShare, OccurredAt: now},
		{Kind: models.KindImpression, OccurredAt: now.Add(48 * time.Hour), VideoID: &video},
	})
	require.NoError(t, err)
	assert.Equal(t, 1, accepted)
	assert.Equal(t, 2, rejected)

	_, _, err = e.Service.RecordBeacons(ctx, nil, "c", []models.Beacon{
		{Kind: models.KindShare, OccurredAt: now, VideoID: &video},
	})
	require.ErrorIs(t, err, models.ErrRateLimited, "three a minute")
	_, _, err = e.Service.RecordBeacons(ctx, nil, "other", []models.Beacon{
		{Kind: models.KindShare, OccurredAt: now, VideoID: &video},
	})
	require.NoError(t, err, "the limit is per client")

	e.Clock.Advance(time.Minute)
	_, _, err = e.Service.RecordBeacons(ctx, nil, "c", []models.Beacon{
		{Kind: models.KindShare, OccurredAt: e.Clock.Now(), VideoID: &video},
	})
	require.NoError(t, err, "a new minute")

	require.Eventually(t, func() bool { return raw(t, e, models.KindShare) == 2 },
		5*time.Second, 10*time.Millisecond)
}

// A full buffer turns beacons away rather than queueing without bound.
func TestBeaconsWhenTheBufferIsFull(t *testing.T) {
	e := at.New(t)
	config := e.Config
	config.Ingest.Queue = 1
	svc := e.Build(t, config)
	video := uuid.NewV7()
	beacon := []models.Beacon{{Kind: models.KindShare, OccurredAt: e.Clock.Now(), VideoID: &video}}

	_, _, err := svc.RecordBeacons(t.Context(), nil, "c", beacon)
	require.NoError(t, err)
	_, _, err = svc.RecordBeacons(t.Context(), nil, "c", beacon)
	require.ErrorIs(t, err, models.ErrRateLimited)
}
