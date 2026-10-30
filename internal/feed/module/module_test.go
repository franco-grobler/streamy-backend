package module

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/franco-grobler/streamy-backend/internal/feed"
	"github.com/franco-grobler/streamy-backend/internal/feed/feedtest"
	"github.com/franco-grobler/streamy-backend/internal/feed/models"
	"github.com/franco-grobler/streamy-backend/internal/feed/services"
	"github.com/franco-grobler/streamy-backend/pkg/authn"
	"github.com/franco-grobler/streamy-backend/pkg/bus"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/migrate"
	"github.com/franco-grobler/streamy-backend/pkg/outbox"
	"github.com/franco-grobler/streamy-backend/pkg/pg/pgtest"
	"github.com/franco-grobler/streamy-backend/pkg/platform"
)

type env struct {
	db     *pgtest.DB
	bus    bus.Bus
	world  *feedtest.World
	module *Module
}

func ports(w *feedtest.World) Ports {
	return Ports{
		Recommendations: w.Recommendations, Video: w.Video, Users: w.Users,
		Engagement: w.Engagement, Comments: w.Comments,
	}
}

func newEnv(t *testing.T, cfg feed.Config) *env {
	t.Helper()
	db := pgtest.New(t)
	_, err := migrate.Apply(context.Background(), db.DB, Migrations())
	require.NoError(t, err)

	w := feedtest.NewWorld(3)
	b := bus.NewMemory(bus.MemoryOptions{})
	m, err := New(cfg, platform.Deps{DB: db.DB, DSN: db.DSN, Bus: b}, ports(w))
	require.NoError(t, err)

	return &env{db: db, bus: b, world: w, module: m}
}

func deliver[T any, PT interface {
	*T
	proto.Message
}](t *testing.T, e *env, consumer, subject string, h outbox.TypedHandler[PT], payload PT) {
	t.Helper()
	msg, err := bus.NewMessage(context.Background(), subject, payload)
	require.NoError(t, err)
	handler := outbox.On[T, PT](e.module.outbox, e.db.DB, consumer, h)
	require.NoError(t, handler(context.Background(), msg))
	require.NoError(t, handler(context.Background(), msg), "a redelivery is a no-op")
}

func (e *env) pages(t *testing.T) int {
	t.Helper()
	var n int
	require.NoError(t, e.db.QueryRow(`select count(*) from feed.pages`).Scan(&n))

	return n
}

func TestNewValidates(t *testing.T) {
	_, err := New(feed.Config{}, platform.Deps{}, Ports{})
	require.Error(t, err)

	db := pgtest.New(t)
	deps := platform.Deps{DB: db.DB, Bus: bus.NewMemory(bus.MemoryOptions{})}
	_, err = New(feed.Config{}, deps, Ports{})
	require.Error(t, err, "every port is required")

	bad := feed.Config{Cache: feed.CacheConfig{TTL: time.Hour, FallbackTTL: time.Minute}}
	_, err = New(bad, deps, ports(feedtest.NewWorld(1)))
	require.Error(t, err)
}

func TestTheRankingFallbackSurvivesInPostgres(t *testing.T) {
	e := newEnv(t, feed.Config{})
	viewer := uuid.NewV7()
	r := services.Request{Surface: models.SurfaceHome, Viewer: &viewer, Limit: 30}

	page, err := e.module.builder.Build(context.Background(), r)
	require.NoError(t, err)
	require.Len(t, page.Cards, 3)
	assert.Equal(t, 1, e.pages(t))

	e.world.Recommendations.Err = feedtest.ErrDown
	page, err = e.module.builder.Build(context.Background(), r)
	require.NoError(t, err)
	assert.Equal(t, []models.Provider{models.ProviderRecommendations}, page.Degraded)
	assert.Len(t, page.Cards, 3)
	assert.Equal(t, "Channel 0", page.Cards[0].ChannelTitle, "the cached content round-trips")

	// Pressing not-interested drops the viewer's pages, so the fallback
	// cannot show the suppressed video again.
	e.world.Recommendations.Err = nil
	_, err = e.module.builder.Suppress(context.Background(), viewer, &e.world.VideoIDs[0], nil)
	require.NoError(t, err)
	assert.Equal(t, 0, e.pages(t))
	e.world.Recommendations.Err = feedtest.ErrDown
	_, err = e.module.builder.Build(context.Background(), r)
	assert.ErrorIs(t, err, services.ErrRankingUnavailable)
}

func TestEventsInvalidateCachedPages(t *testing.T) {
	e := newEnv(t, feed.Config{})
	ctx := context.Background()
	viewer, other := uuid.NewV7(), uuid.NewV7()
	build := func(v *uuid.UUID) {
		_, err := e.module.builder.Build(
			ctx,
			services.Request{Surface: models.SurfaceHome, Viewer: v},
		)
		require.NoError(t, err)
	}
	build(&viewer)
	build(&other)
	build(nil)
	require.Equal(t, 3, e.pages(t))

	video := e.world.VideoIDs[0].String()
	deliver(t, e, consumerVisibility, videocontract.SubjectVisibilityChanged, e.module.onVisibility,
		&videocontract.VideoVisibilityChanged{
			VideoId:    video,
			Current:    videocontract.Visibility_VISIBILITY_PRIVATE,
			OccurredAt: timestamppb.Now(),
		})
	assert.Equal(t, 0, e.pages(t), "every page holding the video goes")
	// An older change arriving late deletes nothing it should not: a
	// deletion commutes with everything.
	deliver(t, e, consumerVisibility, videocontract.SubjectVisibilityChanged, e.module.onVisibility,
		&videocontract.VideoVisibilityChanged{
			VideoId: video, Current: videocontract.Visibility_VISIBILITY_PUBLIC,
			OccurredAt: timestamppb.New(time.Now().Add(-time.Hour)),
		})

	build(&viewer)
	build(&other)
	deliver(t, e, consumerDeleted, videocontract.SubjectDeleted, e.module.onDeleted,
		&videocontract.VideoDeleted{VideoId: e.world.VideoIDs[2].String()})
	assert.Equal(t, 0, e.pages(t))

	build(&viewer)
	build(&other)
	deliver(t, e, consumerChannel, userscontract.SubjectChannelUpdated, e.module.onChannelUpdated,
		&userscontract.UsersChannelUpdated{ChannelId: e.world.ChannelIDs[0].String()})
	assert.Equal(t, 0, e.pages(t), "pages showing the channel are rebuilt with its new name")

	build(&viewer)
	build(&other)
	deliver(t, e, consumerProfile, userscontract.SubjectProfileDeleted, e.module.onProfileDeleted,
		&userscontract.UsersProfileDeleted{UserId: viewer.String()})
	assert.Equal(t, 1, e.pages(t), "only the deleted viewer's pages")
	deliver(t, e, consumerProfile, userscontract.SubjectProfileDeleted, e.module.onProfileDeleted,
		&userscontract.UsersProfileDeleted{
			UserId:     uuid.NewV7().String(),
			ChannelIds: []string{e.world.ChannelIDs[0].String()},
		})
	assert.Equal(t, 0, e.pages(t), "and pages showing the channels they owned")
}

func TestMalformedEventsAreDeadLettered(t *testing.T) {
	e := newEnv(t, feed.Config{})
	ctx := context.Background()
	for name, err := range map[string]error{
		"visibility": e.module.onVisibility(ctx, nil, bus.Message{}, &videocontract.VideoVisibilityChanged{VideoId: "x"}),
		"deleted":    e.module.onDeleted(ctx, nil, bus.Message{}, &videocontract.VideoDeleted{VideoId: "x"}),
		"channel":    e.module.onChannelUpdated(ctx, nil, bus.Message{}, &userscontract.UsersChannelUpdated{}),
		"profile":    e.module.onProfileDeleted(ctx, nil, bus.Message{}, &userscontract.UsersProfileDeleted{UserId: "x"}),
		"profile channels": e.module.onProfileDeleted(ctx, nil, bus.Message{},
			&userscontract.UsersProfileDeleted{UserId: uuid.NewV7().String(), ChannelIds: []string{"x"}}),
	} {
		require.Error(t, err, name)
	}
}

func TestSubscribeRegisterAndRun(t *testing.T) {
	e := newEnv(t, feed.Config{Cache: feed.CacheConfig{
		TTL:           time.Millisecond,
		FallbackTTL:   5 * time.Millisecond,
		SweepInterval: 10 * time.Millisecond,
	}})
	assert.Equal(t, "feed", e.module.Name())
	assert.Equal(t, "feed", Migrations().Schema)
	require.NoError(t, e.module.Subscribe())

	e.module.deps.Auth = authn.New(nil, "")
	mux := http.NewServeMux()
	e.module.Register(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/feed/home", nil))
	assert.Equal(t, http.StatusOK, rec.Code, "the route is mounted and anonymous home works")
	assert.Contains(t, rec.Body.String(), "Video 0")
	require.Equal(t, 1, e.pages(t))

	// An event on the bus reaches the invalidation.
	require.NoError(t, e.bus.Publish(context.Background(), videocontract.SubjectDeleted,
		&videocontract.VideoDeleted{VideoId: e.world.VideoIDs[0].String()}))
	require.Eventually(
		t,
		func() bool { return e.pages(t) == 0 },
		5*time.Second,
		10*time.Millisecond,
	)

	mux.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/feed/home", nil))
	require.Equal(t, 1, e.pages(t))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- e.module.Run(ctx) }()
	require.Eventually(
		t,
		func() bool { return e.pages(t) == 0 },
		5*time.Second,
		10*time.Millisecond,
		"the sweep bounds the cache",
	)
	cancel()
	require.NoError(t, <-done)
}
