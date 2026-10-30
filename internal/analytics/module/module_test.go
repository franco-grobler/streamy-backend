package module

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
	"uuid"

	"github.com/franco-grobler/go-api-gen/runtime/apierr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/franco-grobler/streamy-backend/internal/analytics"
	at "github.com/franco-grobler/streamy-backend/internal/analytics/analyticstest"
	"github.com/franco-grobler/streamy-backend/internal/analytics/api"
	"github.com/franco-grobler/streamy-backend/pkg/authn"
	"github.com/franco-grobler/streamy-backend/pkg/bus"
	analyticscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/analytics"
	playbackcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/playback"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/jwt"
	"github.com/franco-grobler/streamy-backend/pkg/migrate"
	"github.com/franco-grobler/streamy-backend/pkg/platform"
)

type noTokens struct{}

func (noTokens) VerifyToken(string) (*jwt.Claims, error) {
	return nil, errors.New("no tokens here")
}

type fixture struct {
	env    *at.Env
	bus    *bus.Memory
	module *Module
}

func newFixture(t *testing.T, config analytics.Config) *fixture {
	t.Helper()

	e := at.New(t)
	b := bus.NewMemory(bus.MemoryOptions{Workers: 4})
	t.Cleanup(func() { _ = b.Close(context.Background()) })

	m, err := New(config, platform.Deps{
		DB:     e.DB.DB,
		DSN:    e.DB.DSN,
		Bus:    b,
		Auth:   authn.New(noTokens{}, ""),
		Logger: slog.Default(),
	}, Ports{Users: e.Users, Video: e.Video})
	require.NoError(t, err)

	return &fixture{env: e, bus: b, module: m}
}

func TestNewRequiresDependencies(t *testing.T) {
	_, err := New(analytics.Config{}, platform.Deps{}, Ports{})
	assert.Error(t, err)

	f := newFixture(t, analytics.Config{})
	_, err = New(analytics.Config{}, f.module.deps, Ports{})
	assert.Error(t, err, "the ports are required")
}

func TestMigrationsAreIdempotent(t *testing.T) {
	f := newFixture(t, analytics.Config{})
	assert.Equal(t, "analytics", Migrations().Schema)
	assert.Equal(t, "analytics", f.module.Name())

	applied, err := migrate.Apply(t.Context(), f.env.DB.DB, Migrations())
	require.NoError(t, err)
	assert.Empty(t, applied, "the harness already applied them")
}

func TestRegisterMountsTheAPI(t *testing.T) {
	f := newFixture(t, analytics.Config{})
	mux := http.NewServeMux()
	f.module.Register(mux)
	server := httptest.NewServer(apierr.Middleware(api.DefaultErrorOptions())(mux))
	t.Cleanup(server.Close)

	res, err := http.Get(server.URL + "/analytics/channels/" + uuid.NewV7().String() + "/realtime")
	require.NoError(t, err)
	_ = res.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, res.StatusCode)
}

// End to end through the bus: the firehose, a view and a publication are
// ingested, the rollup worker in Run rolls them up, and the port reports
// the realtime views.
func TestSubscribeAndRun(t *testing.T) {
	config := at.TestConfig()
	config.Rollup.Interval = 50 * time.Millisecond
	f := newFixture(t, config)
	require.NoError(t, f.module.Subscribe())

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- f.module.Run(ctx) }()

	video, channel, session := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	now := time.Now().UTC()
	require.NoError(
		t,
		f.bus.Publish(ctx, videocontract.SubjectPublished, &videocontract.VideoPublished{
			VideoId: video.String(), ChannelId: channel.String(), DurationSeconds: 60,
		}),
	)
	beats := &playbackcontract.PlaybackHeartbeatRecorded{}
	for i := range 6 {
		beats.Heartbeats = append(beats.Heartbeats, &playbackcontract.Heartbeat{
			SessionId: session.String(), VideoId: video.String(), PositionSeconds: float64(i * 10),
			RecordedAt: timestamppb.New(now.Add(time.Duration(i) * 10 * time.Second)),
		})
	}
	require.NoError(t, f.bus.Publish(ctx, playbackcontract.SubjectHeartbeatRecorded, beats))
	require.NoError(t, f.bus.Publish(ctx, playbackcontract.SubjectViewRecorded,
		&playbackcontract.PlaybackViewRecorded{
			SessionId: session.String(), VideoId: video.String(), ChannelId: channel.String(),
			OccurredAt: timestamppb.New(now),
		}))
	require.NoError(t, f.bus.Publish(ctx, userscontract.SubjectProfileDeleted,
		&userscontract.UsersProfileDeleted{UserId: uuid.NewV7().String()}))
	require.NoError(t, f.bus.Publish(ctx, videocontract.SubjectDeleted,
		&videocontract.VideoDeleted{VideoId: uuid.NewV7().String()}))

	assert.Eventually(t, func() bool {
		return f.env.Count(t, `select coalesce(sum(views), 0) from analytics.video_daily
			where video_id = $1 and channel_id = $2`, video, channel) == 1 &&
			f.env.Count(
				t,
				`select count(*) from analytics.raw_events where kind = 'heartbeat'`,
			) == 6
	}, 15*time.Second, 50*time.Millisecond)
	assert.Equal(t, int64(3), f.env.Count(t, `select count(*) from analytics.processed_events`))

	p := f.module.Port()
	res, err := p.GetRealtimeViews(ctx, &analyticscontract.GetRealtimeViewsRequest{
		VideoIds: []string{video.String(), video.String(), uuid.NewV7().String(), "bad"},
	})
	require.NoError(t, err)
	assert.Len(t, res.GetViews(), 2, "duplicates collapse and a malformed id is left out")
	assert.Equal(t, int64(1), res.GetViews()[video.String()].GetViews())
	assert.Equal(t, int32(48), res.GetViews()[video.String()].GetWindowHours())
	assert.NotNil(t, res.GetViews()[video.String()].GetAsOf())

	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not stop")
	}
}

func TestPortReportsFailures(t *testing.T) {
	f := newFixture(t, analytics.Config{})
	f.env.Exec(t, `drop table analytics.realtime_views`)
	_, err := f.module.Port().GetRealtimeViews(t.Context(),
		&analyticscontract.GetRealtimeViewsRequest{VideoIds: []string{uuid.NewV7().String()}})
	assert.Equal(t, codes.Internal, status.Code(err))
}

// A sweep that fails is logged and retried on its next tick.
func TestEveryLogsFailures(t *testing.T) {
	f := newFixture(t, analytics.Config{})
	ctx, cancel := context.WithCancel(t.Context())
	calls := 0
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	f.module.every(ctx, "test", 10*time.Millisecond, func(context.Context) (int, error) {
		calls++
		if calls%2 == 0 {
			return 1, nil
		}
		return 0, errors.New("boom")
	})
	assert.GreaterOrEqual(t, calls, 2)
}

func TestSubscribeReportsBusErrors(t *testing.T) {
	f := newFixture(t, analytics.Config{})
	f.module.deps.Bus = failingBus{Memory: f.bus, after: 0}
	assert.Error(t, f.module.Subscribe())

	count := 0
	f.module.deps.Bus = &countingBus{
		Memory: f.bus, failAt: len(f.module.service.IngestHandlers()) + 1,
		n: &count,
	}
	assert.Error(t, f.module.Subscribe(), "a catalogue subscription failing")
}

type failingBus struct {
	*bus.Memory
	after int
}

func (failingBus) Subscribe(string, string, bus.Handler) error { return errors.New("no") }

type countingBus struct {
	*bus.Memory
	failAt int
	n      *int
}

func (c *countingBus) Subscribe(string, string, bus.Handler) error {
	*c.n++
	if *c.n == c.failAt {
		return errors.New("no")
	}
	return nil
}
