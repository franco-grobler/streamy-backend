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
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/franco-grobler/streamy-backend/internal/recommendations"
	"github.com/franco-grobler/streamy-backend/pkg/authn"
	"github.com/franco-grobler/streamy-backend/pkg/bus"
	engagementcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/engagement"
	playbackcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/playback"
	contract "github.com/franco-grobler/streamy-backend/pkg/contracts/recommendations"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/migrate"
	"github.com/franco-grobler/streamy-backend/pkg/outbox"
	"github.com/franco-grobler/streamy-backend/pkg/pg/pgtest"
	"github.com/franco-grobler/streamy-backend/pkg/platform"
)

var music = uuid.MustParse("01928000-0000-7000-8000-000000000003")

type env struct {
	db     *pgtest.DB
	bus    bus.Bus
	module *Module
}

func newEnv(t *testing.T, mutate ...func(*recommendations.Config)) *env {
	t.Helper()
	db := pgtest.New(t)
	_, err := migrate.Apply(context.Background(), db.DB, Migrations())
	require.NoError(t, err)

	cfg := recommendations.Config{}
	for _, m := range mutate {
		m(&cfg)
	}
	b := bus.NewMemory(bus.MemoryOptions{})
	m, err := New(cfg, platform.Deps{DB: db.DB, DSN: db.DSN, Bus: b}, Ports{})
	require.NoError(t, err)

	return &env{db: db, bus: b, module: m}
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

func (e *env) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, e.db.QueryRow(query, args...).Scan(&n))

	return n
}

func (e *env) publish(t *testing.T, channel uuid.UUID, at time.Time) uuid.UUID {
	t.Helper()
	id := uuid.NewV7()
	deliver(t, e, consumerPublished, videocontract.SubjectPublished, e.module.onPublished,
		&videocontract.VideoPublished{
			VideoId: id.String(), ChannelId: channel.String(), CategoryId: music.String(),
			DurationSeconds: 120, PublishedAt: timestamppb.New(at),
			Visibility: videocontract.Visibility_VISIBILITY_PUBLIC, OccurredAt: timestamppb.New(at),
		})

	return id
}

func (e *env) home(t *testing.T, viewer *uuid.UUID) []string {
	t.Helper()
	req := &contract.RecommendRequest{Surface: contract.Surface_SURFACE_HOME}
	if viewer != nil {
		req.ViewerId = viewer.String()
	}
	resp, err := e.module.Port().Recommend(context.Background(), req)
	require.NoError(t, err)
	out := make([]string, len(resp.GetItems()))
	for i, it := range resp.GetItems() {
		out[i] = it.GetVideoId()
	}

	return out
}

func TestNewValidates(t *testing.T) {
	_, err := New(recommendations.Config{}, platform.Deps{}, Ports{})
	require.Error(t, err, "a database and a bus are required")

	bad := recommendations.Config{ActiveProfile: "missing"}
	_, err = New(bad, platform.Deps{}, Ports{})
	require.Error(t, err)
}

func TestEventsBuildARankablePool(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	now := time.Now()
	channel, viewer := uuid.NewV7(), uuid.NewV7()
	video := e.publish(t, channel, now.Add(-time.Hour))
	assert.Equal(t, []string{video.String()}, e.home(t, nil))

	deliver(t, e, consumerUpdated, videocontract.SubjectUpdated, e.module.onUpdated,
		&videocontract.VideoUpdated{
			VideoId: video.String(), CategoryId: music.String(),
			DurationSeconds: 30, OccurredAt: timestamppb.New(now),
		})
	deliver(t, e, consumerView, playbackcontract.SubjectViewRecorded, e.module.onView,
		&playbackcontract.PlaybackViewRecorded{
			VideoId: video.String(), ChannelId: channel.String(), ViewerId: viewer.String(),
			OccurredAt: timestamppb.New(now),
		})
	deliver(t, e, consumerView, playbackcontract.SubjectViewRecorded, e.module.onView,
		&playbackcontract.PlaybackViewRecorded{VideoId: video.String(), ClientId: "anon"})
	assert.Equal(
		t,
		2,
		e.count(t, `select views from recommendation.items`),
		"each view counted once",
	)

	deliver(t, e, consumerRating, engagementcontract.SubjectRatingChanged, e.module.onRating,
		&engagementcontract.EngagementRatingChanged{
			VideoId:    video.String(),
			ViewerId:   viewer.String(),
			Previous:   engagementcontract.Rating_RATING_NONE,
			Current:    engagementcontract.Rating_RATING_LIKE,
			OccurredAt: timestamppb.New(now),
		})
	deliver(t, e, consumerRating, engagementcontract.SubjectRatingChanged, e.module.onRating,
		&engagementcontract.EngagementRatingChanged{
			VideoId: video.String(), ViewerId: uuid.NewV7().String(),
			Current: engagementcontract.Rating_RATING_DISLIKE,
		})
	assert.Equal(t, 1, e.count(t, `select likes from recommendation.items`))
	assert.Equal(t, 1, e.count(t, `select dislikes from recommendation.items`))

	deliver(
		t,
		e,
		consumerSubscribed,
		engagementcontract.SubjectSubscriptionCreated,
		e.module.onSubscribed,
		&engagementcontract.EngagementSubscriptionCreated{
			ChannelId:    channel.String(),
			SubscriberId: viewer.String(),
			OccurredAt:   timestamppb.New(now),
		},
	)
	sub, err := e.module.Port().Recommend(ctx, &contract.RecommendRequest{
		Surface: contract.Surface_SURFACE_SUBSCRIPTIONS, ViewerId: viewer.String(),
	})
	require.NoError(t, err)
	require.Len(t, sub.GetItems(), 1)
	assert.Equal(
		t,
		contract.CandidateSource_CANDIDATE_SOURCE_SUBSCRIPTIONS,
		sub.GetItems()[0].GetSource(),
	)
	assert.False(t, sub.GetColdStart())
	assert.Equal(t, "default", sub.GetRankingProfile())

	deliver(
		t,
		e,
		consumerUnsubscribed,
		engagementcontract.SubjectSubscriptionDeleted,
		e.module.onUnsubscribed,
		&engagementcontract.EngagementSubscriptionDeleted{
			ChannelId: channel.String(), SubscriberId: viewer.String(),
			OccurredAt: timestamppb.New(now.Add(time.Second)),
		},
	)
	sub, err = e.module.Port().Recommend(ctx, &contract.RecommendRequest{
		Surface: contract.Surface_SURFACE_SUBSCRIPTIONS, ViewerId: viewer.String(),
	})
	require.NoError(t, err)
	assert.Empty(t, sub.GetItems())

	// The viewer watched it, so home no longer offers it to them.
	assert.Empty(t, e.home(t, &viewer))
	assert.Equal(t, []string{video.String()}, e.home(t, nil))

	deliver(
		t,
		e,
		consumerChannelUpdated,
		userscontract.SubjectChannelUpdated,
		e.module.onChannelUpdated,
		&userscontract.UsersChannelUpdated{ChannelId: channel.String()},
	)

	deliver(t, e, consumerVisibility, videocontract.SubjectVisibilityChanged, e.module.onVisibility,
		&videocontract.VideoVisibilityChanged{
			VideoId:    video.String(),
			ChannelId:  channel.String(),
			Current:    videocontract.Visibility_VISIBILITY_UNLISTED,
			OccurredAt: timestamppb.New(now.Add(time.Minute)),
		})
	assert.Empty(t, e.home(t, nil), "an unlisted video leaves the pool")
	deliver(t, e, consumerVisibility, videocontract.SubjectVisibilityChanged, e.module.onVisibility,
		&videocontract.VideoVisibilityChanged{
			VideoId: video.String(), Current: videocontract.Visibility_VISIBILITY_PUBLIC,
			OccurredAt: timestamppb.New(now.Add(30 * time.Second)),
		})
	assert.Empty(t, e.home(t, nil), "an older change arriving late is ignored")

	deliver(
		t,
		e,
		consumerProfileDeleted,
		userscontract.SubjectProfileDeleted,
		e.module.onProfileDeleted,
		&userscontract.UsersProfileDeleted{
			UserId:     viewer.String(),
			ChannelIds: []string{uuid.NewV7().String()},
		},
	)
	assert.Equal(
		t,
		0,
		e.count(t, `select count(*) from recommendation.affinities where viewer_id = $1`,
			viewer.String()),
	)

	deliver(t, e, consumerDeleted, videocontract.SubjectDeleted, e.module.onDeleted,
		&videocontract.VideoDeleted{VideoId: video.String()})
	assert.Equal(t, 0, e.count(t, `select count(*) from recommendation.items`))
	assert.Equal(t, 1, e.count(t, `select count(*) from recommendation.deleted_videos`))
}

func TestMalformedEventsAreDeadLettered(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	good := uuid.NewV7().String()
	for name, err := range map[string]error{
		"published":         e.module.onPublished(ctx, nil, bus.Message{}, &videocontract.VideoPublished{VideoId: "x"}),
		"published channel": e.module.onPublished(ctx, nil, bus.Message{}, &videocontract.VideoPublished{VideoId: good}),
		"published category": e.module.onPublished(ctx, nil, bus.Message{},
			&videocontract.VideoPublished{VideoId: good, ChannelId: good, CategoryId: "x"}),
		"updated":          e.module.onUpdated(ctx, nil, bus.Message{}, &videocontract.VideoUpdated{VideoId: "x"}),
		"updated category": e.module.onUpdated(ctx, nil, bus.Message{}, &videocontract.VideoUpdated{VideoId: good, CategoryId: "x"}),
		"visibility":       e.module.onVisibility(ctx, nil, bus.Message{}, &videocontract.VideoVisibilityChanged{VideoId: "x"}),
		"visibility channel": e.module.onVisibility(ctx, nil, bus.Message{},
			&videocontract.VideoVisibilityChanged{VideoId: good, ChannelId: "x"}),
		"deleted": e.module.onDeleted(ctx, nil, bus.Message{}, &videocontract.VideoDeleted{VideoId: "x"}),
		"view":    e.module.onView(ctx, nil, bus.Message{}, &playbackcontract.PlaybackViewRecorded{VideoId: "x"}),
		"view channel": e.module.onView(ctx, nil, bus.Message{},
			&playbackcontract.PlaybackViewRecorded{VideoId: good, ChannelId: "x"}),
		"view viewer": e.module.onView(ctx, nil, bus.Message{},
			&playbackcontract.PlaybackViewRecorded{VideoId: good, ViewerId: "x"}),
		"view nobody": e.module.onView(ctx, nil, bus.Message{}, &playbackcontract.PlaybackViewRecorded{VideoId: good}),
		"rating":      e.module.onRating(ctx, nil, bus.Message{}, &engagementcontract.EngagementRatingChanged{VideoId: "x"}),
		"rating viewer": e.module.onRating(ctx, nil, bus.Message{},
			&engagementcontract.EngagementRatingChanged{VideoId: good, ViewerId: "x"}),
		"subscribed": e.module.onSubscribed(ctx, nil, bus.Message{},
			&engagementcontract.EngagementSubscriptionCreated{ChannelId: "x"}),
		"unsubscribed": e.module.onUnsubscribed(ctx, nil, bus.Message{},
			&engagementcontract.EngagementSubscriptionDeleted{ChannelId: good, SubscriberId: "x"}),
		"channel": e.module.onChannelUpdated(ctx, nil, bus.Message{}, &userscontract.UsersChannelUpdated{ChannelId: "x"}),
		"profile": e.module.onProfileDeleted(ctx, nil, bus.Message{}, &userscontract.UsersProfileDeleted{UserId: "x"}),
		"profile channels": e.module.onProfileDeleted(ctx, nil, bus.Message{},
			&userscontract.UsersProfileDeleted{UserId: good, ChannelIds: []string{"x"}}),
	} {
		require.Error(t, err, name)
	}
	assert.Equal(t, "private", string(visibility(videocontract.Visibility_VISIBILITY_UNSPECIFIED)),
		"an unknown visibility is never guessed public")
}

func TestPortValidation(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	p := e.module.Port()
	good := uuid.NewV7().String()
	invalid := func(err error) {
		t.Helper()
		assert.Equal(t, codes.InvalidArgument, status.Code(err), err)
	}

	_, err := p.Recommend(ctx, &contract.RecommendRequest{})
	invalid(err)
	_, err = p.Recommend(
		ctx,
		&contract.RecommendRequest{Surface: contract.Surface_SURFACE_HOME, ViewerId: "x"},
	)
	invalid(err)
	_, err = p.Recommend(ctx, &contract.RecommendRequest{Surface: contract.Surface_SURFACE_RELATED})
	invalid(err)
	_, err = p.Recommend(
		ctx,
		&contract.RecommendRequest{Surface: contract.Surface_SURFACE_RELATED, SeedVideoId: "x"},
	)
	invalid(err)
	_, err = p.Recommend(
		ctx,
		&contract.RecommendRequest{Surface: contract.Surface_SURFACE_TRENDING, CategoryId: "x"},
	)
	invalid(err)
	_, err = p.Recommend(
		ctx,
		&contract.RecommendRequest{Surface: contract.Surface_SURFACE_HOME, Cursor: "%"},
	)
	invalid(err)
	_, err = p.RankSuggestions(ctx, &contract.RankSuggestionsRequest{ViewerId: "x"})
	invalid(err)
	_, err = p.SetSuppression(ctx, &contract.SetSuppressionRequest{})
	invalid(err)
	_, err = p.SetSuppression(ctx, &contract.SetSuppressionRequest{ViewerId: good})
	invalid(err)
	_, err = p.SetSuppression(ctx, &contract.SetSuppressionRequest{
		ViewerId: good, Target: &contract.SetSuppressionRequest_VideoId{VideoId: "x"},
	})
	invalid(err)
	_, err = p.ClearSuppression(ctx, &contract.ClearSuppressionRequest{ViewerId: "x"})
	invalid(err)
	_, err = p.ClearSuppression(ctx, &contract.ClearSuppressionRequest{ViewerId: good})
	invalid(err)

	resp, err := p.Recommend(ctx, &contract.RecommendRequest{
		Surface: contract.Surface_SURFACE_TRENDING, Region: "gb", CategoryId: music.String(),
	})
	require.NoError(t, err)
	assert.Empty(t, resp.GetItems(), "no snapshot yet")
	assert.True(t, resp.GetColdStart())
}

func TestPortSuppressionIsReadYourWrite(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	p := e.module.Port()
	viewer, channel := uuid.NewV7(), uuid.NewV7()
	video := e.publish(t, channel, time.Now().Add(-time.Minute))
	other := e.publish(t, uuid.NewV7(), time.Now().Add(-time.Minute))
	require.ElementsMatch(t, []string{video.String(), other.String()}, e.home(t, &viewer))

	set, err := p.SetSuppression(ctx, &contract.SetSuppressionRequest{
		ViewerId: viewer.String(),
		Target:   &contract.SetSuppressionRequest_VideoId{VideoId: video.String()},
	})
	require.NoError(t, err)
	assert.True(t, set.GetCreatedAt().IsValid())
	assert.Equal(t, []string{other.String()}, e.home(t, &viewer), "the very next page")
	assert.ElementsMatch(
		t,
		[]string{video.String(), other.String()},
		e.home(t, nil),
		"only for that viewer",
	)

	_, err = p.SetSuppression(ctx, &contract.SetSuppressionRequest{
		ViewerId: viewer.String(),
		Target:   &contract.SetSuppressionRequest_ChannelId{ChannelId: channel.String()},
	})
	require.NoError(t, err)
	_, err = p.ClearSuppression(ctx, &contract.ClearSuppressionRequest{
		ViewerId: viewer.String(),
		Target:   &contract.ClearSuppressionRequest_VideoId{VideoId: video.String()},
	})
	require.NoError(t, err)
	assert.Equal(
		t,
		[]string{other.String()},
		e.home(t, &viewer),
		"the channel suppression still holds",
	)
	_, err = p.ClearSuppression(ctx, &contract.ClearSuppressionRequest{
		ViewerId: viewer.String(),
		Target:   &contract.ClearSuppressionRequest_ChannelId{ChannelId: channel.String()},
	})
	require.NoError(t, err)
	assert.Len(t, e.home(t, &viewer), 2)
}

func TestPortSignalsAndSuggestions(t *testing.T) {
	e := newEnv(t, func(c *recommendations.Config) {
		c.Categories = []recommendations.Category{
			{ID: music.String(), Label: "Music", Keywords: []string{"song"}},
		}
		// The 50ms default is for typeahead; a loaded CI runner can take
		// longer to read signals from Postgres, and ranking then falls back
		// to the local order. That fallback has its own test with a fake.
		c.Suggest.Budget = time.Minute
	})
	ctx := context.Background()
	p := e.module.Port()
	viewer, cold := uuid.NewV7(), uuid.NewV7()
	video := e.publish(t, uuid.NewV7(), time.Now())
	deliver(t, e, consumerView, playbackcontract.SubjectViewRecorded, e.module.onView,
		&playbackcontract.PlaybackViewRecorded{VideoId: video.String(), ViewerId: viewer.String()})

	resp, err := p.GetViewerSignals(ctx, &contract.GetViewerSignalsRequest{
		ViewerIds: []string{viewer.String(), cold.String(), "not-a-uuid"},
	})
	require.NoError(t, err)
	require.Len(t, resp.GetSignals(), 2, "an unreadable id is absent")
	warm := resp.GetSignals()[viewer.String()]
	assert.False(t, warm.GetCold())
	require.Len(t, warm.GetCategories(), 1)
	assert.Equal(t, music.String(), warm.GetCategories()[0].GetId())
	assert.InDelta(t, 1, warm.GetCategories()[0].GetWeight(), 1e-6)
	assert.True(t, warm.GetUpdatedAt().IsValid())
	assert.True(t, resp.GetSignals()[cold.String()].GetCold())

	ranked, err := p.RankSuggestions(ctx, &contract.RankSuggestionsRequest{
		ViewerId: viewer.String(), Terms: []string{"cats", "song lyrics"},
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"song lyrics", "cats"}, ranked.GetTerms())
	anon, err := p.RankSuggestions(
		ctx,
		&contract.RankSuggestionsRequest{Terms: []string{"cats", "song"}},
	)
	require.NoError(t, err)
	assert.Equal(t, []string{"cats", "song"}, anon.GetTerms(), "anonymous keeps the local order")

	rel, err := p.Recommend(ctx, &contract.RecommendRequest{
		Surface: contract.Surface_SURFACE_RELATED, SeedVideoId: video.String(), Limit: 5,
	})
	require.NoError(t, err)
	assert.Empty(t, rel.GetItems(), "the seed is never related to itself")
}

func TestPortErrorsAreStatuses(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	require.NoError(t, e.db.Close())
	p := e.module.Port()
	viewer := uuid.NewV7().String()
	_, err := p.Recommend(ctx, &contract.RecommendRequest{Surface: contract.Surface_SURFACE_HOME})
	assert.Equal(t, codes.Internal, status.Code(err))
	_, err = p.GetViewerSignals(ctx, &contract.GetViewerSignalsRequest{ViewerIds: []string{viewer}})
	assert.Equal(t, codes.Internal, status.Code(err))
	_, err = p.SetSuppression(ctx, &contract.SetSuppressionRequest{
		ViewerId: viewer, Target: &contract.SetSuppressionRequest_ChannelId{ChannelId: viewer},
	})
	assert.Equal(t, codes.Internal, status.Code(err))
	_, err = p.ClearSuppression(ctx, &contract.ClearSuppressionRequest{
		ViewerId: viewer, Target: &contract.ClearSuppressionRequest_ChannelId{ChannelId: viewer},
	})
	assert.Equal(t, codes.Internal, status.Code(err))

	assert.Equal(t, codes.DeadlineExceeded, status.Code(statusOf(context.DeadlineExceeded)))
	assert.Equal(t, codes.Canceled, status.Code(statusOf(context.Canceled)))
	assert.Equal(t, codes.NotFound, status.Code(statusOf(errNotFound())))
}

func TestSubscribeRegisterAndRun(t *testing.T) {
	e := newEnv(t, func(c *recommendations.Config) {
		c.Jobs.PollInterval = 10 * time.Millisecond
	})
	assert.Equal(t, "recommendations", e.module.Name())
	assert.Equal(t, "recommendation", Migrations().Schema)
	require.NoError(t, e.module.Subscribe())

	e.module.deps.Auth = authn.New(nil, "")
	mux := http.NewServeMux()
	e.module.Register(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/recommendations/me/signals", nil))
	assert.NotEqual(t, http.StatusNotFound, rec.Code, "the route is mounted")

	// An event published on the bus reaches the projection.
	video, channel := uuid.NewV7(), uuid.NewV7()
	require.NoError(t, e.bus.Publish(context.Background(), videocontract.SubjectPublished,
		&videocontract.VideoPublished{
			VideoId: video.String(), ChannelId: channel.String(),
			Visibility: videocontract.Visibility_VISIBILITY_PUBLIC,
		}))
	require.Eventually(t, func() bool {
		return e.count(
			t,
			`select count(*) from recommendation.items where video_id = $1`,
			video.String(),
		) == 1
	}, 5*time.Second, 10*time.Millisecond)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- e.module.Run(ctx) }()
	require.Eventually(t, func() bool {
		return e.count(t, `select count(*) from recommendation.jobs where state = 'completed'`) == 3
	}, 10*time.Second, 20*time.Millisecond, "every rebuild runs at start")
	assert.Equal(t, 1, e.count(t, `select count(*) from recommendation.profiles where active`))
	cancel()
	require.NoError(t, <-done)
}
