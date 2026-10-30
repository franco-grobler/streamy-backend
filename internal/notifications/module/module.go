// Package module presents notifications to the binary that runs it: the
// monolith, alongside every other module, or cmd/notifications on its own.
package module

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/franco-grobler/streamy-backend/internal/notifications"
	"github.com/franco-grobler/streamy-backend/internal/notifications/api"
	"github.com/franco-grobler/streamy-backend/internal/notifications/services"
	notificationsmigrations "github.com/franco-grobler/streamy-backend/migrations/notifications"
	"github.com/franco-grobler/streamy-backend/pkg/bus"
	commentscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/comments"
	engagementcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/engagement"
	notificationscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/notifications"
	recommendationscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/recommendations"
	transcodecontract "github.com/franco-grobler/streamy-backend/pkg/contracts/transcode"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/migrate"
	"github.com/franco-grobler/streamy-backend/pkg/outbox"
	"github.com/franco-grobler/streamy-backend/pkg/platform"
)

// group is the consumer group every notifications subscription joins, so
// replicas share each event rather than each handling it.
const group = "notifications"

// Ports are the contract ports notifications consumes: users to find who
// owns a channel and to label the inbox, video to find a failed encode's
// channel and to label the inbox, engagement to walk a channel's
// subscribers, and recommendations to filter by the personalised level.
// Recommendations may be nil, in which case personalised behaves as all.
type Ports struct {
	Users           userscontract.Port
	Video           videocontract.Port
	Engagement      engagementcontract.Port
	Recommendations recommendationscontract.Port
}

// Module is the notifications module.
type Module struct {
	config  notifications.Config
	deps    platform.Deps
	logger  *slog.Logger
	service *services.Service
	handler api.Handler
}

var _ platform.Module = (*Module)(nil)

// Option adjusts the module.
type Option = services.Option

// New builds the module. Options reach the service, for a binary that
// supplies a real push transport with services.WithPusher.
func New(
	config notifications.Config,
	deps platform.Deps,
	ports Ports,
	opts ...Option,
) (*Module, error) {
	// First, so every instrument below is taken from the module's own
	// providers.
	notifications.InitTelemetry(deps.Telemetry)

	if deps.DB == nil || deps.Bus == nil || deps.Auth == nil {
		return nil, errors.New(
			"notifications: the database, bus and authenticator are required",
		)
	}

	logger := deps.Logger
	if logger == nil {
		logger = notifications.Logger
	}

	config = config.WithDefaults()
	svc, err := services.New(deps.DB, services.Ports{
		Users:           ports.Users,
		Video:           ports.Video,
		Engagement:      ports.Engagement,
		Recommendations: ports.Recommendations,
	}, config, append([]Option{services.WithLogger(logger)}, opts...)...)
	if err != nil {
		return nil, err
	}

	return &Module{
		config:  config,
		deps:    deps,
		logger:  logger,
		service: svc,
		handler: api.NewService(svc),
	}, nil
}

// Name implements platform.Module.
func (m *Module) Name() string { return "notifications" }

// Migrations are the notifications module's schema migrations.
func Migrations() migrate.Module {
	return migrate.Module{Schema: services.Schema, FS: notificationsmigrations.FS()}
}

// Register implements platform.Module.
func (m *Module) Register(mux *http.ServeMux) {
	api.Register(mux, m.handler, m.deps.Auth)
}

// Subscribe implements platform.Module. Every reaction runs through the
// outbox's processed-events table, so a redelivery is a no-op.
func (m *Module) Subscribe() error {
	ob, db, s := m.service.Outbox(), m.deps.DB, m.service

	subs := []struct {
		subject string
		handler bus.Handler
	}{
		{
			videocontract.SubjectPublished,
			outbox.On(ob, db, "notifications.video-published", s.OnVideoPublished),
		},
		{
			videocontract.SubjectDeleted,
			outbox.On(ob, db, "notifications.video-deleted", s.OnVideoDeleted),
		},
		{
			commentscontract.SubjectCommentCreated,
			outbox.On(ob, db, "notifications.comment-created", s.OnCommentCreated),
		},
		{
			commentscontract.SubjectCommentFlagged,
			outbox.On(ob, db, "notifications.comment-flagged", s.OnCommentFlagged),
		},
		{
			transcodecontract.SubjectJobFailed,
			outbox.On(ob, db, "notifications.transcode-failed", s.OnJobFailed),
		},
		{
			engagementcontract.SubjectSubscriptionCreated,
			outbox.On(ob, db, "notifications.subscription-created", s.OnSubscriptionCreated),
		},
		{
			engagementcontract.SubjectSubscriptionDeleted,
			outbox.On(ob, db, "notifications.subscription-deleted", s.OnSubscriptionDeleted),
		},
		{
			userscontract.SubjectProfileDeleted,
			outbox.On(ob, db, "notifications.profile-deleted", s.OnProfileDeleted),
		},
	}

	for _, sub := range subs {
		if err := m.deps.Bus.Subscribe(sub.subject, group, sub.handler); err != nil {
			return err
		}
	}

	return nil
}

// Run implements platform.Module: the outbox relay, the fan-out workers,
// the push queue and the inbox's retention sweep. Jobs, pushes and expired
// rows are all claimed with SKIP LOCKED, so replicas share the work.
func (m *Module) Run(ctx context.Context) error {
	g, ctx := errgroup.WithContext(ctx)

	g.Go(func() error {
		return m.service.Outbox().Relay(m.deps.DB, m.deps.Bus, outbox.RelayOptions{
			DSN:           m.deps.DSN,
			Logger:        m.logger,
			MeterProvider: m.deps.Telemetry.Meter,
		}).Run(ctx)
	})

	for range m.config.Fanout.Workers {
		g.Go(func() error {
			m.service.RunFanout(ctx)
			return nil
		})
	}

	sweeps := []struct {
		name     string
		interval time.Duration
		run      func(context.Context) (int, error)
	}{
		{"push-delivery", m.config.Delivery.Poll, m.service.DeliverPushes},
		{"inbox-retention", m.config.Inbox.Prune, m.service.Prune},
	}
	for _, sweep := range sweeps {
		g.Go(func() error {
			m.every(ctx, sweep.name, sweep.interval, sweep.run)
			return nil
		})
	}

	return g.Wait()
}

// every runs a sweep on an interval until ctx ends. A failed sweep is
// logged and retried on the next tick.
func (m *Module) every(
	ctx context.Context,
	name string,
	interval time.Duration,
	run func(context.Context) (int, error),
) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		n, err := run(ctx)
		switch {
		case err != nil && ctx.Err() == nil:
			m.logger.ErrorContext(ctx, "sweep failed", "sweep", name, "error", err)
		case n > 0:
			m.logger.DebugContext(ctx, "sweep acted", "sweep", name, "rows", n)
		}

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Port is the local adapter other modules call notifications through.
func (m *Module) Port() notificationscontract.Port {
	return port{service: m.service}
}
