// Package module presents playlists to the binary that runs it: the monolith,
// alongside every other module, or cmd/playlists on its own.
package module

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/franco-grobler/streamy-backend/internal/playlists"
	"github.com/franco-grobler/streamy-backend/internal/playlists/api"
	"github.com/franco-grobler/streamy-backend/internal/playlists/services"
	playlistsmigrations "github.com/franco-grobler/streamy-backend/migrations/playlists"
	"github.com/franco-grobler/streamy-backend/pkg/bus"
	engagementcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/engagement"
	playlistscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/playlists"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/migrate"
	"github.com/franco-grobler/streamy-backend/pkg/outbox"
	"github.com/franco-grobler/streamy-backend/pkg/platform"
)

// group is the consumer group every playlists subscription joins, so
// replicas of the playlists service share each event rather than each
// handling it.
const group = "playlists"

// Ports are the contract ports playlists consumes: users, to attribute a
// playlist to its owner's channel, and video, to hydrate items and decide
// which a viewer may watch.
type Ports struct {
	Users userscontract.Port
	Video videocontract.Port
}

// Module is the playlists module.
type Module struct {
	deps    platform.Deps
	logger  *slog.Logger
	service *services.Service
	handler api.Handler
}

var _ platform.Module = (*Module)(nil)

// New builds the module.
func New(config playlists.Config, deps platform.Deps, ports Ports) (*Module, error) {
	// First, so every instrument below is taken from the module's own
	// providers.
	playlists.InitTelemetry(deps.Telemetry)

	if deps.DB == nil || deps.Bus == nil || deps.Auth == nil {
		return nil, errors.New("playlists: the database, bus and authenticator are required")
	}

	logger := deps.Logger
	if logger == nil {
		logger = playlists.Logger
	}

	svc, err := services.New(deps.DB, services.Ports{Users: ports.Users, Video: ports.Video},
		config, services.WithLogger(logger))
	if err != nil {
		return nil, err
	}

	return &Module{
		deps:    deps,
		logger:  logger,
		service: svc,
		handler: api.NewService(svc),
	}, nil
}

// Name implements platform.Module.
func (m *Module) Name() string { return "playlists" }

// Migrations are playlists' schema migrations.
func Migrations() migrate.Module {
	return migrate.Module{Schema: services.Schema, FS: playlistsmigrations.FS()}
}

// Register implements platform.Module.
func (m *Module) Register(mux *http.ServeMux) {
	api.Register(mux, m.handler, m.deps.Auth)
}

// Subscribe implements platform.Module: video's events keep item
// availability current, engagement's ratings maintain Liked Videos, and a
// deleted profile takes its playlists with it.
func (m *Module) Subscribe() error {
	ob, db, s := m.service.Outbox(), m.deps.DB, m.service

	subs := []struct {
		subject string
		handler bus.Handler
	}{
		{
			videocontract.SubjectDeleted,
			outbox.On(ob, db, "playlists.video-deleted", s.OnVideoDeleted),
		},
		{
			videocontract.SubjectVisibilityChanged,
			outbox.On(ob, db, "playlists.video-visibility-changed", s.OnVideoVisibilityChanged),
		},
		{
			engagementcontract.SubjectRatingChanged,
			outbox.On(ob, db, "playlists.rating-changed", s.OnRatingChanged),
		},
		{
			userscontract.SubjectProfileDeleted,
			outbox.On(ob, db, "playlists.profile-deleted", s.OnProfileDeleted),
		},
	}

	for _, sub := range subs {
		if err := m.deps.Bus.Subscribe(sub.subject, group, sub.handler); err != nil {
			return err
		}
	}

	return nil
}

// Run implements platform.Module: the outbox relay, which is all the
// background work playlists has.
func (m *Module) Run(ctx context.Context) error {
	return m.service.Outbox().Relay(m.deps.DB, m.deps.Bus, outbox.RelayOptions{
		DSN:           m.deps.DSN,
		Logger:        m.logger,
		MeterProvider: m.deps.Telemetry.Meter,
	}).Run(ctx)
}

// Port is the local adapter other modules call playlists through.
func (m *Module) Port() playlistscontract.Port {
	return port{service: m.service}
}
