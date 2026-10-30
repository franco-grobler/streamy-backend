// Package module presents video to the binary that runs it: the monolith,
// alongside every other module, or cmd/video on its own.
package module

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/franco-grobler/streamy-backend/internal/video"
	"github.com/franco-grobler/streamy-backend/internal/video/api"
	"github.com/franco-grobler/streamy-backend/internal/video/services"
	videomigrations "github.com/franco-grobler/streamy-backend/migrations/video"
	"github.com/franco-grobler/streamy-backend/pkg/bus"
	transcodecontract "github.com/franco-grobler/streamy-backend/pkg/contracts/transcode"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/migrate"
	"github.com/franco-grobler/streamy-backend/pkg/outbox"
	"github.com/franco-grobler/streamy-backend/pkg/platform"
)

// group is the consumer group every video subscription joins, so replicas
// of the video service share each event rather than each handling it.
const group = "video"

// Ports are the contract ports video consumes: users, to attribute an
// upload to the caller's channel, and transcode, to serve
// /videos/{id}/transcode. It consumes no others.
type Ports struct {
	Users     userscontract.Port
	Transcode transcodecontract.Port
}

// Module is the video module.
type Module struct {
	config  video.Config
	deps    platform.Deps
	logger  *slog.Logger
	service *services.Service
	handler api.Handler
}

var _ platform.Module = (*Module)(nil)

// New builds the module.
func New(config video.Config, deps platform.Deps, ports Ports) (*Module, error) {
	// First, so every instrument below is taken from the module's own
	// providers.
	video.InitTelemetry(deps.Telemetry)

	if deps.DB == nil || deps.Bus == nil || deps.Blob == nil || deps.Auth == nil {
		return nil, errors.New("video: the database, bus, store and authenticator are required")
	}

	logger := deps.Logger
	if logger == nil {
		logger = video.Logger
	}

	config = config.WithDefaults()
	svc, err := services.New(deps.DB, deps.Blob,
		services.Ports{Users: ports.Users, Transcode: ports.Transcode}, config,
		services.WithLogger(logger))
	if err != nil {
		return nil, err
	}

	return &Module{
		config:  config,
		deps:    deps,
		logger:  logger,
		service: svc,
		handler: api.NewService(svc, deps.Blob.PublicURL),
	}, nil
}

// Name implements platform.Module.
func (m *Module) Name() string { return "video" }

// Migrations are video's schema migrations.
func Migrations() migrate.Module {
	return migrate.Module{Schema: services.Schema, FS: videomigrations.FS()}
}

// Register implements platform.Module.
func (m *Module) Register(mux *http.ServeMux) {
	api.Register(mux, m.handler, m.deps.Auth)
}

// Subscribe implements platform.Module: the transcode job lifecycle drives
// the video's state, and a deleted profile takes its videos with it.
func (m *Module) Subscribe() error {
	ob, db, s := m.service.Outbox(), m.deps.DB, m.service

	subs := []struct {
		subject string
		handler bus.Handler
	}{
		{
			transcodecontract.SubjectJobStarted,
			outbox.On(ob, db, "video.transcode-started", s.OnJobStarted),
		},
		{
			transcodecontract.SubjectJobProgressed,
			outbox.On(ob, db, "video.transcode-progressed", s.OnJobProgressed),
		},
		{
			transcodecontract.SubjectJobCompleted,
			outbox.On(ob, db, "video.transcode-completed", s.OnJobCompleted),
		},
		{
			transcodecontract.SubjectJobFailed,
			outbox.On(ob, db, "video.transcode-failed", s.OnJobFailed),
		},
		{
			userscontract.SubjectProfileDeleted,
			outbox.On(ob, db, "video.profile-deleted", s.OnProfileDeleted),
		},
	}

	for _, sub := range subs {
		if err := m.deps.Bus.Subscribe(sub.subject, group, sub.handler); err != nil {
			return err
		}
	}

	return nil
}

// Run implements platform.Module: the outbox relay, and the three sweeps
// every instance runs — scheduled publication, abandoned uploads, and
// queued object deletions. Each claims rows with SKIP LOCKED, so replicas
// share the work.
func (m *Module) Run(ctx context.Context) error {
	g, ctx := errgroup.WithContext(ctx)

	g.Go(func() error {
		return m.service.Outbox().Relay(m.deps.DB, m.deps.Bus, outbox.RelayOptions{
			DSN:           m.deps.DSN,
			Logger:        m.logger,
			MeterProvider: m.deps.Telemetry.Meter,
		}).Run(ctx)
	})

	sweeps := []struct {
		name     string
		interval time.Duration
		run      func(context.Context) (int, error)
	}{
		{"scheduled-publication", m.config.Sweeps.Publish, m.service.SweepScheduled},
		{"abandoned-uploads", m.config.Sweeps.Abandoned, m.service.SweepAbandoned},
		{"object-deletions", m.config.Sweeps.Deletions, m.service.SweepDeletions},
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
			m.logger.InfoContext(ctx, "sweep acted", "sweep", name, "rows", n)
		}

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Port is the local adapter other modules call video through.
func (m *Module) Port() videocontract.Port {
	return port{service: m.service, publicURL: m.deps.Blob.PublicURL}
}
