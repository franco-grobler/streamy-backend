package services_test

import (
	"context"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	at "github.com/franco-grobler/streamy-backend/internal/analytics/analyticstest"
	"github.com/franco-grobler/streamy-backend/internal/analytics/models"
	"github.com/franco-grobler/streamy-backend/internal/analytics/services"
	engagementcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/engagement"
	playbackcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/playback"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
)

func date(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }

func view(t *testing.T, e *at.Env, video uuid.UUID, when time.Time) {
	t.Helper()
	e.Ingest(t, playbackcontract.SubjectViewRecorded, &playbackcontract.PlaybackViewRecorded{
		SessionId: uuid.NewV7().String(), VideoId: video.String(),
		OccurredAt: timestamppb.New(when),
	})
}

func TestPeriod(t *testing.T) {
	e := at.New(t)
	ctx := t.Context()

	p, err := e.Service.Period(ctx, date(2026, 10, 1), date(2026, 10, 28), "")
	require.NoError(t, err)
	assert.Equal(t, models.Day, p.Granularity)
	assert.Equal(t, 28, p.Days())
	assert.False(t, p.Approximate)

	p, err = e.Service.Period(ctx, date(2026, 10, 27), date(2026, 10, 28), models.Hour)
	require.NoError(t, err)
	assert.Equal(t, models.Hour, p.Granularity, "recent enough for hourly rollups")

	p, err = e.Service.Period(ctx, date(2026, 9, 1), date(2026, 10, 28), models.Hour)
	require.NoError(t, err)
	assert.Equal(t, models.Day, p.Granularity, "too far back for hourly rollups")

	_, err = e.Service.Period(ctx, date(2026, 10, 28), date(2026, 10, 1), models.Day)
	var invalid *models.InvalidError
	require.ErrorAs(t, err, &invalid)
	assert.Equal(t, "to", invalid.Field)
	assert.NotEmpty(t, invalid.Error())

	_, err = e.Service.Period(ctx, date(2020, 1, 1), date(2026, 10, 28), models.Day)
	require.ErrorAs(t, err, &invalid)
	assert.Equal(t, "from", invalid.Field)

	view(t, e, uuid.NewV7(), at.Start)
	p, err = e.Service.Period(ctx, date(2026, 10, 28), date(2026, 10, 28), models.Day)
	require.NoError(t, err)
	assert.True(t, p.Approximate, "events not yet rolled up")
}

// A channel's overview sums its videos' rollups with its subscriber
// changes, at either granularity.
func TestChannelOverviewAndSubscribers(t *testing.T) {
	e := at.New(t)
	ctx := t.Context()
	channel := uuid.NewV7()
	a, b := uuid.NewV7(), uuid.NewV7()
	e.Publish(t, a, channel, 100)
	e.Publish(t, b, channel, 100)
	e.Publish(t, uuid.NewV7(), uuid.NewV7(), 100) // Someone else's.

	view(t, e, a, at.Start.Add(-25*time.Hour))
	view(t, e, a, at.Start)
	view(t, e, b, at.Start)
	e.Ingest(t, engagementcontract.SubjectSubscriptionCreated,
		&engagementcontract.EngagementSubscriptionCreated{ChannelId: channel.String()})
	e.Ingest(t, engagementcontract.SubjectSubscriptionCreated,
		&engagementcontract.EngagementSubscriptionCreated{
			ChannelId: channel.String(), OccurredAt: timestamppb.New(at.Start.Add(-25 * time.Hour)),
		})
	e.Ingest(t, engagementcontract.SubjectSubscriptionDeleted,
		&engagementcontract.EngagementSubscriptionDeleted{ChannelId: channel.String()})
	e.RollAll(t)

	p, err := e.Service.Period(ctx, date(2026, 10, 27), date(2026, 10, 28), models.Day)
	require.NoError(t, err)
	points, totals, err := e.Service.ChannelOverview(ctx, channel, p)
	require.NoError(t, err)
	assert.Equal(t, int64(3), totals.Views)
	assert.Equal(t, int64(2), totals.SubscribersGained)
	assert.Equal(t, int64(1), totals.SubscribersLost)
	require.Len(t, points, 2)
	assert.Equal(t, date(2026, 10, 27), points[0].At)
	assert.Equal(t, int64(1), points[0].Views)
	assert.Equal(t, int64(1), points[0].SubscribersGained)
	assert.Equal(t, int64(2), points[1].Views)

	hourly, err := e.Service.Period(ctx, date(2026, 10, 28), date(2026, 10, 28), models.Hour)
	require.NoError(t, err)
	points, totals, err = e.Service.ChannelOverview(ctx, channel, hourly)
	require.NoError(t, err)
	assert.Equal(t, int64(2), totals.Views)
	require.Len(t, points, 1)
	assert.Equal(t, at.Start, points[0].At)

	subs, total, err := e.Service.ChannelSubscribers(ctx, channel, p)
	require.NoError(t, err)
	assert.Len(t, subs, 2)
	assert.Equal(t, int64(1), total, "two gained, one lost, ever")

	_, totals, err = e.Service.VideoOverview(ctx, a, p)
	require.NoError(t, err)
	assert.Equal(t, int64(2), totals.Views)
}

// A channel's videos are ranked by the sort, paged by keyset, listed even
// without figures, and left out once deleted.
func TestChannelVideos(t *testing.T) {
	e := at.New(t)
	ctx := t.Context()
	channel := uuid.NewV7()
	videos := make([]uuid.UUID, 4)
	for i := range videos {
		videos[i] = uuid.NewV7()
		e.Publish(t, videos[i], channel, 100)
		e.Clock.Advance(time.Minute)
		for range i {
			view(t, e, videos[i], at.Start)
		}
	}
	gone := uuid.NewV7()
	e.Publish(t, gone, channel, 100)
	view(t, e, gone, at.Start)
	at.Apply(t, e, videocontract.SubjectDeleted, &videocontract.VideoDeleted{
		VideoId: gone.String(), ChannelId: channel.String(),
	}, e.Service.OnVideoDeleted)
	e.RollAll(t)

	p, err := e.Service.Period(ctx, date(2026, 10, 28), date(2026, 10, 28), models.Day)
	require.NoError(t, err)

	page, more, err := e.Service.ChannelVideos(ctx, channel, p, models.SortViews, nil, 3)
	require.NoError(t, err)
	assert.True(t, more)
	require.Len(t, page, 3)
	assert.Equal(t, []uuid.UUID{videos[3], videos[2], videos[1]},
		[]uuid.UUID{page[0].VideoID, page[1].VideoID, page[2].VideoID})
	assert.Equal(t, int64(3), page[0].Totals.Views)
	assert.Equal(t, int32(100), page[0].Duration)
	require.NotNil(t, page[0].PublishedAt)

	last := page[2]
	rest, more, err := e.Service.ChannelVideos(ctx, channel, p, models.SortViews,
		&models.VideoCursor{Value: last.SortValue, ID: last.VideoID}, 3)
	require.NoError(t, err)
	assert.False(t, more)
	require.Len(t, rest, 1)
	assert.Equal(t, videos[0], rest[0].VideoID, "listed with no views at all")

	for _, by := range []models.Sort{
		models.SortPublished, models.SortWatchTime,
		models.SortEngagement, "unknown",
	} {
		all, _, err := e.Service.ChannelVideos(ctx, channel, p, by, nil, 10)
		require.NoError(t, err)
		assert.Len(t, all, 4, by)
	}
	newest, _, err := e.Service.ChannelVideos(ctx, channel, p, models.SortPublished, nil, 1)
	require.NoError(t, err)
	assert.Equal(t, videos[3], newest[0].VideoID)
}

// Retention divides each bucket's sessions by the sessions that played.
func TestRetentionCurve(t *testing.T) {
	e := at.New(t)
	ctx := t.Context()
	video := uuid.NewV7()
	e.Publish(t, video, uuid.NewV7(), 100)

	// One session watches all 100 seconds, another the first 30.
	e.Ingest(t, playbackcontract.SubjectHeartbeatRecorded,
		heartbeats(uuid.NewV7(), video, at.Start, 10*time.Second, 10, nil))
	e.Ingest(t, playbackcontract.SubjectHeartbeatRecorded,
		heartbeats(uuid.NewV7(), video, at.Start, 10*time.Second, 3, nil))
	e.RollAll(t)

	p, err := e.Service.Period(ctx, date(2026, 10, 28), date(2026, 10, 28), models.Day)
	require.NoError(t, err)
	r, err := e.Service.Retention(ctx, video, p, 0)
	require.NoError(t, err)
	assert.Equal(t, int32(100), r.Duration, "from the catalogue")
	assert.Equal(t, int64(2), r.Sessions)
	require.Len(t, r.Buckets, 10)
	assert.Equal(t, []int64{2, 2, 2, 1, 1, 1, 1, 1, 1, 1}, r.Buckets)

	none, err := e.Service.Retention(ctx, uuid.NewV7(), p, 0)
	require.NoError(t, err)
	assert.Empty(t, none.Buckets, "no duration, no curve")

	given, err := e.Service.Retention(ctx, video, p, 200)
	require.NoError(t, err)
	assert.Equal(t, int32(200), given.Duration, "the caller's duration wins")
}

// The realtime window counts recent views and watch time per channel, and
// GetRealtimeViews answers for every video asked about.
func TestRealtime(t *testing.T) {
	e := at.New(t)
	ctx := t.Context()
	channel := uuid.NewV7()
	a, b := uuid.NewV7(), uuid.NewV7()
	e.Publish(t, a, channel, 100)

	view(t, e, a, at.Start.Add(-time.Hour))
	view(t, e, a, at.Start)
	view(t, e, a, at.Start.Add(-72*time.Hour)) // Outside the window.
	e.Ingest(t, playbackcontract.SubjectViewRecorded, &playbackcontract.PlaybackViewRecorded{
		VideoId: b.String(), ChannelId: channel.String(), OccurredAt: timestamppb.New(at.Start),
	})
	e.Ingest(t, playbackcontract.SubjectHeartbeatRecorded,
		heartbeats(uuid.NewV7(), a, at.Start, 10*time.Second, 3, nil))

	rt, err := e.Service.ChannelRealtime(ctx, channel)
	require.NoError(t, err)
	assert.Equal(t, int32(48), rt.WindowHours)
	assert.Equal(t, int64(3), rt.Totals.Views)
	assert.InDelta(t, 30, rt.Totals.WatchSeconds, 0.001)
	require.Len(t, rt.TopVideos, 2)
	assert.Equal(t, a, rt.TopVideos[0].VideoID)
	assert.Len(t, rt.Series, 2)
	assert.True(t, rt.Series[0].At.Before(rt.Series[1].At))

	views, err := e.Service.RealtimeViews(ctx, []uuid.UUID{a, b, uuid.NewV7()})
	require.NoError(t, err)
	assert.Len(t, views, 3)
	assert.Equal(t, int64(2), views[a])
	assert.Equal(t, int64(1), views[b])
	assert.Equal(t, 48*time.Hour, e.Service.RealtimeWindow())
}

func TestAuthorize(t *testing.T) {
	e := at.New(t)
	ctx := t.Context()
	owner, stranger, nobody := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	channel := e.Users.Give(owner)
	e.Users.Give(stranger)
	video := e.Video.Add(channel, "Mine", 60, at.Start)

	require.NoError(t, e.Service.AuthorizeChannel(ctx, owner, channel))
	require.ErrorIs(t, e.Service.AuthorizeChannel(ctx, stranger, channel), models.ErrForbidden)
	require.ErrorIs(t, e.Service.AuthorizeChannel(ctx, nobody, channel), models.ErrForbidden)
	require.ErrorIs(t, e.Service.AuthorizeChannel(ctx, owner, uuid.NewV7()), models.ErrNotFound)

	v, err := e.Service.AuthorizeVideo(ctx, owner, video)
	require.NoError(t, err)
	assert.Equal(t, "Mine", v.GetTitle())
	_, err = e.Service.AuthorizeVideo(ctx, stranger, video)
	require.ErrorIs(t, err, models.ErrForbidden)
	_, err = e.Service.AuthorizeVideo(ctx, nobody, video)
	require.ErrorIs(t, err, models.ErrForbidden)
	_, err = e.Service.AuthorizeVideo(ctx, owner, uuid.NewV7())
	require.ErrorIs(t, err, models.ErrNotFound)

	labels := e.Service.Videos(ctx, []uuid.UUID{video, uuid.NewV7()})
	assert.Len(t, labels, 1)
	assert.Empty(t, e.Service.Videos(ctx, nil))

	e.Video.SetErr(at.Unavailable)
	_, err = e.Service.AuthorizeVideo(ctx, owner, video)
	require.ErrorIs(t, err, models.ErrUnavailable)
	assert.Empty(t, e.Service.Videos(ctx, []uuid.UUID{video}), "labels degrade")
	e.Video.SetErr(nil)

	e.Users.SetErr(at.Unavailable)
	require.ErrorIs(t, e.Service.AuthorizeChannel(ctx, owner, channel), models.ErrUnavailable)
	_, err = e.Service.AuthorizeVideo(ctx, owner, video)
	require.ErrorIs(t, err, models.ErrUnavailable)
}

// GetChannels failing after GetChannelForUser answered is unavailable too.
func TestAuthorizeChannelLookupFails(t *testing.T) {
	e := at.New(t)
	users := &channelsFail{Users: e.Users}
	svc, err := services.New(e.DB.DB, services.Ports{Users: users, Video: e.Video}, e.Config)
	require.NoError(t, err)

	err = svc.AuthorizeChannel(t.Context(), uuid.NewV7(), uuid.NewV7())
	require.ErrorIs(t, err, models.ErrUnavailable)
}

type channelsFail struct{ *at.Users }

func (channelsFail) GetChannels(
	_ context.Context,
	_ *userscontract.GetChannelsRequest,
) (*userscontract.GetChannelsResponse, error) {
	return nil, at.Unavailable
}

// Traffic sources and demographics read their rollups, most viewed first.
func TestTrafficAndDemographicsReports(t *testing.T) {
	e := at.New(t)
	ctx := t.Context()
	video := uuid.NewV7()
	day := date(2026, 10, 28)
	e.Exec(
		t,
		`insert into analytics.traffic_daily values ($1, $2, 'feed', 3), ($1, $2, 'search', 5),
		($1, $2::date - 1, 'feed', 2)`,
		video,
		day,
	)
	e.Exec(t, `insert into analytics.demographic_daily values ($1, $2, 'country', 'ZA', 4),
		($1, $2, 'device', 'tv', 1), ($1, $2, 'device', 'web', 3)`, video, day)

	p, err := e.Service.Period(ctx, day, day, models.Day)
	require.NoError(t, err)
	traffic, err := e.Service.TrafficSources(ctx, video, p)
	require.NoError(t, err)
	assert.Equal(t, []models.Count{{Label: "search", Views: 5}, {Label: "feed", Views: 3}}, traffic)

	d, err := e.Service.Demographics(ctx, video, p)
	require.NoError(t, err)
	assert.Equal(t, []models.Count{{Label: "ZA", Views: 4}}, d.Geography)
	assert.Equal(t, []models.Count{{Label: "web", Views: 3}, {Label: "tv", Views: 1}}, d.Device)
}
