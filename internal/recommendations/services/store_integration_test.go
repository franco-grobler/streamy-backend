package services

import (
	"context"
	"database/sql"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/franco-grobler/streamy-backend/internal/recommendations/models"
	recommendationsmigrations "github.com/franco-grobler/streamy-backend/migrations/recommendations"
	"github.com/franco-grobler/streamy-backend/pkg/migrate"
	"github.com/franco-grobler/streamy-backend/pkg/pg"
	"github.com/franco-grobler/streamy-backend/pkg/pg/pgtest"
)

type db struct {
	*pgtest.DB
	store *Store
}

func newDB(t *testing.T) *db {
	t.Helper()
	pdb := pgtest.New(t)
	_, err := migrate.Apply(context.Background(), pdb.DB,
		migrate.Module{Schema: "recommendation", FS: recommendationsmigrations.FS()})
	require.NoError(t, err)

	return &db{DB: pdb, store: NewStore(pdb.DB, testConfig())}
}

func (d *db) tx(t *testing.T, fn func(tx *sql.Tx) error) {
	t.Helper()
	require.NoError(t, pg.InTx(context.Background(), d.DB.DB, fn))
}

func (d *db) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, d.QueryRow(query, args...).Scan(&n))

	return n
}

// publish puts a public video in the pool.
func (d *db) publish(t *testing.T, channel uuid.UUID, category *uuid.UUID, at time.Time) uuid.UUID {
	t.Helper()
	id := uuid.NewV7()
	d.tx(t, func(tx *sql.Tx) error {
		return d.store.ApplyPublished(context.Background(), tx, Published{
			VideoID: id, ChannelID: channel, CategoryID: category, DurationSeconds: 60,
			PublishedAt: at, Visibility: models.VisibilityPublic, OccurredAt: at,
		})
	})

	return id
}

func (d *db) view(t *testing.T, video uuid.UUID, viewer *uuid.UUID, at time.Time) {
	t.Helper()
	d.tx(t, func(tx *sql.Tx) error {
		return d.store.ApplyView(context.Background(), tx, View{
			EventID: uuid.NewV7(), VideoID: video, ViewerID: viewer, ClientID: "c1", At: at,
		})
	})
}

func (d *db) inPool(t *testing.T, id uuid.UUID) bool {
	t.Helper()
	_, err := d.store.Item(context.Background(), id)
	if err == nil {
		return true
	}
	require.ErrorIs(t, err, models.ErrNotFound)

	return false
}

func TestVideoEventsBuildThePoolInAnyOrder(t *testing.T) {
	d := newDB(t)
	ctx := context.Background()
	channel := uuid.NewV7()
	t0 := epoch

	id := d.publish(t, channel, &music, t0)
	it, err := d.store.Item(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, music, *it.CategoryID)
	assert.Equal(t, channel, *it.ChannelID)
	assert.Equal(t, int32(60), it.DurationSeconds)

	update := func(cat uuid.UUID, at time.Time) {
		d.tx(t, func(tx *sql.Tx) error { return d.store.ApplyUpdated(ctx, tx, id, &cat, 90, at) })
	}
	update(gaming, t0.Add(-time.Minute))
	it, _ = d.store.Item(ctx, id)
	assert.Equal(t, music, *it.CategoryID, "an older update is ignored")
	update(gaming, t0.Add(time.Minute))
	it, _ = d.store.Item(ctx, id)
	assert.Equal(t, gaming, *it.CategoryID)
	assert.Equal(t, int32(90), it.DurationSeconds)

	visibility := func(v models.Visibility, at time.Time) {
		d.tx(
			t,
			func(tx *sql.Tx) error { return d.store.ApplyVisibility(ctx, tx, id, &channel, v, at) },
		)
	}
	visibility(models.VisibilityPrivate, t0.Add(2*time.Minute))
	assert.False(t, d.inPool(t, id), "a private video leaves the pool")
	visibility(models.VisibilityPublic, t0.Add(90*time.Second))
	assert.False(t, d.inPool(t, id), "a stale change cannot make it public again")
	visibility(models.VisibilityPublic, t0.Add(3*time.Minute))
	assert.True(t, d.inPool(t, id))

	// The publication redelivered late changes nothing newer.
	d.tx(t, func(tx *sql.Tx) error {
		return d.store.ApplyPublished(ctx, tx, Published{
			VideoID: id, ChannelID: channel, CategoryID: &music, PublishedAt: t0,
			Visibility: models.VisibilityPrivate, OccurredAt: t0,
		})
	})
	it, _ = d.store.Item(ctx, id)
	assert.Equal(t, gaming, *it.CategoryID)
	assert.True(t, d.inPool(t, id))

	d.tx(
		t,
		func(tx *sql.Tx) error { return d.store.ApplyDeleted(ctx, tx, id, t0.Add(4*time.Minute)) },
	)
	assert.False(t, d.inPool(t, id))
	d.publish(t, channel, nil, t0) // An unrelated video.
	d.tx(t, func(tx *sql.Tx) error {
		return d.store.ApplyPublished(ctx, tx, Published{
			VideoID:     id,
			ChannelID:   channel,
			PublishedAt: t0,
			Visibility:  models.VisibilityPublic,
			OccurredAt:  t0,
		})
	})
	update(music, t0.Add(time.Hour))
	visibility(models.VisibilityPublic, t0.Add(time.Hour))
	d.view(t, id, nil, t0)
	assert.False(t, d.inPool(t, id), "a deleted video stays deleted")
	assert.Equal(
		t,
		0,
		d.count(t, `select count(*) from recommendation.items where video_id = $1`, id.String()),
	)
}

func TestVisibilityBeforePublication(t *testing.T) {
	d := newDB(t)
	ctx := context.Background()
	id, channel := uuid.NewV7(), uuid.NewV7()
	d.tx(t, func(tx *sql.Tx) error {
		return d.store.ApplyVisibility(
			ctx,
			tx,
			id,
			nil,
			models.VisibilityUnlisted,
			epoch.Add(time.Hour),
		)
	})
	d.tx(t, func(tx *sql.Tx) error {
		return d.store.ApplyUpdated(ctx, tx, id, &music, 10, epoch.Add(time.Hour))
	})
	assert.False(t, d.inPool(t, id), "not published yet")
	d.tx(t, func(tx *sql.Tx) error {
		return d.store.ApplyPublished(ctx, tx, Published{
			VideoID: id, ChannelID: channel, CategoryID: &gaming, PublishedAt: epoch,
			Visibility: models.VisibilityPublic, OccurredAt: epoch,
		})
	})
	assert.False(t, d.inPool(t, id), "the later unlisting still holds")
	var category uuid.UUID
	require.NoError(
		t,
		d.QueryRow(`select category_id from recommendation.items where video_id = $1`,
			id.String()).Scan(pg.UUID(&category)),
	)
	assert.Equal(t, music, category, "and so does the later update")
}

func TestInterestsDoNotDependOnArrivalOrder(t *testing.T) {
	d := newDB(t)
	ctx := context.Background()
	channel := uuid.NewV7()
	video := d.publish(t, channel, &music, epoch)
	inOrder, reversed := uuid.NewV7(), uuid.NewV7()

	times := []time.Time{epoch, epoch.Add(24 * time.Hour), epoch.Add(72 * time.Hour)}
	for _, at := range times {
		d.view(t, video, &inOrder, at)
	}
	for i := len(times) - 1; i >= 0; i-- {
		d.view(t, video, &reversed, times[i])
	}
	d.view(t, video, nil, epoch) // Anonymous: popularity only.

	now := epoch.Add(100 * time.Hour)
	sig, err := d.store.Signals(ctx, []uuid.UUID{inOrder, reversed, uuid.NewV7()}, now)
	require.NoError(t, err)
	require.Len(t, sig, 3)
	for _, v := range []uuid.UUID{inOrder, reversed} {
		require.Len(t, sig[v].Categories, 1)
		require.Len(t, sig[v].Channels, 1)
		assert.InDelta(t, 1, sig[v].Categories[0].Weight, 1e-9, "normalised")
		assert.Equal(t, times[2], sig[v].Categories[0].LastSeenAt.UTC())
		assert.Equal(t, times[2], sig[v].UpdatedAt.UTC())
	}

	var a, b float64
	raw := `select ` + decayed("weight", "ref_at", "$2", "$3") + ` from recommendation.affinities
		where viewer_id = $1 and kind = 'category'`
	half := testConfig().Signals.HalfLife.Seconds()
	require.NoError(t, d.QueryRow(raw, inOrder.String(), now, half).Scan(&a))
	require.NoError(t, d.QueryRow(raw, reversed.String(), now, half).Scan(&b))
	assert.InDelta(t, a, b, 1e-9, "the same model whichever order the views arrived in")
	assert.Greater(t, a, 0.0)

	it, err := d.store.Item(ctx, video)
	require.NoError(t, err)
	assert.Equal(t, int64(7), it.Views)
}

func TestAffinitiesAreBounded(t *testing.T) {
	d := newDB(t)
	cfg := testConfig()
	cfg.Signals.MaxChannels = 2
	d.store = NewStore(d.DB.DB, cfg)
	viewer := uuid.NewV7()
	var channels []uuid.UUID
	for i := range 3 {
		ch := uuid.NewV7()
		channels = append(channels, ch)
		v := d.publish(t, ch, nil, epoch)
		for j := range i + 1 {
			// A newer interest outranks a faded one of the same size.
			d.view(t, v, &viewer, epoch.Add(time.Duration(i*10+j)*time.Minute))
		}
	}
	sig, err := d.store.Signals(context.Background(), []uuid.UUID{viewer}, epoch.Add(time.Hour))
	require.NoError(t, err)
	require.Len(t, sig[viewer].Channels, 2, "the weakest interest went")
	assert.Equal(t, channels[2], sig[viewer].Channels[0].ID)
	assert.Equal(t, channels[1], sig[viewer].Channels[1].ID)
	assert.InDelta(t, 2.0/3, sig[viewer].Channels[1].Weight, 1e-3)
}

func TestRatingsTelescope(t *testing.T) {
	d := newDB(t)
	ctx := context.Background()
	video := d.publish(t, uuid.NewV7(), &music, epoch)
	viewer := uuid.NewV7()
	rate := func(prev, cur Rating, at time.Time) {
		d.tx(
			t,
			func(tx *sql.Tx) error { return d.store.ApplyRating(ctx, tx, viewer, video, prev, cur, at) },
		)
	}
	// none → like → dislike, delivered newest first.
	rate(RatingLike, RatingDislike, epoch.Add(2*time.Minute))
	rate(RatingNone, RatingLike, epoch.Add(time.Minute))
	it, err := d.store.Item(ctx, video)
	require.NoError(t, err)
	assert.Equal(t, int64(0), it.Likes)
	assert.Equal(t, int64(1), it.Dislikes)
	var rating string
	require.NoError(t, d.QueryRow(`select rating from recommendation.ratings`).Scan(&rating))
	assert.Equal(t, "dislike", rating, "the newest rating is kept")

	sig, err := d.store.Signals(ctx, []uuid.UUID{viewer}, epoch.Add(2*time.Minute))
	require.NoError(t, err)
	assert.True(t, sig[viewer].Cold(), "a net dislike is not reported as an interest")

	rate(RatingDislike, RatingNone, epoch.Add(3*time.Minute))
	it, _ = d.store.Item(ctx, video)
	assert.Equal(t, int64(0), it.Dislikes)
	assert.Equal(t, 0, d.count(t, `select count(*) from recommendation.ratings`))

	gone := uuid.NewV7()
	d.tx(t, func(tx *sql.Tx) error { return d.store.ApplyDeleted(ctx, tx, gone, epoch) })
	d.tx(t, func(tx *sql.Tx) error {
		return d.store.ApplyRating(ctx, tx, viewer, gone, RatingNone, RatingLike, epoch)
	})
	assert.Equal(
		t,
		0,
		d.count(t, `select count(*) from recommendation.ratings`),
		"deleted videos are ignored",
	)
}

func TestSubscriptionsAndResets(t *testing.T) {
	d := newDB(t)
	ctx := context.Background()
	viewer, channel := uuid.NewV7(), uuid.NewV7()
	video := d.publish(t, channel, nil, epoch)
	subscribe := func(active bool, at time.Time) {
		d.tx(
			t,
			func(tx *sql.Tx) error { return d.store.ApplySubscription(ctx, tx, viewer, channel, active, at) },
		)
	}
	subscribe(true, epoch.Add(2*time.Minute))
	subscribe(false, epoch.Add(time.Minute)) // Older, arriving late.
	items, err := d.store.SubscriptionCandidates(ctx, viewer, time.Time{}, 10)
	require.NoError(t, err)
	require.Len(t, items, 1, "the newer subscription stands")
	assert.Equal(t, video, items[0].VideoID)

	subscribe(false, epoch.Add(3*time.Minute))
	items, err = d.store.SubscriptionCandidates(ctx, viewer, time.Time{}, 10)
	require.NoError(t, err)
	assert.Empty(t, items)
	subscribe(true, epoch.Add(150*time.Second))
	items, _ = d.store.SubscriptionCandidates(ctx, viewer, time.Time{}, 10)
	assert.Empty(t, items, "a late creation cannot resurrect it")

	// Reset: older events stop counting.
	d.view(t, video, &viewer, epoch.Add(4*time.Minute))
	require.NoError(t, d.store.ResetSignals(ctx, viewer, epoch.Add(5*time.Minute)))
	sig, _ := d.store.Signals(ctx, []uuid.UUID{viewer}, epoch.Add(5*time.Minute))
	assert.True(t, sig[viewer].Cold())
	d.view(t, video, &viewer, epoch.Add(4*time.Minute+30*time.Second))
	sig, _ = d.store.Signals(ctx, []uuid.UUID{viewer}, epoch.Add(5*time.Minute))
	assert.True(t, sig[viewer].Cold(), "a view from before the reset does not resurrect the model")
	d.view(t, video, &viewer, epoch.Add(6*time.Minute))
	sig, _ = d.store.Signals(ctx, []uuid.UUID{viewer}, epoch.Add(6*time.Minute))
	assert.False(t, sig[viewer].Cold())
}

func TestCandidateQueries(t *testing.T) {
	d := newDB(t)
	ctx := context.Background()
	viewer, channel := uuid.NewV7(), uuid.NewV7()
	oldVideo := d.publish(t, channel, &music, epoch.Add(-60*24*time.Hour))
	newVideo := d.publish(t, channel, &gaming, epoch)
	other := d.publish(t, uuid.NewV7(), &music, epoch.Add(-time.Hour))
	since := epoch.Add(-30 * 24 * time.Hour)

	fresh, err := d.store.FreshCandidates(ctx, nil, since, 10)
	require.NoError(t, err)
	require.Len(t, fresh, 2)
	assert.Equal(t, newVideo, fresh[0].VideoID, "newest first")
	fresh, err = d.store.FreshCandidates(ctx, &music, since, 10)
	require.NoError(t, err)
	require.Len(t, fresh, 1)
	assert.Equal(t, other, fresh[0].VideoID)

	aff, err := d.store.AffinityCandidates(
		ctx,
		[]uuid.UUID{music},
		[]uuid.UUID{channel},
		time.Time{},
		2,
	)
	require.NoError(t, err)
	assert.Len(t, aff, 2, "bounded")
	aff, err = d.store.AffinityCandidates(ctx, nil, nil, time.Time{}, 2)
	require.NoError(t, err)
	assert.Empty(t, aff)

	_, found, err := d.store.TrendingCandidates(ctx, "ZZ", nil, 10)
	require.NoError(t, err)
	assert.False(t, found)

	d.view(t, oldVideo, &viewer, epoch)
	f, err := d.store.Filter(ctx, viewer, []uuid.UUID{oldVideo, newVideo}, &since)
	require.NoError(t, err)
	assert.True(t, f.Watched[oldVideo])
	assert.False(t, f.Watched[newVideo])
	f, err = d.store.Filter(ctx, viewer, []uuid.UUID{oldVideo}, nil)
	require.NoError(t, err)
	assert.Empty(t, f.Watched)
}

func TestSuppressionIsReadOnTheNextPage(t *testing.T) {
	d := newDB(t)
	ctx := context.Background()
	viewer, channel := uuid.NewV7(), uuid.NewV7()
	video := d.publish(t, channel, nil, epoch)
	sibling := d.publish(t, channel, nil, epoch)
	other := d.publish(t, uuid.NewV7(), nil, epoch)
	cfg := testConfig()
	rec := NewRecommender(cfg, d.store, NewProfiles(d.store, cfg), NewMetrics(), fixed(epoch))
	home := func() []uuid.UUID {
		page, err := rec.Recommend(ctx, Request{Surface: models.SurfaceHome, Viewer: &viewer})
		require.NoError(t, err)

		return ids(page)
	}
	require.ElementsMatch(t, []uuid.UUID{video, sibling, other}, home())

	first, err := d.store.SetSuppression(ctx, viewer, models.SuppressVideo, video, epoch)
	require.NoError(t, err)
	assert.ElementsMatch(t, []uuid.UUID{sibling, other}, home(), "the very next call reflects it")
	again, err := d.store.SetSuppression(
		ctx,
		viewer,
		models.SuppressVideo,
		video,
		epoch.Add(time.Hour),
	)
	require.NoError(t, err)
	assert.Equal(t, first.UTC(), again.UTC(), "setting it twice keeps the original time")

	_, err = d.store.SetSuppression(ctx, viewer, models.SuppressChannel, channel, epoch)
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{other}, home())

	require.NoError(t, d.store.ClearSuppression(ctx, viewer, models.SuppressChannel, channel))
	require.NoError(t, d.store.ClearSuppression(ctx, viewer, models.SuppressVideo, video))
	require.NoError(
		t,
		d.store.ClearSuppression(ctx, viewer, models.SuppressVideo, video),
		"idempotent",
	)
	assert.ElementsMatch(t, []uuid.UUID{video, sibling, other}, home())
}

func TestTrendingRebuild(t *testing.T) {
	d := newDB(t)
	ctx := context.Background()
	now := epoch
	hot := d.publish(t, uuid.NewV7(), &music, now.Add(-time.Hour))
	cooling := d.publish(t, uuid.NewV7(), &gaming, now.Add(-time.Hour))
	ancient := d.publish(t, uuid.NewV7(), nil, now.Add(-time.Hour))
	fan := uuid.NewV7()

	// Three recent views beat four from a day ago: velocity is decayed.
	for range 3 {
		d.view(t, hot, nil, now.Add(-time.Hour))
	}
	for range 4 {
		d.view(t, cooling, nil, now.Add(-24*time.Hour))
	}
	d.view(t, ancient, nil, now.Add(-72*time.Hour)) // Outside the window.
	d.tx(t, func(tx *sql.Tx) error {
		return d.store.ApplyRating(
			ctx,
			tx,
			fan,
			cooling,
			RatingNone,
			RatingLike,
			now.Add(-2*time.Hour),
		)
	})

	n, err := d.store.RebuildTrending(ctx, "ZZ", now)
	require.NoError(t, err)
	assert.Equal(t, int64(4), n, "two overall entries and one per category")

	snap, err := d.store.Snapshot(ctx, "ZZ", nil)
	require.NoError(t, err)
	assert.Equal(t, now, snap.ComputedAt.UTC())
	require.Len(t, snap.Items, 2)
	assert.Equal(t, hot, snap.Items[0].VideoID)
	assert.Equal(t, 1, snap.Items[0].Rank)
	half := func(age time.Duration) float64 { return mathExp2(-age.Hours() / 12) }
	assert.InDelta(t, 3*half(time.Hour), snap.Items[0].Score, 1e-9)
	assert.InDelta(t, 4*half(24*time.Hour)+2*half(2*time.Hour), snap.Items[1].Score, 1e-9)
	assert.InDelta(
		t,
		6.0/48,
		snap.Items[1].Velocity,
		1e-9,
		"four views and a like worth two, per hour",
	)

	music, err := d.store.Snapshot(ctx, "ZZ", &music)
	require.NoError(t, err)
	require.Len(t, music.Items, 1)
	assert.Equal(t, hot, music.Items[0].VideoID)

	it, err := d.store.Item(ctx, cooling)
	require.NoError(t, err)
	assert.InDelta(t, 6.0/48, it.Velocity, 1e-6, "the global rebuild writes velocity")

	cands, found, err := d.store.TrendingCandidates(ctx, "ZZ", nil, 1)
	require.NoError(t, err)
	assert.True(t, found)
	require.Len(t, cands, 1)
	assert.Equal(t, hot, cands[0].VideoID)

	// A regional rebuild counts only viewers from the region.
	_, err = d.Exec(
		`insert into recommendation.viewers (viewer_id, region) values ($1, 'GB')`,
		fan.String(),
	)
	require.NoError(t, err)
	n, err = d.store.RebuildTrending(ctx, "GB", now)
	require.NoError(t, err)
	assert.Equal(t, int64(2), n)
	gb, err := d.store.Snapshot(ctx, "GB", nil)
	require.NoError(t, err)
	require.Len(t, gb.Items, 1)
	assert.Equal(t, cooling, gb.Items[0].VideoID)

	// Rebuilding replaces; a video gone cold drops its velocity.
	_, err = d.store.RebuildTrending(ctx, "ZZ", now.Add(30*24*time.Hour))
	require.NoError(t, err)
	snap, err = d.store.Snapshot(ctx, "ZZ", nil)
	require.NoError(t, err)
	assert.Empty(t, snap.Items)
	it, _ = d.store.Item(ctx, cooling)
	assert.InDelta(t, 0, it.Velocity, 0)
	_, err = d.store.Snapshot(ctx, "ZZ", &music.Items[0].VideoID)
	assert.ErrorIs(t, err, models.ErrNotFound)
}

func TestCovisitationRebuild(t *testing.T) {
	d := newDB(t)
	ctx := context.Background()
	channel := uuid.NewV7()
	v1, v2, v3 := d.publish(
		t,
		channel,
		nil,
		epoch,
	), d.publish(
		t,
		channel,
		nil,
		epoch,
	), d.publish(
		t,
		channel,
		nil,
		epoch,
	)
	a, b, c := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	for _, viewer := range []uuid.UUID{a, b} {
		d.view(t, v1, &viewer, epoch.Add(-time.Hour))
		d.view(t, v2, &viewer, epoch.Add(-40*time.Minute))
	}
	d.view(t, v1, &c, epoch.Add(-5*time.Hour))
	d.view(t, v3, &c, epoch.Add(-5*time.Hour+30*time.Minute)) // Within the hour.
	d.view(t, v3, &a, epoch.Add(-10*time.Hour))               // Too far from a's v1.
	d.view(t, v2, &b, epoch.Add(-30*24*time.Hour))            // Outside the lookback.

	n, err := d.store.RebuildCovisitation(ctx, epoch)
	require.NoError(t, err)
	assert.Equal(t, int64(4), n, "v1↔v2 and v1↔v3, both ways")

	related, err := d.store.CovisitedCandidates(ctx, v1, 10)
	require.NoError(t, err)
	require.Len(t, related, 2)
	assert.Equal(t, v2, related[0].VideoID)
	assert.InDelta(t, 2, related[0].Covisitation, 0)
	assert.Equal(t, v3, related[1].VideoID)
	assert.Equal(t, []models.Source{models.SourceCovisitation}, related[0].Sources)

	cfg := testConfig()
	cfg.Covisitation.TopK = 1
	_, err = NewStore(d.DB.DB, cfg).RebuildCovisitation(ctx, epoch)
	require.NoError(t, err)
	related, err = d.store.CovisitedCandidates(ctx, v1, 10)
	require.NoError(t, err)
	assert.Len(t, related, 1, "only the strongest is kept")

	d.tx(t, func(tx *sql.Tx) error { return d.store.ApplyDeleted(ctx, tx, v2, epoch) })
	related, _ = d.store.CovisitedCandidates(ctx, v1, 10)
	assert.Empty(t, related, "deletion drops co-visitation")
}

func TestDecay(t *testing.T) {
	d := newDB(t)
	ctx := context.Background()
	video := d.publish(t, uuid.NewV7(), &music, epoch)
	fading, fresh := uuid.NewV7(), uuid.NewV7()
	d.view(t, video, &fading, epoch.Add(-365*24*time.Hour))
	d.view(t, video, &fresh, epoch)
	_, err := d.Exec(`insert into recommendation.jobs (id, job, state, completed_at)
		values ($1, 'decay', 'completed', $2)`, uuid.NewV7().String(), epoch.Add(-48*time.Hour))
	require.NoError(t, err)

	n, err := d.store.Decay(ctx, epoch)
	require.NoError(t, err)
	assert.Positive(t, n)
	assert.Equal(
		t,
		0,
		d.count(t, `select count(*) from recommendation.affinities where viewer_id = $1`,
			fading.String()),
		"a year-old interest is forgotten",
	)
	assert.Equal(t, 0, d.count(t, `select count(*) from recommendation.views where viewer_id = $1`,
		fading.String()), "views past retention go")
	assert.Equal(t, 0, d.count(t, `select count(*) from recommendation.jobs`))

	var weight float64
	var ref time.Time
	require.NoError(t, d.QueryRow(`select weight, ref_at from recommendation.affinities
		where viewer_id = $1 and kind = 'category'`, fresh.String()).Scan(&weight, &ref))
	assert.InDelta(t, 1, weight, 1e-9)
	assert.Equal(t, epoch, ref.UTC())
}

func TestJobLeases(t *testing.T) {
	d := newDB(t)
	ctx := context.Background()

	job, err := d.store.EnqueueJob(ctx, models.JobTrending, "ZZ")
	require.NoError(t, err)
	assert.Equal(t, "queued", job.State)
	assert.Equal(t, "ZZ", job.Region)
	pending, err := d.store.EnqueueJob(ctx, models.JobTrending, "ZZ")
	require.ErrorIs(t, err, models.ErrJobActive)
	assert.Equal(t, job.ID, pending.ID)
	other, err := d.store.EnqueueJob(ctx, models.JobTrending, "GB")
	require.NoError(t, err, "another region is another job")

	leased, err := d.store.LeaseJob(ctx, "w1", time.Minute)
	require.NoError(t, err)
	assert.Equal(t, job.ID, leased.ID, "oldest first")
	assert.Equal(t, "running", leased.State)
	assert.Equal(t, "w1", leased.WorkerID)
	require.NotNil(t, leased.LeaseExpiresAt)

	second, err := d.store.LeaseJob(ctx, "w2", time.Minute)
	require.NoError(t, err)
	assert.Equal(t, other.ID, second.ID)
	none, err := d.store.LeaseJob(ctx, "w2", time.Minute)
	require.NoError(t, err)
	assert.Nil(t, none)

	// w1 dies: its lease expires and w2 takes the job over.
	_, err = d.Exec(`update recommendation.jobs set lease_expires_at = now() - interval '1 second'
		where id = $1`, job.ID.String())
	require.NoError(t, err)
	retaken, err := d.store.LeaseJob(ctx, "w2", time.Minute)
	require.NoError(t, err)
	assert.Equal(t, job.ID, retaken.ID)
	assert.Equal(t, "w2", retaken.WorkerID)

	require.NoError(t, d.store.FinishJob(ctx, leased, 5, nil), "the old worker writes nothing")
	assert.Equal(
		t,
		0,
		d.count(t, `select count(*) from recommendation.jobs where state = 'completed'`),
	)
	require.NoError(t, d.store.FinishJob(ctx, retaken, 5, nil))
	require.NoError(t, d.store.FinishJob(ctx, second, 0, assert.AnError))

	var rows int64
	var state, reason string
	require.NoError(
		t,
		d.QueryRow(`select state, rows_written from recommendation.jobs where id = $1`,
			job.ID.String()).Scan(&state, &rows),
	)
	assert.Equal(t, "completed", state)
	assert.Equal(t, int64(5), rows)
	require.NoError(
		t,
		d.QueryRow(`select state, failure_reason from recommendation.jobs where id = $1`,
			other.ID.String()).Scan(&state, &reason),
	)
	assert.Equal(t, "failed", state)
	assert.Equal(t, assert.AnError.Error(), reason)

	_, err = d.store.EnqueueJob(ctx, models.JobTrending, "ZZ")
	assert.NoError(t, err, "a finished job does not block the next")
}

func TestProfileSync(t *testing.T) {
	d := newDB(t)
	ctx := context.Background()
	a := models.Profile{Name: "a", Weights: models.Weights{Recency: 1}, CandidatePoolSize: 10}
	b := models.Profile{Name: "b", Weights: models.Weights{Popularity: 1}, CandidatePoolSize: 20}

	require.NoError(t, d.store.SyncProfiles(ctx, []models.Profile{a, b}, "a"))
	list, err := d.store.Profiles(ctx)
	require.NoError(t, err)
	require.Len(t, list, 2)
	assert.True(t, list[0].Active)
	assert.False(t, list[1].Active)

	active, err := d.store.ActivateProfile(ctx, "b")
	require.NoError(t, err)
	assert.Equal(t, "b", active.Name)
	assert.True(t, active.Active)
	_, err = d.store.ActivateProfile(ctx, "b")
	require.NoError(t, err, "activating the active profile is a no-op")
	_, err = d.store.ActivateProfile(ctx, "zz")
	require.ErrorIs(t, err, models.ErrNotFound)

	b.Weights.Popularity = 5
	require.NoError(t, d.store.SyncProfiles(ctx, []models.Profile{a, b}, "a"))
	list, _ = d.store.Profiles(ctx)
	assert.True(t, list[1].Active, "the database keeps the choice")
	assert.InDelta(t, 5, list[1].Weights.Popularity, 0, "configuration owns the weights")

	require.NoError(t, d.store.SyncProfiles(ctx, []models.Profile{a}, "a"))
	list, _ = d.store.Profiles(ctx)
	assert.True(t, list[0].Active, "a removed profile hands back to the fallback")
	assert.False(t, list[1].Active)
}

func TestDeleteViewer(t *testing.T) {
	d := newDB(t)
	ctx := context.Background()
	gone, stays, goneChannel := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	video := d.publish(t, goneChannel, &music, epoch)
	d.view(t, video, &gone, epoch)
	d.view(t, video, &stays, epoch)
	d.tx(t, func(tx *sql.Tx) error {
		return d.store.ApplySubscription(ctx, tx, stays, goneChannel, true, epoch)
	})
	d.tx(t, func(tx *sql.Tx) error {
		return d.store.ApplyRating(ctx, tx, gone, video, RatingNone, RatingLike, epoch)
	})
	_, err := d.store.SetSuppression(ctx, gone, models.SuppressVideo, video, epoch)
	require.NoError(t, err)
	_, err = d.store.SetSuppression(ctx, stays, models.SuppressChannel, goneChannel, epoch)
	require.NoError(t, err)
	require.NoError(t, d.store.ResetSignals(ctx, gone, epoch.Add(-time.Hour)))

	d.tx(
		t,
		func(tx *sql.Tx) error { return d.store.DeleteViewer(ctx, tx, gone, []uuid.UUID{goneChannel}) },
	)
	for _, table := range []string{"affinities", "viewers", "suppressions", "views", "ratings"} {
		assert.Equal(
			t,
			0,
			d.count(t, `select count(*) from recommendation.`+table+` where viewer_id = $1`,
				gone.String()),
			table,
		)
	}
	assert.Equal(
		t,
		0,
		d.count(t, `select count(*) from recommendation.subscriptions`),
		"their channel's followers",
	)
	assert.Equal(t, 0, d.count(t, `select count(*) from recommendation.suppressions`))
	assert.Equal(
		t,
		0,
		d.count(t, `select count(*) from recommendation.affinities where kind = 'channel'`),
	)
	assert.Equal(
		t,
		1,
		d.count(
			t,
			`select count(*) from recommendation.views where viewer_id = $1`,
			stays.String(),
		),
	)

	d.tx(t, func(tx *sql.Tx) error { return d.store.DeleteViewer(ctx, tx, stays, nil) })
	assert.Equal(t, 0, d.count(t, `select count(*) from recommendation.views`))
}

func TestStoreErrorsOnAClosedDatabase(t *testing.T) {
	d := newDB(t)
	ctx := context.Background()
	require.NoError(t, d.Close())
	s := d.store
	id := uuid.NewV7()
	_, err := s.Signals(ctx, []uuid.UUID{id}, epoch)
	assert.Error(t, err)
	_, err = s.Item(ctx, id)
	assert.Error(t, err)
	_, err = s.SubscriptionCandidates(ctx, id, epoch, 1)
	assert.Error(t, err)
	_, _, err = s.TrendingCandidates(ctx, "ZZ", nil, 1)
	assert.Error(t, err)
	_, err = s.AffinityCandidates(ctx, []uuid.UUID{id}, nil, epoch, 1)
	assert.Error(t, err)
	_, err = s.FreshCandidates(ctx, nil, epoch, 1)
	assert.Error(t, err)
	_, err = s.CovisitedCandidates(ctx, id, 1)
	assert.Error(t, err)
	_, err = s.Filter(ctx, id, nil, nil)
	assert.Error(t, err)
	_, err = s.SetSuppression(ctx, id, models.SuppressVideo, id, epoch)
	assert.Error(t, err)
	assert.Error(t, s.ClearSuppression(ctx, id, models.SuppressVideo, id))
	assert.Error(t, s.ResetSignals(ctx, id, epoch))
	_, err = s.Snapshot(ctx, "ZZ", nil)
	assert.Error(t, err)
	assert.Error(t, s.SyncProfiles(ctx, nil, "a"))
	_, err = s.Profiles(ctx)
	assert.Error(t, err)
	_, err = s.ActivateProfile(ctx, "a")
	assert.Error(t, err)
	_, err = s.EnqueueJob(ctx, models.JobDecay, "")
	assert.Error(t, err)
	_, err = s.LeaseJob(ctx, "w", time.Minute)
	assert.Error(t, err)
	assert.Error(t, s.FinishJob(ctx, &models.Job{ID: id}, 0, nil))
	_, err = s.RebuildTrending(ctx, "ZZ", epoch)
	assert.Error(t, err)
	_, err = s.RebuildCovisitation(ctx, epoch)
	assert.Error(t, err)
	_, err = s.Decay(ctx, epoch)
	assert.Error(t, err)
}
