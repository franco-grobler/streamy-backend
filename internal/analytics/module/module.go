// Package module presents analytics to the binary that runs it: the
// monolith, alongside every other module, or cmd/analytics on its own.
package module

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/franco-grobler/streamy-backend/internal/analytics"
	"github.com/franco-grobler/streamy-backend/internal/analytics/api"
	"github.com/franco-grobler/streamy-backend/internal/analytics/services"
	analyticsmigrations "github.com/franco-grobler/streamy-backend/migrations/analytics"
	"github.com/franco-grobler/streamy-backend/pkg/bus"
	analyticscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/analytics"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/migrate"
	"github.com/franco-grobler/streamy-backend/pkg/outbox"
	"github.com/franco-grobler/streamy-backend/pkg/platform"
)

// group is the consumer group every analytics subscription joins, so
// replicas share each event rather than each handling it.
const group = "analytics"

// Ports are the contract ports analytics consumes, on the reporting path
// only: users to authorise a creator, video to authorise and label.
type Ports struct {
	Users userscontract.Port
	Video videocontract.Port
}

// Module is the analytics module.
type Module struct {
	config  analytics.Config
	deps    platform.Deps
	logger  *slog.Logger
	service *services.Service
	handler api.Handler
}

var _ platform.Module = (*Module)(nil)

// New builds the module.
func New(config analytics.Config, deps platform.Deps, ports Ports) (*Module, error) {
	// First, so every instrument below is taken from the module's own
	// providers.
	analytics.InitTelemetry(deps.Telemetry)

	if deps.DB == nil || deps.Bus == nil || deps.Auth == nil {
		return nil, errors.New("analytics: the database, bus and authenticator are required")
	}

	logger := deps.Logger
	if logger == nil {
		logger = analytics.Logger
	}

	config = config.WithDefaults()
	svc, err := services.New(deps.DB, services.Ports{Users: ports.Users, Video: ports.Video},
		config, services.WithLogger(logger))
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
func (m *Module) Name() string { return "analytics" }

// Migrations are the analytics module's schema migrations.
func Migrations() migrate.Module {
	return migrate.Module{Schema: services.Schema, FS: analyticsmigrations.FS()}
}

// Register implements platform.Module.
func (m *Module) Register(mux *http.ServeMux) {
	api.Register(mux, m.handler, m.deps.Auth)
}

// Subscribe implements platform.Module. The ingest subjects feed the
// buffer and acknowledge once persisted; the catalogue and erasure
// subjects run through the outbox's processed-events table.
func (m *Module) Subscribe() error {
	for subject, handler := range m.service.IngestHandlers() {
		if err := m.deps.Bus.Subscribe(subject, group, handler); err != nil {
			return err
		}
	}

	ob, db, s := m.service.Outbox(), m.deps.DB, m.service
	catalogue := []struct {
		subject string
		handler bus.Handler
	}{
		{
			videocontract.SubjectPublished,
			outbox.On(ob, db, "analytics.video-published", s.OnVideoPublished),
		},
		{
			videocontract.SubjectDeleted,
			outbox.On(ob, db, "analytics.video-deleted", s.OnVideoDeleted),
		},
		{
			userscontract.SubjectProfileDeleted,
			outbox.On(ob, db, "analytics.profile-deleted", s.OnProfileDeleted),
		},
	}
	for _, sub := range catalogue {
		if err := m.deps.Bus.Subscribe(sub.subject, group, sub.handler); err != nil {
			return err
		}
	}

	return nil
}

// Run implements platform.Module: the outbox relay, the ingest buffer, the
// rollup worker and the maintenance of partitions and windows. Rollup
// windows are claimed with SKIP LOCKED, so replicas share the work.
func (m *Module) Run(ctx context.Context) error {
	g, ctx := errgroup.WithContext(ctx)

	g.Go(func() error {
		return m.service.Outbox().Relay(m.deps.DB, m.deps.Bus, outbox.RelayOptions{
			DSN:           m.deps.DSN,
			Logger:        m.logger,
			MeterProvider: m.deps.Telemetry.Meter,
		}).Run(ctx)
	})
	g.Go(func() error {
		m.service.RunIngest(ctx)
		return nil
	})

	sweeps := []struct {
		name     string
		interval time.Duration
		run      func(context.Context) (int, error)
	}{
		{"rollup", m.config.Rollup.Interval, m.service.Rollup},
		{"maintenance", m.config.Raw.Maintenance, m.service.Maintain},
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

// Port is the local adapter video calls analytics through.
func (m *Module) Port() analyticscontract.Port {
	return port{service: m.service, now: func() time.Time { return time.Now().UTC() }}
}
