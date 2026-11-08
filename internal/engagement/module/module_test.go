package module

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/franco-grobler/go-api-gen/runtime/apierr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/franco-grobler/streamy-backend/internal/engagement"
	"github.com/franco-grobler/streamy-backend/internal/engagement/api"
	"github.com/franco-grobler/streamy-backend/internal/engagement/engagementtest"
	"github.com/franco-grobler/streamy-backend/internal/engagement/models"
	"github.com/franco-grobler/streamy-backend/pkg/authn"
	"github.com/franco-grobler/streamy-backend/pkg/bus"
	engagementcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/engagement"
	playbackcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/playback"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/pg/pgtest"
	"github.com/franco-grobler/streamy-backend/pkg/platform"
)

// reader collects the module's metrics. The instruments are created against
// the global provider at init, which delegates to whichever is set later.
var reader = sdkmetric.NewManualReader()

func TestMain(m *testing.M) {
	otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	os.Exit(m.Run())
}

// sum returns the total of an int64 counter or gauge's points whose
// attribute key has value.
func sum(t *testing.T, name, key, value string) int64 {
	t.Helper()

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))

	var total int64
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != name {
				continue
			}
			var points []metricdata.DataPoint[int64]
			switch data := m.Data.(type) {
			case metricdata.Sum[int64]:
				points = data.DataPoints
			case metricdata.Gauge[int64]:
				points = data.DataPoints
			}
			for _, p := range points {
				if v, ok := p.Attributes.Value(attributeKey(key)); ok && v.AsString() == value {
					total += p.Value
				}
			}
		}
	}

	return total
}

func attributeKey(k string) attribute.Key { return attribute.Key(k) }

// isPermanent reports whether err was marked with bus.Permanent, whose type
// pkg/bus does not export.
func isPermanent(err error) bool {
	for ; err != nil; err = errors.Unwrap(err) {
		if fmt.Sprintf("%T", err) == "bus.permanentError" {
			return true
		}
	}
	return false
}

type env struct {
	db     *pgtest.DB
	module *Module
	video  *engagementtest.Video
	bus    *bus.Memory
	server http.Handler
}

func newEnv(t *testing.T, config engagement.Config) *env {
	t.Helper()

	db := engagementtest.NewDB(t)
	memory := bus.NewMemory(
		bus.MemoryOptions{Backoff: func(int) time.Duration { return time.Millisecond }},
	)
	t.Cleanup(func() { _ = memory.Close(context.Background()) })

	video := engagementtest.NewVideo()
	m, err := New(config, platform.Deps{
		DB:   db.DB,
		DSN:  db.DSN,
		Bus:  memory,
		Auth: authn.New(engagementtest.Verifier{}, ""),
	}, Ports{Video: video, Users: engagementtest.NewUsers()})
	require.NoError(t, err)

	mux := http.NewServeMux()
	m.Register(mux)

	return &env{
		db: db, module: m, video: video, bus: memory,
		server: apierr.Middleware(api.DefaultErrorOptions())(mux),
	}
}

func message(t *testing.T, subject string, payload proto.Message) bus.Message {
	t.Helper()
	msg, err := bus.NewMessage(t.Context(), subject, payload)
	require.NoError(t, err)
	msg.Attempt = 1
	return msg
}

func (e *env) stats(t *testing.T, video uuid.UUID) *models.VideoStats {
	t.Helper()
	stats, err := e.module.store.GetStats(t.Context(), []uuid.UUID{video})
	require.NoError(t, err)
	return stats[video]
}

func (e *env) history(t *testing.T, viewer uuid.UUID) []models.HistoryEntry {
	t.Helper()
	page, err := e.module.store.ListHistory(t.Context(), viewer, "", 100)
	require.NoError(t, err)
	return page.Items
}

func TestNewRequiresItsDependencies(t *testing.T) {
	db := pgtest.New(t)
	auth := authn.New(engagementtest.Verifier{}, "")
	video, users := engagementtest.NewVideo(), engagementtest.NewUsers()
	ports := Ports{Video: video, Users: users}

	cases := map[string]struct {
		deps  platform.Deps
		ports Ports
	}{
		"database": {deps: platform.Deps{Auth: auth}, ports: ports},
		"authn":    {deps: platform.Deps{DB: db.DB}, ports: ports},
		"video":    {deps: platform.Deps{DB: db.DB, Auth: auth}, ports: Ports{Users: users}},
		"users":    {deps: platform.Deps{DB: db.DB, Auth: auth}, ports: Ports{Video: video}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := New(engagement.Config{}, tc.deps, tc.ports)
			require.ErrorContains(t, err, "required")
		})
	}

	m, err := New(engagement.Config{}, platform.Deps{DB: db.DB, Auth: auth}, ports)
	require.NoError(t, err)
	assert.Equal(t, "engagement", m.Name())
	assert.Equal(t, "engagement", Migrations().Schema)
	require.ErrorContains(t, m.Subscribe(), "bus is required")
}

// Events consumed off the bus, counters moved, and the events engagement
// publishes relayed back onto it, as the monolith runs them.
func TestEventsFlowThroughTheBus(t *testing.T) {
	var config engagement.Config
	config.Sweep.Interval = 10 * time.Millisecond
	config.Reconcile.Interval = 10 * time.Millisecond
	e := newEnv(t, config)
	require.NoError(t, e.module.Subscribe())

	var (
		mu       sync.Mutex
		received = map[string]int{}
	)
	require.NoError(t, e.bus.Subscribe(engagementcontract.SubjectSubscriptionCreated, "test",
		func(_ context.Context, msg bus.Message) error {
			mu.Lock()
			defer mu.Unlock()
			received[msg.Subject]++
			return nil
		}))

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- e.module.Run(ctx) }()

	viewer, channel := uuid.NewV7(), uuid.NewV7()
	video := e.video.Add(channel)
	require.NoError(t, e.bus.Publish(t.Context(), playbackcontract.SubjectViewRecorded,
		&playbackcontract.PlaybackViewRecorded{
			VideoId: video.String(), ChannelId: channel.String(), ViewerId: viewer.String(),
			OccurredAt: timestamppb.Now(),
		}))

	require.Eventually(t, func() bool { return e.stats(t, video).Views == 1 },
		5*time.Second, 10*time.Millisecond)
	require.Eventually(t, func() bool { return len(e.history(t, viewer)) == 1 },
		5*time.Second, 10*time.Millisecond)

	// A subscription made over HTTP is relayed onto the bus.
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPut,
		"/channels/"+channel.String()+"/subscription", nil)
	req.Header.Set("Authorization", "Bearer "+viewer.String())
	rec := httptest.NewRecorder()
	e.server.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return received[engagementcontract.SubjectSubscriptionCreated] == 1
	}, 5*time.Second, 10*time.Millisecond)

	require.NoError(t, e.bus.Publish(t.Context(), videocontract.SubjectDeleted,
		&videocontract.VideoDeleted{VideoId: video.String(), ChannelId: channel.String()}))
	require.Eventually(t, func() bool { return len(e.history(t, viewer)) == 0 },
		5*time.Second, 10*time.Millisecond)

	require.NoError(t, e.bus.Publish(t.Context(), userscontract.SubjectProfileDeleted,
		&userscontract.UsersProfileDeleted{UserId: viewer.String()}))
	require.Eventually(t, func() bool {
		n, err := e.module.store.SubscriberCount(t.Context(), channel)
		return err == nil && n == 0
	}, 5*time.Second, 10*time.Millisecond)

	cancel()
	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop")
	}
}

// A redelivered view.recorded must not count twice, and the redelivery shows
// on the duplicate_events metric.
func TestRedeliveredEventsAreAppliedOnce(t *testing.T) {
	e := newEnv(t, engagement.Config{})
	video := e.video.Add(uuid.NewV7())
	handler := e.module.onViewRecorded()

	before := sum(t, "streamy.engagement.duplicate_events", "consumer", consumerViewRecorded)
	msg := message(
		t,
		playbackcontract.SubjectViewRecorded,
		&playbackcontract.PlaybackViewRecorded{
			VideoId:    video.String(),
			OccurredAt: timestamppb.Now(),
		},
	)
	for range 3 {
		require.NoError(t, handler(t.Context(), msg))
	}
	assert.Equal(t, int64(1), e.stats(t, video).Views)
	assert.Equal(t, int64(2),
		sum(t, "streamy.engagement.duplicate_events", "consumer", consumerViewRecorded)-before)

	// A different event for the same view is a different view.
	require.NoError(t, handler(t.Context(), message(t, playbackcontract.SubjectViewRecorded,
		&playbackcontract.PlaybackViewRecorded{VideoId: video.String()})))
	assert.Equal(t, int64(2), e.stats(t, video).Views)
}

// Concurrent deliveries of distinct views, some of them duplicated, land on
// exactly one increment each.
func TestConcurrentViewsCountExactly(t *testing.T) {
	e := newEnv(t, engagement.Config{})
	channel := uuid.NewV7()
	video := e.video.Add(channel)
	handler := e.module.onViewRecorded()

	const views = 30
	msgs := make([]bus.Message, views)
	for i := range msgs {
		msgs[i] = message(
			t,
			playbackcontract.SubjectViewRecorded,
			&playbackcontract.PlaybackViewRecorded{
				VideoId:   video.String(),
				ChannelId: channel.String(),
				ViewerId:  uuid.NewV7().String(),
			},
		)
	}

	var wg sync.WaitGroup
	for _, msg := range msgs {
		for range 2 {
			wg.Go(func() {
				// A concurrent duplicate loses the race on the processed-events
				// key and is retried by the bus; here it is retried by hand.
				for err := handler(context.Background(), msg); err != nil; err = handler(
					context.Background(), msg) {
					time.Sleep(time.Millisecond)
				}
			})
		}
	}
	wg.Wait()

	assert.Equal(t, int64(views), e.stats(t, video).Views)
}

// Delivery is unordered: a view.recorded arriving after video.deleted, and an
// old view arriving after a newer one, must not undo what the later event
// established.
func TestStaleEventsDoNotOverrideNewerState(t *testing.T) {
	e := newEnv(t, engagement.Config{})
	viewer := uuid.NewV7()
	video := e.video.Add(uuid.NewV7())
	view := e.module.onViewRecorded()
	deleted := consume(e.module, consumerVideoDeleted, e.module.deleteVideoHandler())

	now := time.Now()
	require.NoError(t, view(t.Context(), message(t, playbackcontract.SubjectViewRecorded,
		&playbackcontract.PlaybackViewRecorded{
			VideoId: video.String(), ViewerId: viewer.String(), OccurredAt: timestamppb.New(now),
		})))
	require.NoError(t, view(t.Context(), message(t, playbackcontract.SubjectViewRecorded,
		&playbackcontract.PlaybackViewRecorded{
			VideoId: video.String(), ViewerId: viewer.String(),
			OccurredAt: timestamppb.New(now.Add(-time.Hour)),
		})))
	got := e.history(t, viewer)
	require.Len(t, got, 1)
	assert.WithinDuration(t, now, got[0].WatchedAt, time.Millisecond, "the older view does not win")

	require.NoError(t, deleted(t.Context(), message(t, videocontract.SubjectDeleted,
		&videocontract.VideoDeleted{VideoId: video.String()})))
	require.NoError(t, view(t.Context(), message(t, playbackcontract.SubjectViewRecorded,
		&playbackcontract.PlaybackViewRecorded{
			VideoId: video.String(), ViewerId: viewer.String(),
			OccurredAt: timestamppb.New(now.Add(-time.Minute)),
		})))
	assert.Zero(t, e.stats(t, video).Views, "the late view did not resurrect the counters")
	assert.Empty(t, e.history(t, viewer))
}

func TestViewHistoryAsksVideoWhetherTheVideoIsWatchable(t *testing.T) {
	e := newEnv(t, engagement.Config{})
	handler := e.module.onViewRecorded()
	viewer, owner := uuid.NewV7(), uuid.NewV7()
	private := e.video.AddWith(uuid.NewV7(), owner, videocontract.Visibility_VISIBILITY_PRIVATE)
	public := e.video.Add(uuid.NewV7())

	send := func(video, viewer uuid.UUID) {
		require.NoError(t, handler(t.Context(), message(
			t,
			playbackcontract.SubjectViewRecorded,
			&playbackcontract.PlaybackViewRecorded{
				VideoId:  video.String(),
				ViewerId: viewer.String(),
			},
		)))
	}

	send(private, viewer)
	assert.Equal(t, int64(1), e.stats(t, private).Views, "counted")
	assert.Empty(t, e.history(t, viewer), "but not recorded for a viewer who cannot watch it")

	send(private, owner)
	assert.Len(t, e.history(t, owner), 1)

	// An outage of video costs the history entry, not the count.
	e.video.SetErrs(nil, engagementtest.Unavailable)
	send(public, viewer)
	assert.Equal(t, int64(1), e.stats(t, public).Views)
	assert.Empty(t, e.history(t, viewer))
	e.video.SetErrs(nil, nil)

	// An anonymous view asks nothing.
	_, before := e.video.Calls()
	require.NoError(t, handler(t.Context(), message(t, playbackcontract.SubjectViewRecorded,
		&playbackcontract.PlaybackViewRecorded{VideoId: public.String(), ClientId: "c"})))
	_, after := e.video.Calls()
	assert.Equal(t, before, after)
	assert.Equal(t, int64(2), e.stats(t, public).Views)
}

func TestMalformedEventsAreDeadLetteredNotRetried(t *testing.T) {
	e := newEnv(t, engagement.Config{})
	view := e.module.onViewRecorded()
	deleted := consume(e.module, consumerVideoDeleted, e.module.deleteVideoHandler())
	profile := consume(e.module, consumerProfileDeleted, e.module.deleteProfileHandler())

	bad := uuid.NewV7().String()
	for name, tc := range map[string]struct {
		h   bus.Handler
		msg bus.Message
	}{
		"undecodable": {view, bus.Message{ID: uuid.NewV7(), Data: []byte{0xff, 0xff}}},
		"video id": {view, message(t, playbackcontract.SubjectViewRecorded,
			&playbackcontract.PlaybackViewRecorded{VideoId: "x"})},
		"channel id": {view, message(t, playbackcontract.SubjectViewRecorded,
			&playbackcontract.PlaybackViewRecorded{VideoId: bad, ChannelId: "x"})},
		"viewer id": {view, message(t, playbackcontract.SubjectViewRecorded,
			&playbackcontract.PlaybackViewRecorded{VideoId: bad, ViewerId: "x"})},
		"deleted video id": {deleted, message(t, videocontract.SubjectDeleted,
			&videocontract.VideoDeleted{VideoId: "x"})},
		"profile user id": {profile, message(t, userscontract.SubjectProfileDeleted,
			&userscontract.UsersProfileDeleted{UserId: "x"})},
		"profile channel id": {profile, message(t, userscontract.SubjectProfileDeleted,
			&userscontract.UsersProfileDeleted{UserId: bad, ChannelIds: []string{"x"}})},
	} {
		t.Run(name, func(t *testing.T) {
			err := tc.h(t.Context(), tc.msg)
			require.Error(t, err)
			assert.True(t, isPermanent(err), "a payload that will never parse is not retried")
		})
	}
}

func TestReconcileReportsDriftAsAMetric(t *testing.T) {
	e := newEnv(t, engagement.Config{})
	_, err := e.module.store.SetRating(t.Context(), uuid.NewV7(), uuid.NewV7(), models.RatingLike)
	require.NoError(t, err)

	e.module.reconcile(t.Context())
	assert.Zero(t, sum(t, "streamy.engagement.counter.drift", "counter", "likes"))

	e.db.MustExec(t, `update engagement.video_counters set likes = likes + 3`)
	e.module.reconcile(t.Context())
	assert.Equal(t, int64(3), sum(t, "streamy.engagement.counter.drift", "counter", "likes"))

	e.module.sweep(t.Context())

	require.NoError(t, e.db.Close())
	e.module.reconcile(t.Context()) // logs rather than panics
	e.module.sweep(t.Context())
}

func TestEveryStopsWithItsContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	var n int
	go func() {
		time.Sleep(30 * time.Millisecond)
		cancel()
	}()
	every(ctx, 5*time.Millisecond, time.Hour, func(context.Context) { n++ })
	assert.Positive(t, n)

	done, stop := context.WithCancel(t.Context())
	stop()
	every(done, 0, time.Hour, func(context.Context) { t.Fatal("ran after cancel") })
}

func TestPort(t *testing.T) {
	e := newEnv(t, engagement.Config{})
	ctx := t.Context()
	store := e.module.store
	viewer, video, other, channel := uuid.NewV7(), uuid.NewV7(), uuid.NewV7(), uuid.NewV7()

	_, err := store.SetRating(ctx, viewer, video, models.RatingLike)
	require.NoError(t, err)
	_, err = store.Subscribe(ctx, viewer, channel)
	require.NoError(t, err)

	port := e.module.Port()

	stats, err := port.GetVideoStats(ctx, &engagementcontract.GetVideoStatsRequest{
		VideoIds: []string{video.String(), video.String(), other.String()},
	})
	require.NoError(t, err)
	require.Len(
		t,
		stats.GetStats(),
		2,
		"duplicates collapse; untouched videos are zero, not absent",
	)
	assert.Equal(t, int64(1), stats.GetStats()[video.String()].GetLikes())
	assert.Zero(t, stats.GetStats()[other.String()].GetLikes())

	state, err := port.GetViewerState(ctx, &engagementcontract.GetViewerStateRequest{
		ViewerId:   viewer.String(),
		VideoIds:   []string{video.String(), other.String()},
		ChannelIds: []string{channel.String(), other.String()},
	})
	require.NoError(t, err)
	assert.Equal(t, map[string]engagementcontract.Rating{
		video.String(): engagementcontract.Rating_RATING_LIKE,
	}, state.GetRatings())
	assert.Equal(
		t,
		map[string]bool{channel.String(): true, other.String(): false},
		state.GetSubscribed(),
	)

	for name, call := range map[string]func() error{
		"stats ids": func() error {
			_, err := port.GetVideoStats(ctx, &engagementcontract.GetVideoStatsRequest{VideoIds: []string{"x"}})
			return err
		},
		"anonymous viewer": func() error {
			_, err := port.GetViewerState(ctx, &engagementcontract.GetViewerStateRequest{})
			return err
		},
		"state video ids": func() error {
			_, err := port.GetViewerState(ctx, &engagementcontract.GetViewerStateRequest{
				ViewerId: viewer.String(), VideoIds: []string{"x"},
			})
			return err
		},
		"state channel ids": func() error {
			_, err := port.GetViewerState(ctx, &engagementcontract.GetViewerStateRequest{
				ViewerId: viewer.String(), ChannelIds: []string{"x"},
			})
			return err
		},
		"subscriber channel": func() error {
			_, err := port.GetSubscriberIDs(ctx, &engagementcontract.GetSubscriberIDsRequest{ChannelId: "x"})
			return err
		},
		"negative limit": func() error {
			_, err := port.GetSubscriberIDs(ctx, &engagementcontract.GetSubscriberIDsRequest{
				ChannelId: channel.String(), Limit: -1,
			})
			return err
		},
		"cursor": func() error {
			_, err := port.GetSubscriberIDs(ctx, &engagementcontract.GetSubscriberIDsRequest{
				ChannelId: channel.String(), Cursor: "!!",
			})
			return err
		},
	} {
		assert.Equal(t, codes.InvalidArgument, status.Code(call()), name)
	}
}

// notifications walks a large channel in pages, persisting each cursor; the
// walk must see every subscriber once, whatever the page size it asks for.
func TestPortSubscriberWalk(t *testing.T) {
	var config engagement.Config
	config.Subscribers.DefaultPage = 4
	config.Subscribers.MaxPage = 5
	e := newEnv(t, config)
	ctx := t.Context()
	channel := uuid.NewV7()

	want := map[string]bool{}
	for range 12 {
		id := uuid.NewV7()
		want[id.String()] = true
		_, err := e.module.store.Subscribe(ctx, id, channel)
		require.NoError(t, err)
	}

	port := e.module.Port()
	walk := func(limit int32) (map[string]bool, []int) {
		got, sizes, cursor := map[string]bool{}, []int{}, ""
		for {
			page, err := port.GetSubscriberIDs(ctx, &engagementcontract.GetSubscriberIDsRequest{
				ChannelId: channel.String(), Cursor: cursor, Limit: limit,
			})
			require.NoError(t, err)
			sizes = append(sizes, len(page.GetSubscriberIds()))
			for _, id := range page.GetSubscriberIds() {
				require.False(t, got[id])
				got[id] = true
			}
			if page.GetNextCursor() == "" {
				return got, sizes
			}
			cursor = page.GetNextCursor()
		}
	}

	got, sizes := walk(0)
	assert.Equal(t, want, got)
	assert.Equal(t, []int{4, 4, 4}, sizes, "zero is the configured default")

	got, sizes = walk(1000)
	assert.Equal(t, want, got)
	assert.Equal(t, []int{5, 5, 2}, sizes, "the provider caps the page")

	// Defaults when unconfigured.
	p := NewPort(e.module.store, e.module.store, PortOptions{})
	page, err := p.GetSubscriberIDs(
		ctx,
		&engagementcontract.GetSubscriberIDsRequest{ChannelId: channel.String()},
	)
	require.NoError(t, err)
	assert.Len(t, page.GetSubscriberIds(), 12)
	assert.Empty(t, page.GetNextCursor())
}

func TestPortFailuresAreInternal(t *testing.T) {
	e := newEnv(t, engagement.Config{})
	ctx := t.Context()
	port := e.module.Port()
	id := uuid.NewV7().String()
	require.NoError(t, e.db.Close())

	_, err := port.GetVideoStats(
		ctx,
		&engagementcontract.GetVideoStatsRequest{VideoIds: []string{id}},
	)
	assert.Equal(t, codes.Internal, status.Code(err))
	_, err = port.GetViewerState(ctx, &engagementcontract.GetViewerStateRequest{
		ViewerId: id, VideoIds: []string{id},
	})
	assert.Equal(t, codes.Internal, status.Code(err))
	_, err = port.GetViewerState(ctx, &engagementcontract.GetViewerStateRequest{
		ViewerId: id, ChannelIds: []string{id},
	})
	assert.Equal(t, codes.Internal, status.Code(err))
	_, err = port.GetSubscriberIDs(ctx, &engagementcontract.GetSubscriberIDsRequest{ChannelId: id})
	assert.Equal(t, codes.Internal, status.Code(err))
}
