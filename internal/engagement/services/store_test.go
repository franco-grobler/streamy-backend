package services_test

import (
	"context"
	"database/sql"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/franco-grobler/streamy-backend/internal/engagement/engagementtest"
	"github.com/franco-grobler/streamy-backend/internal/engagement/models"
	"github.com/franco-grobler/streamy-backend/internal/engagement/services"
	engagementcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/engagement"
	"github.com/franco-grobler/streamy-backend/pkg/outbox"
	"github.com/franco-grobler/streamy-backend/pkg/pg"
	"github.com/franco-grobler/streamy-backend/pkg/pg/pgtest"
)

func newStore(t *testing.T) (*services.Store, *pgtest.DB) {
	t.Helper()

	db := engagementtest.NewDB(t)
	ob, err := outbox.New("engagement")
	require.NoError(t, err)

	return services.NewStore(db.DB, ob), db
}

func inTx(t *testing.T, db *pgtest.DB, fn func(tx *sql.Tx) error) {
	t.Helper()
	require.NoError(t, pg.InTx(t.Context(), db.DB, fn))
}

func TestRatingTransitionsMoveCountersAndPublishOnce(t *testing.T) {
	s, db := newStore(t)
	ctx := t.Context()
	viewer, video := uuid.NewV7(), uuid.NewV7()

	stats, err := s.SetRating(ctx, viewer, video, models.RatingLike)
	require.NoError(t, err)
	assert.Equal(t, models.VideoStats{VideoID: video, Likes: 1}, *stats)

	// A double-tapped like changes nothing and publishes nothing.
	stats, err = s.SetRating(ctx, viewer, video, models.RatingLike)
	require.NoError(t, err)
	assert.Equal(t, int64(1), stats.Likes)

	stats, err = s.SetRating(ctx, viewer, video, models.RatingDislike)
	require.NoError(t, err)
	assert.Equal(t, int64(0), stats.Likes)
	assert.Equal(t, int64(1), stats.Dislikes)

	stats, err = s.SetRating(ctx, viewer, video, models.RatingNone)
	require.NoError(t, err)
	assert.Equal(t, models.VideoStats{VideoID: video}, *stats)

	// Clearing what is not there is not a change either.
	_, err = s.SetRating(ctx, viewer, video, models.RatingNone)
	require.NoError(t, err)

	events := engagementtest.Only[engagementcontract.EngagementRatingChanged](
		t, engagementtest.Events(t, db), engagementcontract.SubjectRatingChanged)
	require.Len(t, events, 3)
	assert.Equal(t, engagementcontract.Rating_RATING_NONE, events[0].GetPrevious())
	assert.Equal(t, engagementcontract.Rating_RATING_LIKE, events[0].GetCurrent())
	assert.Equal(t, engagementcontract.Rating_RATING_LIKE, events[1].GetPrevious())
	assert.Equal(t, engagementcontract.Rating_RATING_DISLIKE, events[1].GetCurrent())
	assert.Equal(t, engagementcontract.Rating_RATING_DISLIKE, events[2].GetPrevious())
	assert.Equal(t, engagementcontract.Rating_RATING_NONE, events[2].GetCurrent())
	assert.Equal(t, viewer.String(), events[0].GetViewerId())
	assert.NotNil(t, events[0].GetOccurredAt())
}

// Many viewers rating one video at once, and one viewer flipping their own
// rating from many goroutines, must leave the counters equal to the rows.
func TestRatingCountersAreCorrectUnderConcurrency(t *testing.T) {
	s, db := newStore(t)
	ctx := t.Context()
	video := uuid.NewV7()

	const viewers = 24
	flipper := uuid.NewV7()

	var wg sync.WaitGroup
	errs := make(chan error, viewers*3)
	for i := range viewers {
		viewer := uuid.NewV7()
		wg.Add(2)
		go func() {
			defer wg.Done()
			r := models.RatingLike
			if i%3 == 0 {
				r = models.RatingDislike
			}
			// Each viewer double-taps.
			for range 2 {
				if _, err := s.SetRating(ctx, viewer, video, r); err != nil {
					errs <- err
				}
			}
		}()
		go func() {
			defer wg.Done()
			r := []models.Rating{models.RatingLike, models.RatingDislike, models.RatingNone}[i%3]
			if _, err := s.SetRating(ctx, flipper, video, r); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}

	drift, err := s.Reconcile(ctx)
	require.NoError(t, err)
	assert.Equal(t, models.Drift{}, drift, "the counters must equal the rows")

	stats, err := s.GetStats(ctx, []uuid.UUID{video})
	require.NoError(t, err)
	var rows int64
	require.NoError(t, db.QueryRowContext(ctx,
		`select count(*) from engagement.ratings where video_id = $1`, video.String()).Scan(&rows))
	assert.Equal(t, rows, stats[video].Likes+stats[video].Dislikes)
	assert.GreaterOrEqual(t, rows, int64(viewers))

	// Each transition published exactly one event: replaying their deltas
	// lands on the stored counters.
	var likes, dislikes int64
	for _, e := range engagementtest.Only[engagementcontract.EngagementRatingChanged](
		t, engagementtest.Events(t, db), engagementcontract.SubjectRatingChanged) {
		for r, sign := range map[engagementcontract.Rating]int64{e.GetPrevious(): -1, e.GetCurrent(): 1} {
			switch r {
			case engagementcontract.Rating_RATING_LIKE:
				likes += sign
			case engagementcontract.Rating_RATING_DISLIKE:
				dislikes += sign
			}
		}
	}
	assert.Equal(t, stats[video].Likes, likes)
	assert.Equal(t, stats[video].Dislikes, dislikes)
}

func TestSubscriberCounterIsCorrectUnderConcurrency(t *testing.T) {
	s, _ := newStore(t)
	ctx := t.Context()
	channel := uuid.NewV7()

	var wg sync.WaitGroup
	for range 20 {
		subscriber := uuid.NewV7()
		wg.Go(func() {
			// Subscribe twice and unsubscribe from concurrent requests.
			_, _ = s.Subscribe(ctx, subscriber, channel)
			_, _ = s.Subscribe(ctx, subscriber, channel)
		})
		wg.Go(func() { _ = s.Unsubscribe(ctx, subscriber, channel) })
	}
	wg.Wait()

	drift, err := s.Reconcile(ctx)
	require.NoError(t, err)
	assert.Zero(t, drift.Subscribers)
}

func TestGetStatsAndViewerRatings(t *testing.T) {
	s, _ := newStore(t)
	ctx := t.Context()
	viewer, rated, untouched := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()

	_, err := s.SetRating(ctx, viewer, rated, models.RatingDislike)
	require.NoError(t, err)

	stats, err := s.GetStats(ctx, []uuid.UUID{rated, untouched})
	require.NoError(t, err)
	require.Len(t, stats, 2, "a video nobody touched is present with zeros")
	assert.Equal(t, int64(1), stats[rated].Dislikes)
	assert.Equal(t, models.VideoStats{VideoID: untouched}, *stats[untouched])

	empty, err := s.GetStats(ctx, nil)
	require.NoError(t, err)
	assert.Empty(t, empty)

	mine, err := s.GetViewerRatings(ctx, viewer, []uuid.UUID{rated, untouched})
	require.NoError(t, err)
	assert.Equal(t, map[uuid.UUID]models.Rating{rated: models.RatingDislike}, mine)

	none, err := s.GetViewerRatings(ctx, viewer, nil)
	require.NoError(t, err)
	assert.Empty(t, none)
}

func TestSubscriptionsAreIdempotent(t *testing.T) {
	s, db := newStore(t)
	ctx := t.Context()
	subscriber, channel, other := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()

	first, err := s.Subscribe(ctx, subscriber, channel)
	require.NoError(t, err)
	again, err := s.Subscribe(ctx, subscriber, channel)
	require.NoError(t, err)
	assert.Equal(t, first.ID, again.ID, "subscribing twice leaves one subscription")
	assert.Equal(t, first.CreatedAt, again.CreatedAt)

	n, err := s.SubscriberCount(ctx, channel)
	require.NoError(t, err)
	assert.Equal(t, int64(1), n)

	none, err := s.SubscriberCount(ctx, other)
	require.NoError(t, err)
	assert.Zero(t, none)

	subscribed, err := s.Subscribed(ctx, subscriber, []uuid.UUID{channel, other})
	require.NoError(t, err)
	assert.Equal(t, map[uuid.UUID]bool{channel: true, other: false}, subscribed)

	got, err := s.GetSubscription(ctx, subscriber, channel)
	require.NoError(t, err)
	assert.Equal(t, *first, *got, "the one subscription, as Subscribe returned it")
	_, err = s.GetSubscription(ctx, subscriber, other)
	require.ErrorIs(t, err, models.ErrNotSubscribed)
	_, err = s.GetSubscription(ctx, other, channel)
	require.ErrorIs(t, err, models.ErrNotSubscribed, "another viewer's is not theirs")

	require.NoError(t, s.Unsubscribe(ctx, subscriber, channel))
	require.NoError(t, s.Unsubscribe(ctx, subscriber, channel))

	_, err = s.GetSubscription(ctx, subscriber, channel)
	require.ErrorIs(t, err, models.ErrNotSubscribed, "gone once unsubscribed")

	n, err = s.SubscriberCount(ctx, channel)
	require.NoError(t, err)
	assert.Zero(t, n)

	events := engagementtest.Events(t, db)
	created := engagementtest.Only[engagementcontract.EngagementSubscriptionCreated](
		t, events, engagementcontract.SubjectSubscriptionCreated)
	deleted := engagementtest.Only[engagementcontract.EngagementSubscriptionDeleted](
		t, events, engagementcontract.SubjectSubscriptionDeleted)
	require.Len(t, created, 1, "published only on the transition")
	require.Len(t, deleted, 1)
	assert.Equal(t, channel.String(), created[0].GetChannelId())
	assert.Equal(t, subscriber.String(), deleted[0].GetSubscriberId())

	empty, err := s.Subscribed(ctx, subscriber, nil)
	require.NoError(t, err)
	assert.Empty(t, empty)
}

func TestSubscriberIDsWalksEveryPageOnce(t *testing.T) {
	s, _ := newStore(t)
	ctx := t.Context()
	channel := uuid.NewV7()

	want := map[uuid.UUID]bool{}
	for range 7 {
		id := uuid.NewV7()
		want[id] = true
		_, err := s.Subscribe(ctx, id, channel)
		require.NoError(t, err)
	}
	// Someone else's subscription is not in the walk.
	_, err := s.Subscribe(ctx, uuid.NewV7(), uuid.NewV7())
	require.NoError(t, err)

	got := map[uuid.UUID]bool{}
	cursor, pages := "", 0
	var last uuid.UUID
	for {
		page, err := s.SubscriberIDs(ctx, channel, cursor, 3)
		require.NoError(t, err)
		pages++
		for _, id := range page.Items {
			assert.False(t, got[id], "no subscriber twice")
			assert.Greater(t, id.String(), last.String(), "a stable order")
			got[id], last = true, id
		}
		if page.Next == "" {
			break
		}
		cursor = page.Next
	}
	assert.Equal(t, want, got)
	assert.Equal(t, 3, pages)

	_, err = s.SubscriberIDs(ctx, channel, "not a cursor!", 3)
	require.ErrorIs(t, err, models.ErrInvalidCursor)
}

func TestListSubscriptionsIsNewestFirstAndPaginated(t *testing.T) {
	s, _ := newStore(t)
	ctx := t.Context()
	subscriber := uuid.NewV7()

	var channels []uuid.UUID
	for range 5 {
		c := uuid.NewV7()
		channels = append(channels, c)
		_, err := s.Subscribe(ctx, subscriber, c)
		require.NoError(t, err)
	}

	first, err := s.ListSubscriptions(ctx, subscriber, "", 3)
	require.NoError(t, err)
	require.Len(t, first.Items, 3)
	require.NotEmpty(t, first.Next)
	assert.Equal(t, channels[4], first.Items[0].ChannelID)

	second, err := s.ListSubscriptions(ctx, subscriber, first.Next, 3)
	require.NoError(t, err)
	require.Len(t, second.Items, 2)
	assert.Empty(t, second.Next)
	assert.Equal(t, channels[0], second.Items[1].ChannelID)

	_, err = s.ListSubscriptions(ctx, subscriber, "%%%", 3)
	require.ErrorIs(t, err, models.ErrInvalidCursor)
}

func TestErasedUsersCannotWrite(t *testing.T) {
	s, db := newStore(t)
	ctx := t.Context()
	user := uuid.NewV7()

	inTx(t, db, func(tx *sql.Tx) error {
		return s.DeleteProfile(
			ctx,
			tx,
			models.ProfileDeletion{UserID: user, OccurredAt: time.Now()},
		)
	})

	_, err := s.SetRating(ctx, user, uuid.NewV7(), models.RatingLike)
	require.ErrorIs(t, err, models.ErrErased)
	_, err = s.Subscribe(ctx, user, uuid.NewV7())
	require.ErrorIs(t, err, models.ErrErased)
}

func TestHistory(t *testing.T) {
	s, db := newStore(t)
	ctx := t.Context()
	viewer, channel := uuid.NewV7(), uuid.NewV7()
	base := time.Now().Add(-time.Hour).UTC().Truncate(time.Microsecond)

	videos := make([]uuid.UUID, 4)
	for i := range videos {
		videos[i] = uuid.NewV7()
		inTx(t, db, func(tx *sql.Tx) error {
			return s.RecordView(ctx, tx, models.View{
				VideoID: videos[i], ChannelID: &channel, ViewerID: &viewer,
				RecordHistory: true, OccurredAt: base.Add(time.Duration(i) * time.Minute),
			})
		})
	}

	// A late view of video 0 from before it was last watched does not move
	// it, and a newer one moves it to the top.
	inTx(t, db, func(tx *sql.Tx) error {
		return s.RecordView(ctx, tx, models.View{
			VideoID:       videos[1],
			ViewerID:      &viewer,
			RecordHistory: true,
			OccurredAt:    base.Add(-time.Hour),
		})
	})
	inTx(t, db, func(tx *sql.Tx) error {
		return s.RecordView(ctx, tx, models.View{
			VideoID:       videos[0],
			ViewerID:      &viewer,
			RecordHistory: true,
			OccurredAt:    base.Add(time.Hour),
		})
	})

	page, err := s.ListHistory(ctx, viewer, "", 2)
	require.NoError(t, err)
	require.Len(t, page.Items, 2)
	assert.Equal(t, videos[0], page.Items[0].VideoID, "the newest view is first")
	assert.True(t, page.Items[0].WatchedAt.Equal(base.Add(time.Hour)))
	assert.Equal(t, videos[3], page.Items[1].VideoID)

	rest, err := s.ListHistory(ctx, viewer, page.Next, 10)
	require.NoError(t, err)
	require.Len(t, rest.Items, 2)
	assert.Equal(t, []uuid.UUID{videos[2], videos[1]},
		[]uuid.UUID{rest.Items[0].VideoID, rest.Items[1].VideoID})
	assert.True(
		t,
		rest.Items[1].WatchedAt.Equal(base.Add(time.Minute)),
		"the stale view was ignored",
	)
	assert.Empty(t, rest.Next)

	_, err = s.ListHistory(ctx, viewer, "bm9wZQ", 10)
	require.ErrorIs(t, err, models.ErrInvalidCursor)

	require.NoError(t, s.DeleteHistoryEntry(ctx, viewer, videos[0]))
	page, err = s.ListHistory(ctx, viewer, "", 10)
	require.NoError(t, err)
	assert.Len(t, page.Items, 3)

	// Paused: views are counted, history is not written.
	stored, err := s.HistoryPaused(ctx, viewer)
	require.NoError(t, err)
	assert.False(t, stored, "a viewer who never paused is recorded")
	paused, err := s.SetHistoryPaused(ctx, viewer, true)
	require.NoError(t, err)
	assert.True(t, paused)
	stored, err = s.HistoryPaused(ctx, viewer)
	require.NoError(t, err)
	assert.True(t, stored)
	extra := uuid.NewV7()
	inTx(t, db, func(tx *sql.Tx) error {
		return s.RecordView(ctx, tx, models.View{
			VideoID: extra, ViewerID: &viewer, RecordHistory: true, OccurredAt: time.Now(),
		})
	})
	page, err = s.ListHistory(ctx, viewer, "", 10)
	require.NoError(t, err)
	assert.Len(t, page.Items, 3)
	stats, err := s.GetStats(ctx, []uuid.UUID{extra})
	require.NoError(t, err)
	assert.Equal(t, int64(1), stats[extra].Views)

	resumed, err := s.SetHistoryPaused(ctx, viewer, false)
	require.NoError(t, err)
	assert.False(t, resumed)
	stored, err = s.HistoryPaused(ctx, viewer)
	require.NoError(t, err)
	assert.False(t, stored)

	// Cleared: a view from before the clear arriving after it stays out.
	// Clearing writes the settings row too, and leaves the setting alone.
	_, err = s.SetHistoryPaused(ctx, viewer, true)
	require.NoError(t, err)
	require.NoError(t, s.ClearHistory(ctx, viewer))
	stored, err = s.HistoryPaused(ctx, viewer)
	require.NoError(t, err)
	assert.True(t, stored, "clearing does not resume")
	_, err = s.SetHistoryPaused(ctx, viewer, false)
	require.NoError(t, err)
	inTx(t, db, func(tx *sql.Tx) error {
		return s.RecordView(ctx, tx, models.View{
			VideoID: extra, ViewerID: &viewer, RecordHistory: true, OccurredAt: base,
		})
	})
	page, err = s.ListHistory(ctx, viewer, "", 10)
	require.NoError(t, err)
	assert.Empty(t, page.Items)

	// An unwatchable video counts but is not recorded.
	inTx(t, db, func(tx *sql.Tx) error {
		return s.RecordView(ctx, tx, models.View{
			VideoID: extra, ViewerID: &viewer, RecordHistory: false, OccurredAt: time.Now(),
		})
	})
	page, err = s.ListHistory(ctx, viewer, "", 10)
	require.NoError(t, err)
	assert.Empty(t, page.Items)
}

func TestRecordViewCountsChannelsAndAnonymousViewers(t *testing.T) {
	s, db := newStore(t)
	ctx := t.Context()
	video, channel := uuid.NewV7(), uuid.NewV7()

	for range 3 {
		inTx(t, db, func(tx *sql.Tx) error {
			return s.RecordView(
				ctx,
				tx,
				models.View{VideoID: video, ChannelID: &channel, OccurredAt: time.Now()},
			)
		})
	}
	inTx(t, db, func(tx *sql.Tx) error {
		return s.RecordView(ctx, tx, models.View{VideoID: video, OccurredAt: time.Now()})
	})

	stats, err := s.GetStats(ctx, []uuid.UUID{video})
	require.NoError(t, err)
	assert.Equal(t, int64(4), stats[video].Views)

	var channelViews int64
	require.NoError(t, db.QueryRowContext(ctx,
		`select views from engagement.channel_counters where channel_id = $1`, channel.String(),
	).Scan(&channelViews))
	assert.Equal(t, int64(3), channelViews)
}

func TestDeleteVideoRemovesItsRowsAndStopsLateViews(t *testing.T) {
	s, db := newStore(t)
	ctx := t.Context()
	viewer, video, kept := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()

	for _, v := range []uuid.UUID{video, kept} {
		_, err := s.SetRating(ctx, viewer, v, models.RatingLike)
		require.NoError(t, err)
		inTx(t, db, func(tx *sql.Tx) error {
			return s.RecordView(ctx, tx, models.View{
				VideoID: v, ViewerID: &viewer, RecordHistory: true, OccurredAt: time.Now(),
			})
		})
	}

	inTx(t, db, func(tx *sql.Tx) error { return s.DeleteVideo(ctx, tx, video) })
	// The redelivery case is the dedupe table's; a second deletion is
	// harmless anyway.
	inTx(t, db, func(tx *sql.Tx) error { return s.DeleteVideo(ctx, tx, video) })

	// A view delivered after the deletion is dropped.
	inTx(t, db, func(tx *sql.Tx) error {
		return s.RecordView(ctx, tx, models.View{
			VideoID: video, ViewerID: &viewer, RecordHistory: true, OccurredAt: time.Now(),
		})
	})

	stats, err := s.GetStats(ctx, []uuid.UUID{video, kept})
	require.NoError(t, err)
	assert.Equal(t, models.VideoStats{VideoID: video}, *stats[video])
	assert.Equal(t, int64(1), stats[kept].Likes)

	mine, err := s.GetViewerRatings(ctx, viewer, []uuid.UUID{video, kept})
	require.NoError(t, err)
	assert.Equal(t, map[uuid.UUID]models.Rating{kept: models.RatingLike}, mine)

	page, err := s.ListHistory(ctx, viewer, "", 10)
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	assert.Equal(t, kept, page.Items[0].VideoID)

	drift, err := s.Reconcile(ctx)
	require.NoError(t, err)
	assert.Equal(t, models.Drift{}, drift)
}

func TestDeleteProfileCascadesThroughTheCounters(t *testing.T) {
	s, db := newStore(t)
	ctx := t.Context()
	gone, stays := uuid.NewV7(), uuid.NewV7()
	goneChannel, otherChannel := uuid.NewV7(), uuid.NewV7()
	liked, disliked := uuid.NewV7(), uuid.NewV7()

	_, err := s.SetRating(ctx, gone, liked, models.RatingLike)
	require.NoError(t, err)
	_, err = s.SetRating(ctx, gone, disliked, models.RatingDislike)
	require.NoError(t, err)
	_, err = s.SetRating(ctx, stays, liked, models.RatingLike)
	require.NoError(t, err)
	_, err = s.Subscribe(ctx, gone, otherChannel)
	require.NoError(t, err)
	_, err = s.Subscribe(ctx, stays, otherChannel)
	require.NoError(t, err)
	_, err = s.Subscribe(ctx, stays, goneChannel)
	require.NoError(t, err)
	inTx(t, db, func(tx *sql.Tx) error {
		return s.RecordView(ctx, tx, models.View{
			VideoID: liked, ViewerID: &gone, RecordHistory: true, OccurredAt: time.Now(),
		})
	})
	_, err = s.SetHistoryPaused(ctx, gone, true)
	require.NoError(t, err)
	before := len(engagementtest.Events(t, db))

	deletion := models.ProfileDeletion{
		UserID: gone, ChannelIDs: []uuid.UUID{goneChannel}, OccurredAt: time.Now(),
	}
	inTx(t, db, func(tx *sql.Tx) error { return s.DeleteProfile(ctx, tx, deletion) })

	stats, err := s.GetStats(ctx, []uuid.UUID{liked, disliked})
	require.NoError(t, err)
	assert.Equal(t, int64(1), stats[liked].Likes, "only the remaining viewer's like")
	assert.Zero(t, stats[disliked].Dislikes)

	n, err := s.SubscriberCount(ctx, otherChannel)
	require.NoError(t, err)
	assert.Equal(t, int64(1), n)
	n, err = s.SubscriberCount(ctx, goneChannel)
	require.NoError(t, err)
	assert.Zero(t, n, "the deleted channel's counters and subscriptions are gone")
	subscribed, err := s.Subscribed(ctx, stays, []uuid.UUID{goneChannel})
	require.NoError(t, err)
	assert.False(t, subscribed[goneChannel])

	page, err := s.ListHistory(ctx, gone, "", 10)
	require.NoError(t, err)
	assert.Empty(t, page.Items)
	paused, err := s.HistoryPaused(ctx, gone)
	require.NoError(t, err)
	assert.False(t, paused, "the setting went with the account")

	drift, err := s.Reconcile(ctx)
	require.NoError(t, err)
	assert.Equal(t, models.Drift{}, drift)

	events := engagementtest.Events(t, db)[before:]
	ratings := engagementtest.Only[engagementcontract.EngagementRatingChanged](
		t, events, engagementcontract.SubjectRatingChanged)
	require.Len(t, ratings, 2, "each removed rating is announced as undone")
	for _, e := range ratings {
		assert.Equal(t, engagementcontract.Rating_RATING_NONE, e.GetCurrent())
		assert.Equal(t, gone.String(), e.GetViewerId())
	}
	unsubscribed := engagementtest.Only[engagementcontract.EngagementSubscriptionDeleted](
		t, events, engagementcontract.SubjectSubscriptionDeleted)
	require.Len(t, unsubscribed, 1, "only the viewer's own subscription is announced")
	assert.Equal(t, otherChannel.String(), unsubscribed[0].GetChannelId())

	// A user with nothing to delete is fine too.
	inTx(t, db, func(tx *sql.Tx) error {
		return s.DeleteProfile(ctx, tx, models.ProfileDeletion{UserID: uuid.NewV7()})
	})
}

func TestReconcileReportsDriftWithoutCorrectingIt(t *testing.T) {
	s, db := newStore(t)
	ctx := t.Context()
	video, channel := uuid.NewV7(), uuid.NewV7()

	_, err := s.SetRating(ctx, uuid.NewV7(), video, models.RatingLike)
	require.NoError(t, err)
	_, err = s.Subscribe(ctx, uuid.NewV7(), channel)
	require.NoError(t, err)

	// What a redelivered, undeduplicated event would do.
	db.MustExec(t, `update engagement.video_counters set likes = likes + 2, dislikes = 1`)
	db.MustExec(t, `update engagement.channel_counters set subscribers = 4`)
	// A rating row whose counter row is missing entirely.
	db.MustExec(t, `insert into engagement.ratings (viewer_id, video_id, rating)
		values (gen_random_uuid(), gen_random_uuid(), 'dislike')`)

	drift, err := s.Reconcile(ctx)
	require.NoError(t, err)
	assert.Equal(t, models.Drift{Likes: 2, Dislikes: 2, Subscribers: 3}, drift)

	again, err := s.Reconcile(ctx)
	require.NoError(t, err)
	assert.Equal(t, drift, again, "reconciliation corrects nothing")
}

func TestSweepPrunesExpiredRowsInBatches(t *testing.T) {
	s, db := newStore(t)
	ctx := t.Context()
	viewer := uuid.NewV7()
	now := time.Now()

	for i := range 3 {
		inTx(t, db, func(tx *sql.Tx) error {
			return s.RecordView(ctx, tx, models.View{
				VideoID: uuid.NewV7(), ViewerID: &viewer, RecordHistory: true,
				OccurredAt: now.Add(-time.Duration(100+i) * 24 * time.Hour),
			})
		})
	}
	inTx(t, db, func(tx *sql.Tx) error {
		return s.RecordView(ctx, tx, models.View{
			VideoID: uuid.NewV7(), ViewerID: &viewer, RecordHistory: true, OccurredAt: now,
		})
	})
	db.MustExec(t, `insert into engagement.processed_events (event_id, consumer, processed_at)
		values (gen_random_uuid(), 'x', now() - interval '60 days'),
		       (gen_random_uuid(), 'x', now())`)
	db.MustExec(t, `insert into engagement.deleted_videos (video_id, deleted_at)
		values (gen_random_uuid(), now() - interval '60 days')`)
	db.MustExec(t, `insert into engagement.erased_users (user_id, erased_at)
		values (gen_random_uuid(), now() - interval '60 days')`)

	r := services.Retention{History: 90 * 24 * time.Hour, Dedupe: 30 * 24 * time.Hour, Batch: 2}
	n, err := s.Sweep(ctx, now, r)
	require.NoError(t, err)
	assert.Equal(t, int64(5), n, "two history rows, one of each other kind")

	n, err = s.Sweep(ctx, now, r)
	require.NoError(t, err)
	assert.Equal(t, int64(1), n, "the last expired history row")

	page, err := s.ListHistory(ctx, viewer, "", 10)
	require.NoError(t, err)
	assert.Len(t, page.Items, 1)

	var events int
	require.NoError(t, db.QueryRowContext(ctx,
		`select count(*) from engagement.processed_events`).Scan(&events))
	assert.Equal(t, 1, events)
}

func TestStoreFailuresAreReported(t *testing.T) {
	s, db := newStore(t)
	require.NoError(t, db.Close())
	ctx := context.Background()
	id := uuid.NewV7()

	_, err := s.SetRating(ctx, id, id, models.RatingLike)
	require.Error(t, err)
	_, err = s.GetStats(ctx, []uuid.UUID{id})
	require.Error(t, err)
	_, err = s.GetViewerRatings(ctx, id, []uuid.UUID{id})
	require.Error(t, err)
	_, err = s.Subscribe(ctx, id, id)
	require.Error(t, err)
	require.Error(t, s.Unsubscribe(ctx, id, id))
	_, err = s.SubscriberCount(ctx, id)
	require.Error(t, err)
	_, err = s.SubscriberIDs(ctx, id, "", 1)
	require.Error(t, err)
	_, err = s.GetSubscription(ctx, id, id)
	require.Error(t, err)
	require.NotErrorIs(t, err, models.ErrNotSubscribed)
	_, err = s.ListSubscriptions(ctx, id, "", 1)
	require.Error(t, err)
	_, err = s.Subscribed(ctx, id, []uuid.UUID{id})
	require.Error(t, err)
	_, err = s.ListHistory(ctx, id, "", 1)
	require.Error(t, err)
	require.Error(t, s.DeleteHistoryEntry(ctx, id, id))
	require.Error(t, s.ClearHistory(ctx, id))
	_, err = s.SetHistoryPaused(ctx, id, true)
	require.Error(t, err)
	_, err = s.HistoryPaused(ctx, id)
	require.Error(t, err)
	_, err = s.Reconcile(ctx)
	require.Error(t, err)
	_, err = s.Sweep(ctx, time.Now(), services.Retention{Batch: 1})
	require.Error(t, err)
}
