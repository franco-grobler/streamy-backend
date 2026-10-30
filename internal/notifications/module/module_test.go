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

	"github.com/franco-grobler/streamy-backend/internal/notifications"
	"github.com/franco-grobler/streamy-backend/internal/notifications/api"
	"github.com/franco-grobler/streamy-backend/internal/notifications/models"
	nt "github.com/franco-grobler/streamy-backend/internal/notifications/notificationstest"
	"github.com/franco-grobler/streamy-backend/pkg/authn"
	"github.com/franco-grobler/streamy-backend/pkg/bus"
	engagementcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/engagement"
	notificationscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/notifications"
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
	env    *nt.Env
	bus    *bus.Memory
	module *Module
}

func newFixture(t *testing.T, config notifications.Config) *fixture {
	t.Helper()

	e := nt.New(t)
	b := bus.NewMemory(bus.MemoryOptions{Workers: 2})
	t.Cleanup(func() { _ = b.Close(context.Background()) })

	m, err := New(config, platform.Deps{
		DB:     e.DB.DB,
		DSN:    e.DB.DSN,
		Bus:    b,
		Auth:   authn.New(noTokens{}, ""),
		Logger: slog.Default(),
	}, Ports{Users: e.Users, Video: e.Video, Engagement: e.Engagement})
	require.NoError(t, err)

	return &fixture{env: e, bus: b, module: m}
}

func TestNewRequiresDependencies(t *testing.T) {
	_, err := New(notifications.Config{}, platform.Deps{}, Ports{})
	assert.Error(t, err)
}

func TestNewRequiresPorts(t *testing.T) {
	f := newFixture(t, notifications.Config{})
	_, err := New(notifications.Config{}, f.module.deps, Ports{})
	assert.Error(t, err)
}

func TestMigrationsAreIdempotent(t *testing.T) {
	f := newFixture(t, notifications.Config{})
	assert.Equal(t, "notification", Migrations().Schema)

	applied, err := migrate.Apply(t.Context(), f.env.DB.DB, Migrations())
	require.NoError(t, err)
	assert.Empty(t, applied, "the harness already applied them")
	assert.Equal(t, "notifications", f.module.Name())

	assert.Equal(t, 8, f.env.Count(t, `select count(*) from pg_inherits
		where inhparent = 'notification.notifications'::regclass`), "the inbox is partitioned")
}

func TestRegisterMountsTheAPI(t *testing.T) {
	f := newFixture(t, notifications.Config{})
	mux := http.NewServeMux()
	f.module.Register(mux)
	server := httptest.NewServer(apierr.Middleware(api.DefaultErrorOptions())(mux))
	t.Cleanup(server.Close)

	req, err := http.NewRequest(http.MethodGet, server.URL+"/notifications/unread-count", nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer forged")
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	_ = res.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, res.StatusCode, "tokens go through deps.Auth")
}

func TestPortGetUnreadCount(t *testing.T) {
	f := newFixture(t, notifications.Config{})
	ctx := t.Context()
	creator := uuid.NewV7()
	channel := f.env.Users.Channel(creator, "c")
	msg := f.env.Message(t, engagementcontract.SubjectSubscriptionCreated,
		&engagementcontract.EngagementSubscriptionCreated{
			ChannelId: channel.String(), SubscriberId: uuid.NewV7().String(),
		})
	require.NoError(t, nt.Deliver(f.env, "x", msg, f.env.Service.OnSubscriptionCreated))

	p := f.module.Port()
	res, err := p.GetUnreadCount(ctx, &notificationscontract.GetUnreadCountRequest{
		UserId: creator.String(),
	})
	require.NoError(t, err)
	assert.Equal(t, int64(1), res.GetCount())

	res, err = p.GetUnreadCount(ctx, &notificationscontract.GetUnreadCountRequest{
		UserId: uuid.NewV7().String(),
	})
	require.NoError(t, err)
	assert.Equal(t, int64(0), res.GetCount())

	_, err = p.GetUnreadCount(ctx, &notificationscontract.GetUnreadCountRequest{UserId: "x"})
	assert.Equal(t, codes.InvalidArgument, status.Code(err))

	f.env.Exec(t, `drop table notification.unread_counts`)
	_, err = p.GetUnreadCount(ctx, &notificationscontract.GetUnreadCountRequest{
		UserId: creator.String(),
	})
	assert.Equal(t, codes.Internal, status.Code(err))
}

// End to end through the bus: a publication on the bus becomes a fan-out
// job, Run's workers write the inbox and push, and the relay forwards one
// notification.sent per page.
func TestSubscribeAndRunFanOutAPublication(t *testing.T) {
	var config notifications.Config
	config.Fanout.PageSize = 50
	config.Fanout.Poll = 50 * time.Millisecond
	config.Delivery.Poll = 50 * time.Millisecond
	f := newFixture(t, config)
	require.NoError(t, f.module.Subscribe())

	sent := make(chan int32, 16)
	require.NoError(t, f.bus.Subscribe(notificationscontract.SubjectNotificationSent, "probe",
		bus.On(func(_ context.Context, _ bus.Message,
			p *notificationscontract.NotificationsNotificationSent,
		) error {
			sent <- p.GetRecipientCount()
			return nil
		})))

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- f.module.Run(ctx) }()

	channel := f.env.Users.Channel(uuid.NewV7(), "Channel")
	subscribers := f.env.Engagement.Subscribe(channel, 120)
	_, err := f.env.Service.RegisterDevice(ctx, subscribers[0],
		models.NewDevice{Platform: models.PlatformWeb, Token: "w"})
	require.NoError(t, err)

	require.NoError(t, f.bus.Publish(ctx, videocontract.SubjectPublished,
		&videocontract.VideoPublished{
			VideoId: uuid.NewV7().String(), ChannelId: channel.String(),
			Visibility: videocontract.Visibility_VISIBILITY_PUBLIC,
		}))

	var total int32
	for range 3 {
		select {
		case n := <-sent:
			total += n
		case <-time.After(15 * time.Second):
			t.Fatal("notification.sent was not relayed")
		}
	}
	assert.Equal(t, int32(120), total)
	assert.Eventually(t, func() bool {
		return f.env.Count(t, `select count(*) from notification.delivery_attempts
			where state = 'sent'`) == 1
	}, 10*time.Second, 50*time.Millisecond, "the default pusher delivers")

	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not stop")
	}
}

// A sweep that fails is logged and retried on its next tick.
func TestEveryLogsFailures(t *testing.T) {
	f := newFixture(t, notifications.Config{})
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
	f := newFixture(t, notifications.Config{})
	f.module.deps.Bus = failingBus{f.bus}
	assert.Error(t, f.module.Subscribe())
}

type failingBus struct{ *bus.Memory }

func (failingBus) Subscribe(string, string, bus.Handler) error { return errors.New("no") }
