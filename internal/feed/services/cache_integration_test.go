package services

import (
	"context"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/franco-grobler/streamy-backend/internal/feed"
	"github.com/franco-grobler/streamy-backend/internal/feed/models"
	feedmigrations "github.com/franco-grobler/streamy-backend/migrations/feed"
	"github.com/franco-grobler/streamy-backend/pkg/migrate"
	"github.com/franco-grobler/streamy-backend/pkg/pg/pgtest"
)

func newCache(t *testing.T) (*Cache, *pgtest.DB) {
	t.Helper()
	db := pgtest.New(t)
	_, err := migrate.Apply(
		context.Background(),
		db.DB,
		migrate.Module{Schema: "feed", FS: feedmigrations.FS()},
	)
	require.NoError(t, err)

	return NewCache(db.DB), db
}

func page(channel *uuid.UUID, videos ...uuid.UUID) *models.Page {
	p := &models.Page{NextCursor: "next"}
	for _, v := range videos {
		p.Cards = append(
			p.Cards,
			models.Card{VideoID: v, Title: "t", ChannelID: channel, Views: ptr(int64(3))},
		)
	}

	return p
}

func TestCacheRoundTripAndFreshness(t *testing.T) {
	c, _ := newCache(t)
	ctx := context.Background()
	viewer, channel, video := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	r := Request{Surface: models.SurfaceHome, Viewer: &viewer}
	key := Key(r)

	got, err := c.Get(ctx, key, time.Minute, now)
	require.NoError(t, err)
	assert.Nil(t, got, "a miss")

	require.NoError(t, c.Put(ctx, key, r, page(&channel, video), now))
	got, err = c.Get(ctx, key, time.Minute, now.Add(30*time.Second))
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "next", got.NextCursor)
	require.Len(t, got.Cards, 1)
	assert.Equal(t, video, got.Cards[0].VideoID)
	assert.Equal(t, int64(3), *got.Cards[0].Views)
	assert.Nil(t, got.Cards[0].CommentCount, "absent stays absent")

	got, err = c.Get(ctx, key, time.Minute, now.Add(2*time.Minute))
	require.NoError(t, err)
	assert.Nil(t, got, "too old for this use")

	require.NoError(t, c.Put(ctx, key, r, page(nil), now.Add(time.Hour)), "a rewrite replaces")
	got, _ = c.Get(ctx, key, time.Minute, now.Add(time.Hour))
	assert.Empty(t, got.Cards)
}

func TestCacheInvalidation(t *testing.T) {
	c, db := newCache(t)
	ctx := context.Background()
	viewer, other := uuid.NewV7(), uuid.NewV7()
	channel, video, unrelated := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	put := func(r Request, p *models.Page) {
		require.NoError(t, c.Put(ctx, Key(r), r, p, now))
	}
	count := func() int {
		var n int
		require.NoError(t, db.QueryRow(`select count(*) from feed.pages`).Scan(&n))
		return n
	}

	put(Request{Surface: models.SurfaceHome}, page(&channel, video))
	put(Request{Surface: models.SurfaceHome, Viewer: &viewer}, page(nil, unrelated))
	put(Request{Surface: models.SurfaceTrending, Viewer: &other}, page(nil, unrelated))
	require.Equal(t, 3, count())

	require.NoError(t, c.InvalidateVideo(ctx, c.DB(), video))
	assert.Equal(t, 2, count())
	put(Request{Surface: models.SurfaceHome}, page(&channel, video))
	require.NoError(t, c.InvalidateChannel(ctx, c.DB(), channel))
	assert.Equal(t, 2, count())
	require.NoError(t, c.Forget(ctx, viewer))
	assert.Equal(t, 1, count())

	n, err := Sweep(
		ctx,
		c,
		feed.Config{Cache: feed.CacheConfig{FallbackTTL: time.Minute}},
		now.Add(time.Hour),
	)
	require.NoError(t, err)
	assert.Equal(t, int64(1), n)
	assert.Equal(t, 0, count())

	require.NoError(t, db.Close())
	_, err = c.Get(ctx, "k", time.Minute, now)
	require.Error(t, err)
	require.Error(t, c.Put(ctx, "k", Request{}, page(nil), now))
	require.Error(t, c.InvalidateVideo(ctx, c.DB(), video))
	require.Error(t, c.InvalidateChannel(ctx, c.DB(), video))
	require.Error(t, c.Forget(ctx, video))
	_, err = c.Sweep(ctx, now)
	require.Error(t, err)
}

func TestCorruptCachedPageIsAnError(t *testing.T) {
	c, db := newCache(t)
	_, err := db.Exec(
		`insert into feed.pages (key, surface, video_ids, channel_ids, page, created_at)
		values ('k', 'home', '{}', '{}', '[1]', $1)`,
		now,
	)
	require.NoError(t, err)
	_, err = c.Get(context.Background(), "k", time.Minute, now)
	assert.Error(t, err)
}
