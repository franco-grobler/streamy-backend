package services

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/franco-grobler/streamy-backend/internal/feed"
	"github.com/franco-grobler/streamy-backend/internal/feed/feedtest"
	"github.com/franco-grobler/streamy-backend/internal/feed/models"
	engagementcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/engagement"
	recommendationscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/recommendations"
)

var now = time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)

// memCache is a fake PageCache.
type memCache struct {
	mu      sync.Mutex
	pages   map[string]*models.Page
	written map[string]time.Time
	forgot  []uuid.UUID
	err     error
	puts    int
}

func newMemCache() *memCache {
	return &memCache{pages: map[string]*models.Page{}, written: map[string]time.Time{}}
}

func (m *memCache) Get(
	_ context.Context,
	key string,
	maxAge time.Duration,
	at time.Time,
) (*models.Page, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return nil, m.err
	}
	p, ok := m.pages[key]
	if !ok || !m.written[key].After(at.Add(-maxAge)) {
		return nil, nil
	}
	clone := *p
	clone.Cards = append([]models.Card(nil), p.Cards...)

	return &clone, nil
}

func (m *memCache) Put(
	_ context.Context,
	key string,
	_ Request,
	page *models.Page,
	at time.Time,
) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.puts++
	if m.err != nil {
		return m.err
	}
	clone := *page
	m.pages[key], m.written[key] = &clone, at

	return nil
}

func (m *memCache) Forget(_ context.Context, viewer uuid.UUID) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.forgot = append(m.forgot, viewer)

	return m.err
}

type harness struct {
	world   *feedtest.World
	cache   *memCache
	builder *Builder
	clock   time.Time
}

func newHarness(n int, mutate ...func(*feed.Config)) *harness {
	h := &harness{world: feedtest.NewWorld(n), cache: newMemCache(), clock: now}
	cfg := feed.Config{}
	for _, m := range mutate {
		m(&cfg)
	}
	cfg.ApplyDefaults()
	w := h.world
	h.builder = NewBuilder(cfg, Ports{
		Recommendations: w.Recommendations, Video: w.Video, Users: w.Users,
		Engagement: w.Engagement, Comments: w.Comments,
	}, h.cache, NewMetrics(), slog.New(slog.NewTextHandler(io.Discard, nil)), func() time.Time { return h.clock })

	return h
}

// hydrationCalls counts the calls the world's hydration providers took.
func (h *harness) hydrationCalls() map[string]int {
	w := h.world
	return map[string]int{
		"IsVisibleTo":      w.Video.Calls("IsVisibleTo"),
		"GetVideos":        w.Video.Calls("GetVideos"),
		"GetChannels":      w.Users.Calls("GetChannels"),
		"GetVideoStats":    w.Engagement.Calls("GetVideoStats"),
		"GetViewerState":   w.Engagement.Calls("GetViewerState"),
		"GetCommentCounts": w.Comments.Calls("GetCommentCounts"),
	}
}

func TestAnonymousHomeIsFullyHydrated(t *testing.T) {
	h := newHarness(4)
	page, err := h.builder.Build(t.Context(), Request{Surface: models.SurfaceHome, Limit: 30})
	require.NoError(t, err)
	require.Len(t, page.Cards, 4)
	assert.Empty(t, page.Degraded)

	c := page.Cards[1]
	assert.Equal(t, h.world.VideoIDs[1], c.VideoID, "ranked order is kept")
	assert.Equal(t, "Video 1", c.Title)
	assert.Equal(t, h.world.ChannelIDs[0], *c.ChannelID)
	assert.Equal(t, "Channel 0", c.ChannelTitle)
	assert.NotEmpty(t, c.ChannelAvatarURL)
	assert.Equal(t, int32(61), *c.DurationSeconds)
	assert.Equal(t, feedtest.Published, *c.PublishedAt)
	assert.Equal(t, int64(100), *c.Views)
	assert.Equal(t, int64(1), *c.Likes)
	assert.Equal(t, int64(1), *c.CommentCount)
	assert.Equal(t, models.SourceFresh, c.Source)
	assert.Nil(t, c.ViewerSubscribed, "nobody to be subscribed")
	assert.Empty(t, c.ViewerRating)

	assert.Equal(t, map[string]int{
		"IsVisibleTo": 1, "GetVideos": 1, "GetChannels": 1, "GetVideoStats": 1,
		"GetViewerState": 0, "GetCommentCounts": 1,
	}, h.hydrationCalls(), "one call per port, and no viewer state for nobody")
	assert.Equal(
		t,
		recommendationscontract.Surface_SURFACE_HOME,
		h.world.Recommendations.Requests[0].GetSurface(),
	)
	assert.Empty(t, h.world.Recommendations.Requests[0].GetViewerId())
	assert.Equal(t, 1, h.cache.puts, "a whole page is cached")
	assert.Len(t, h.world.Users.Asked, 2, "each channel asked for once")
}

func TestCallsPerPageDoNotGrowWithThePage(t *testing.T) {
	for _, n := range []int{1, 7, 50} {
		h := newHarness(n)
		viewer := uuid.NewV7()
		_, err := h.builder.Build(
			t.Context(),
			Request{Surface: models.SurfaceHome, Viewer: &viewer},
		)
		require.NoError(t, err)
		for op, calls := range h.hydrationCalls() {
			assert.Equal(t, 1, calls, "%s for a page of %d", op, n)
		}
		assert.Equal(t, 1, h.world.Recommendations.Calls("Recommend"))
	}
}

func TestSignedInCardsCarryTheViewersState(t *testing.T) {
	h := newHarness(3)
	viewer := uuid.NewV7()
	first := h.world.VideoIDs[0].String()
	h.world.Engagement.Ratings[first] = engagementcontract.Rating_RATING_LIKE
	h.world.Engagement.Ratings[h.world.VideoIDs[1].String()] = engagementcontract.Rating_RATING_DISLIKE
	h.world.Engagement.Subscribed[h.world.ChannelIDs[0].String()] = true

	page, err := h.builder.Build(
		t.Context(),
		Request{Surface: models.SurfaceSubscriptions, Viewer: &viewer},
	)
	require.NoError(t, err)
	require.Len(t, page.Cards, 3)
	assert.Equal(t, "like", page.Cards[0].ViewerRating)
	assert.Equal(t, "dislike", page.Cards[1].ViewerRating)
	assert.Empty(t, page.Cards[2].ViewerRating)
	assert.True(t, *page.Cards[0].ViewerSubscribed)
	assert.Equal(
		t,
		viewer.String(),
		h.world.Video.Checked.GetViewerId(),
		"visibility is for this viewer",
	)
	state := h.world.Engagement.State
	assert.Len(t, state.GetVideoIds(), 3)
	assert.Equal(t, []string{h.world.ChannelIDs[0].String()}, state.GetChannelIds())
}

func TestEachHydrationProviderDegradesThePage(t *testing.T) {
	viewer := uuid.NewV7()
	cases := map[string]struct {
		fail     func(w *feedtest.World)
		degraded []models.Provider
		check    func(t *testing.T, c models.Card, h *harness)
	}{
		"users": {
			fail:     func(w *feedtest.World) { w.Users.Err = feedtest.ErrDown },
			degraded: []models.Provider{models.ProviderUsers},
			check: func(t *testing.T, c models.Card, _ *harness) {
				assert.Equal(t, "Video 0", c.Title, "titles, no channel names")
				assert.Empty(t, c.ChannelTitle)
				assert.Empty(t, c.ChannelAvatarURL)
				assert.NotNil(t, c.ChannelID)
				assert.NotNil(t, c.Views)
			},
		},
		"engagement stats": {
			fail:     func(w *feedtest.World) { w.Engagement.StatsErr = feedtest.ErrDown },
			degraded: []models.Provider{models.ProviderEngagement},
			check: func(t *testing.T, c models.Card, _ *harness) {
				assert.Nil(t, c.Views, "absent, not zero")
				assert.Nil(t, c.Likes)
				assert.NotNil(t, c.ViewerSubscribed)
				assert.NotNil(t, c.CommentCount)
			},
		},
		"engagement state": {
			fail:     func(w *feedtest.World) { w.Engagement.StateErr = feedtest.ErrDown },
			degraded: []models.Provider{models.ProviderEngagement},
			check: func(t *testing.T, c models.Card, _ *harness) {
				assert.Nil(t, c.ViewerSubscribed)
				assert.Empty(t, c.ViewerRating)
				assert.NotNil(t, c.Views)
			},
		},
		"comments": {
			fail:     func(w *feedtest.World) { w.Comments.Err = feedtest.ErrDown },
			degraded: []models.Provider{models.ProviderComments},
			check: func(t *testing.T, c models.Card, _ *harness) {
				assert.Nil(t, c.CommentCount)
				assert.NotNil(t, c.Views)
			},
		},
		"video metadata": {
			fail:     func(w *feedtest.World) { w.Video.VideosErr = feedtest.ErrDown },
			degraded: []models.Provider{models.ProviderVideo},
			check: func(t *testing.T, c models.Card, h *harness) {
				assert.Empty(t, c.Title, "the card is the id, its counts and its source")
				assert.Nil(t, c.ChannelID)
				assert.NotNil(t, c.Views)
				assert.Zero(t, h.world.Users.Calls("GetChannels"), "no channels to ask for")
				assert.Empty(t, h.world.Engagement.State.GetChannelIds())
			},
		},
		"everything but visibility": {
			fail: func(w *feedtest.World) {
				w.Video.VideosErr, w.Users.Err = feedtest.ErrDown, feedtest.ErrDown
				w.Engagement.StatsErr, w.Engagement.StateErr = feedtest.ErrDown, feedtest.ErrDown
				w.Comments.Err = feedtest.ErrDown
			},
			degraded: []models.Provider{
				models.ProviderVideo, models.ProviderEngagement, models.ProviderComments,
			},
			check: func(t *testing.T, c models.Card, _ *harness) {
				assert.Nil(t, c.Views)
				assert.Nil(t, c.CommentCount)
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness(3)
			tc.fail(h.world)
			page, err := h.builder.Build(
				t.Context(),
				Request{Surface: models.SurfaceHome, Viewer: &viewer},
			)
			require.NoError(t, err, "never a 500 for a partial failure")
			require.Len(t, page.Cards, 3)
			assert.Equal(t, tc.degraded, page.Degraded)
			tc.check(t, page.Cards[0], h)
			assert.Zero(t, h.cache.puts, "a degraded page is not cached")
		})
	}
}

func TestASlowProviderCostsItsDataNotTheLatency(t *testing.T) {
	h := newHarness(2, func(c *feed.Config) { c.Hydration.Timeout = 20 * time.Millisecond })
	h.world.Video.Delay = time.Second
	started := time.Now()
	page, err := h.builder.Build(t.Context(), Request{Surface: models.SurfaceHome})
	require.NoError(t, err)
	assert.Less(t, time.Since(started), 500*time.Millisecond)
	assert.Equal(t, []models.Provider{models.ProviderVideo}, page.Degraded)
	assert.Len(t, page.Cards, 2)
}

func TestVisibilityIsNeverGuessed(t *testing.T) {
	h := newHarness(3)
	hidden := h.world.VideoIDs[1]
	h.world.Video.Hide(hidden.String())
	gone := h.world.VideoIDs[2].String()
	delete(h.world.Video.Videos, gone)
	page, err := h.builder.Build(t.Context(), Request{Surface: models.SurfaceHome})
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{h.world.VideoIDs[0]}, page.VideoIDs(),
		"a hidden video is dropped, and so is one that vanished")

	h = newHarness(3)
	h.world.Video.VisibleErr = feedtest.ErrDown
	page, err = h.builder.Build(t.Context(), Request{Surface: models.SurfaceHome})
	require.NoError(t, err)
	assert.Empty(t, page.Cards, "unknown visibility drops every candidate")
	assert.Empty(t, page.Degraded, "and is not reported as a degraded provider")
}

func TestRankingFailureFallsBackToTheCachedPage(t *testing.T) {
	h := newHarness(3)
	viewer := uuid.NewV7()
	r := Request{Surface: models.SurfaceHome, Viewer: &viewer}
	_, err := h.builder.Build(t.Context(), r)
	require.NoError(t, err)

	h.world.Recommendations.Err = feedtest.ErrDown
	h.world.Video.Hide(h.world.VideoIDs[0].String())
	h.world.Reset()
	page, err := h.builder.Build(t.Context(), r)
	require.NoError(t, err)
	assert.Equal(t, []models.Provider{models.ProviderRecommendations}, page.Degraded)
	assert.Equal(
		t,
		h.world.VideoIDs[1:],
		page.VideoIDs(),
		"visibility is asked again for a cached page",
	)
	assert.Equal(t, 1, h.world.Video.Calls("IsVisibleTo"))
	assert.Zero(t, h.world.Video.Calls("GetVideos"), "the cached content is reused")

	h.clock = h.clock.Add(time.Hour)
	_, err = h.builder.Build(t.Context(), r)
	require.ErrorIs(
		t,
		err,
		ErrRankingUnavailable,
		"the cached page is too old, and no order is invented",
	)

	other := uuid.NewV7()
	_, err = h.builder.Build(t.Context(), Request{Surface: models.SurfaceHome, Viewer: &other})
	assert.ErrorIs(t, err, ErrRankingUnavailable)
}

func TestAnonymousPagesAreServedFromTheCache(t *testing.T) {
	h := newHarness(3)
	r := Request{Surface: models.SurfaceTrending, Region: "GB", Limit: 10}
	_, err := h.builder.Build(t.Context(), r)
	require.NoError(t, err)
	h.world.Reset()
	h.world.Video.Hide(h.world.VideoIDs[2].String())

	page, err := h.builder.Build(t.Context(), r)
	require.NoError(t, err)
	assert.Zero(t, h.world.Recommendations.Calls("Recommend"), "a fresh anonymous page is reused")
	assert.Equal(t, 1, h.world.Video.Calls("IsVisibleTo"), "but visibility never is")
	assert.Len(t, page.Cards, 2)
	assert.Empty(t, page.Degraded)

	h.clock = h.clock.Add(time.Minute)
	_, err = h.builder.Build(t.Context(), r)
	require.NoError(t, err)
	assert.Equal(t, 1, h.world.Recommendations.Calls("Recommend"), "an expired page is rebuilt")

	viewer := uuid.NewV7()
	signedIn := Request{Surface: models.SurfaceHome, Viewer: &viewer}
	for range 2 {
		_, err = h.builder.Build(t.Context(), signedIn)
		require.NoError(t, err)
	}
	assert.Equal(t, 3, h.world.Recommendations.Calls("Recommend"),
		"a personalised page is always ranked afresh, so not-interested shows at once")

	off := newHarness(1, func(c *feed.Config) { c.Cache.TTL = -1 })
	for range 2 {
		_, err = off.builder.Build(t.Context(), Request{Surface: models.SurfaceHome})
		require.NoError(t, err)
	}
	assert.Equal(t, 2, off.world.Recommendations.Calls("Recommend"))
}

func TestCacheFailuresAreNotFatal(t *testing.T) {
	h := newHarness(2)
	h.cache.err = errors.New("db down")
	page, err := h.builder.Build(t.Context(), Request{Surface: models.SurfaceHome})
	require.NoError(t, err)
	assert.Len(t, page.Cards, 2)

	viewer := uuid.NewV7()
	_, err = h.builder.Suppress(t.Context(), viewer, &h.world.VideoIDs[0], nil)
	require.NoError(t, err, "the suppression is recorded even if the cache cannot be dropped")
}

func TestBadCursorIsTheCallersFault(t *testing.T) {
	h := newHarness(1)
	h.world.Recommendations.Err = status.Error(codes.InvalidArgument, "cursor")
	_, err := h.builder.Build(t.Context(), Request{Surface: models.SurfaceHome, Cursor: "nope"})
	require.ErrorIs(t, err, ErrInvalidCursor)
	_, err = h.builder.Build(t.Context(), Request{Surface: models.SurfaceHome})
	require.ErrorIs(t, err, ErrRankingUnavailable, "without a cursor it is the ranking's fault")
}

func TestRelatedChecksTheSeed(t *testing.T) {
	h := newHarness(3, func(c *feed.Config) { c.Cache.TTL = -1 })
	seed := uuid.NewV7()
	r := Request{Surface: models.SurfaceRelated, Seed: &seed, Cursor: "c2", Limit: 20}

	_, err := h.builder.Build(t.Context(), r)
	require.ErrorIs(t, err, ErrNotFound, "an unknown or private seed")
	assert.Equal(
		t,
		seed.String(),
		h.world.Video.Checked.GetVideoIds()[0],
		"checked in the same call",
	)
	assert.Equal(t, 1, h.world.Video.Calls("IsVisibleTo"))

	h.world.Video.Visible[seed.String()] = true
	page, err := h.builder.Build(t.Context(), r)
	require.NoError(t, err)
	assert.Len(t, page.Cards, 3)
	req := h.world.Recommendations.Requests[1]
	assert.Equal(t, recommendationscontract.Surface_SURFACE_RELATED, req.GetSurface())
	assert.Equal(t, seed.String(), req.GetSeedVideoId())
	assert.Equal(t, "c2", req.GetCursor())
	assert.Equal(t, int32(20), req.GetLimit())

	h.world.Recommendations.Items = nil
	page, err = h.builder.Build(t.Context(), r)
	require.NoError(t, err)
	assert.Empty(t, page.Cards)

	h.world.Video.Visible[seed.String()] = false
	_, err = h.builder.Build(t.Context(), r)
	require.ErrorIs(t, err, ErrNotFound, "even with nothing to hydrate")

	// A cached related page is refused for a seed gone private too.
	h.world.Recommendations.Err = feedtest.ErrDown
	_, err = h.builder.Build(t.Context(), r)
	require.ErrorIs(t, err, ErrNotFound)
}

func TestRequestCarriesEveryParameter(t *testing.T) {
	h := newHarness(1)
	viewer, category := uuid.NewV7(), uuid.NewV7()
	h.world.Recommendations.Items = append(h.world.Recommendations.Items,
		&recommendationscontract.RankedItem{VideoId: "garbage"})
	h.world.Recommendations.NextCursor = "next"
	page, err := h.builder.Build(t.Context(), Request{
		Surface:  models.SurfaceTrending,
		Viewer:   &viewer,
		Region:   "DE",
		Category: &category,
		Limit:    5,
	})
	require.NoError(t, err)
	assert.Len(t, page.Cards, 1, "a malformed id is skipped")
	assert.Equal(t, "next", page.NextCursor)
	req := h.world.Recommendations.Requests[0]
	assert.Equal(t, "DE", req.GetRegion())
	assert.Equal(t, category.String(), req.GetCategoryId())
	assert.Equal(t, viewer.String(), req.GetViewerId())

	h.world.Recommendations.Items = nil
	empty, err := h.builder.Build(
		t.Context(),
		Request{Surface: models.SurfaceHome, Viewer: &viewer},
	)
	require.NoError(t, err)
	assert.Empty(t, empty.Cards)
	assert.Equal(t, 1, h.world.Video.Calls("IsVisibleTo"), "nothing to hydrate, nothing called")
}

func TestSuppressions(t *testing.T) {
	h := newHarness(1)
	viewer, video, channel := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	created := now.Add(-time.Hour)
	h.world.Recommendations.CreatedAt = created

	sup, err := h.builder.Suppress(t.Context(), viewer, &video, nil)
	require.NoError(t, err)
	assert.Equal(t, created, sup.CreatedAt)
	assert.Equal(t, &video, sup.VideoID)
	assert.True(t, h.world.Recommendations.IsSuppressed(viewer.String(), video.String(), ""))
	assert.Equal(t, []uuid.UUID{viewer}, h.cache.forgot, "the viewer's cached pages go")

	h.world.Recommendations.CreatedAt = time.Time{}
	sup, err = h.builder.Suppress(t.Context(), viewer, nil, &channel)
	require.NoError(t, err)
	assert.Equal(t, now, sup.CreatedAt, "the port's time, or now")
	require.NoError(t, h.builder.Unsuppress(t.Context(), viewer, nil, &channel))
	assert.False(t, h.world.Recommendations.IsSuppressed(viewer.String(), "", channel.String()))
	require.NoError(t, h.builder.Unsuppress(t.Context(), viewer, &video, nil))

	_, err = h.builder.Suppress(t.Context(), viewer, nil, nil)
	require.ErrorIs(t, err, ErrInvalidTarget)
	_, err = h.builder.Suppress(t.Context(), viewer, &video, &channel)
	require.ErrorIs(t, err, ErrInvalidTarget)
	require.ErrorIs(t, h.builder.Unsuppress(t.Context(), viewer, nil, nil), ErrInvalidTarget)

	h.world.Recommendations.WriteErr = feedtest.ErrDown
	_, err = h.builder.Suppress(t.Context(), viewer, &video, nil)
	require.ErrorIs(t, err, ErrSuppressionUnavailable, "writes do not degrade")
	require.ErrorIs(
		t,
		h.builder.Unsuppress(t.Context(), viewer, &video, nil),
		ErrSuppressionUnavailable,
	)
	h.world.Recommendations.WriteErr = status.Error(codes.InvalidArgument, "bad")
	_, err = h.builder.Suppress(t.Context(), viewer, &video, nil)
	require.ErrorIs(t, err, ErrInvalidTarget)
}

func TestKeyAndPageHelpers(t *testing.T) {
	viewer, seed, cat := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	a := Request{
		Surface:  models.SurfaceRelated,
		Viewer:   &viewer,
		Seed:     &seed,
		Category: &cat,
		Limit:    3,
	}
	assert.Equal(t, Key(a), Key(a))
	b := a
	b.Cursor = "x"
	assert.NotEqual(t, Key(a), Key(b))
	assert.NotEqual(
		t,
		Key(Request{Surface: models.SurfaceHome}),
		Key(Request{Surface: models.SurfaceHome, Viewer: &viewer}),
	)

	ch := uuid.NewV7()
	p := models.Page{Cards: []models.Card{{ChannelID: &ch}, {ChannelID: &ch}, {}}}
	assert.Equal(t, []uuid.UUID{ch}, p.ChannelIDs())
	p.Degrade(models.ProviderUsers)
	p.Degrade(models.ProviderUsers)
	assert.Len(t, p.Degraded, 1)
}

func BenchmarkBuild(b *testing.B) {
	for _, n := range []int{10, 50} {
		h := newHarness(n, func(c *feed.Config) { c.Cache.TTL = -1 })
		viewer := uuid.NewV7()
		b.Run(time.Duration(n).String(), func(b *testing.B) {
			for b.Loop() {
				_, _ = h.builder.Build(
					context.Background(),
					Request{Surface: models.SurfaceHome, Viewer: &viewer},
				)
			}
		})
	}
}
