// Package module presents search to the binary that runs it: the monolith,
// alongside every other module, or cmd/search on its own.
package module

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"golang.org/x/sync/errgroup"

	"github.com/franco-grobler/streamy-backend/internal/search"
	"github.com/franco-grobler/streamy-backend/internal/search/api"
	"github.com/franco-grobler/streamy-backend/internal/search/services"
	searchmigrations "github.com/franco-grobler/streamy-backend/migrations/search"
	"github.com/franco-grobler/streamy-backend/pkg/bus"
	engagementcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/engagement"
	playlistscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/playlists"
	recommendationscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/recommendations"
	searchcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/search"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/migrate"
	"github.com/franco-grobler/streamy-backend/pkg/outbox"
	"github.com/franco-grobler/streamy-backend/pkg/platform"
)

// group is the consumer group every search subscription joins, so replicas
// of the search service share each event rather than each handling it.
const group = "search"

// Ports are the contract ports search consumes: video, users, playlists and
// engagement to hydrate a page of results, and recommendations to order
// completions.
type Ports struct {
	Users           userscontract.Port
	Video           videocontract.Port
	Playlists       playlistscontract.Port
	Engagement      engagementcontract.Port
	Recommendations recommendationscontract.Port
}

// Module is the search module.
type Module struct {
	deps    platform.Deps
	logger  *slog.Logger
	service *services.Service
	handler api.Handler
}

var _ platform.Module = (*Module)(nil)

// New builds the module.
func New(config search.Config, deps platform.Deps, ports Ports) (*Module, error) {
	// First, so every instrument below is taken from the module's own
	// providers.
	search.InitTelemetry(deps.Telemetry)

	if deps.DB == nil || deps.Bus == nil || deps.Auth == nil {
		return nil, errors.New("search: the database, bus and authenticator are required")
	}

	logger := deps.Logger
	if logger == nil {
		logger = search.Logger
	}

	config = config.WithDefaults()
	svc, err := services.New(deps.DB, services.Ports{
		Users:           ports.Users,
		Video:           ports.Video,
		Playlists:       ports.Playlists,
		Engagement:      ports.Engagement,
		Recommendations: ports.Recommendations,
	}, config, services.WithLogger(logger))
	if err != nil {
		return nil, err
	}

	return &Module{
		deps:    deps,
		logger:  logger,
		service: svc,
		handler: api.NewService(svc, config.IsOperator),
	}, nil
}

// Name implements platform.Module.
func (m *Module) Name() string { return "search" }

// Migrations are search's schema migrations.
func Migrations() migrate.Module {
	return migrate.Module{Schema: services.Schema, FS: searchmigrations.FS()}
}

// Register implements platform.Module.
func (m *Module) Register(mux *http.ServeMux) {
	api.Register(mux, m.handler, m.deps.Auth)
}

// Subscribe implements platform.Module: the index is built entirely from
// these events.
func (m *Module) Subscribe() error {
	ob, db, s := m.service.Outbox(), m.deps.DB, m.service

	subs := []struct {
		subject string
		handler bus.Handler
	}{
		{
			videocontract.SubjectPublished,
			outbox.On(ob, db, "search.video-published", s.OnVideoPublished),
		},
		{videocontract.SubjectUpdated, outbox.On(ob, db, "search.video-updated", s.OnVideoUpdated)},
		{
			videocontract.SubjectVisibilityChanged,
			outbox.On(ob, db, "search.video-visibility-changed", s.OnVideoVisibilityChanged),
		},
		{videocontract.SubjectDeleted, outbox.On(ob, db, "search.video-deleted", s.OnVideoDeleted)},
		{
			userscontract.SubjectChannelCreated,
			outbox.On(ob, db, "search.channel-created", s.OnChannelCreated),
		},
		{
			userscontract.SubjectChannelUpdated,
			outbox.On(ob, db, "search.channel-updated", s.OnChannelUpdated),
		},
		{
			userscontract.SubjectProfileDeleted,
			outbox.On(ob, db, "search.profile-deleted", s.OnProfileDeleted),
		},
		{
			playlistscontract.SubjectPlaylistChanged,
			outbox.On(ob, db, "search.playlist-changed", s.OnPlaylistChanged),
		},
	}

	for _, sub := range subs {
		if err := m.deps.Bus.Subscribe(sub.subject, group, sub.handler); err != nil {
			return err
		}
	}

	return nil
}

// Run implements platform.Module: the outbox relay, which search keeps for
// the uniform shape although it publishes nothing today, and the rebuild
// worker.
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
		m.service.RunReindexer(ctx)
		return nil
	})

	return g.Wait()
}

// Port is the local adapter other modules call search through.
func (m *Module) Port() searchcontract.Port {
	return port{service: m.service}
}
