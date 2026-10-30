// Package module presents recommendations to the binary that runs it.
package module

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/franco-grobler/streamy-backend/internal/recommendations"
	"github.com/franco-grobler/streamy-backend/internal/recommendations/api"
	"github.com/franco-grobler/streamy-backend/internal/recommendations/services"
	recommendationsmigrations "github.com/franco-grobler/streamy-backend/migrations/recommendations"
	"github.com/franco-grobler/streamy-backend/pkg/bus"
	contract "github.com/franco-grobler/streamy-backend/pkg/contracts/recommendations"
	"github.com/franco-grobler/streamy-backend/pkg/migrate"
	"github.com/franco-grobler/streamy-backend/pkg/outbox"
	"github.com/franco-grobler/streamy-backend/pkg/platform"
)

// Schema is the module's database schema. The catalogue names the module
// recommendations and its schema, singular, recommendation.
const Schema = "recommendation"

// Name is the module's catalogue name.
const Name = "recommendations"

// Ports are the ports recommendations consumes: none. Everything it ranks on
// arrives in an event, which is what lets it be deployed and scaled on its
// own, and it must never come to call search, which calls it.
type Ports struct{}

// Module is the recommendations module.
type Module struct {
	deps     platform.Deps
	logger   *slog.Logger
	outbox   *outbox.Outbox
	store    *services.Store
	metrics  *services.Metrics
	profiles *services.Profiles
	worker   *services.Worker
	port     Port
	handler  api.Handler
	now      func() time.Time
}

var _ platform.Module = (*Module)(nil)

// New builds the module.
func New(config recommendations.Config, deps platform.Deps, _ Ports) (*Module, error) {
	// First, so every instrument below is taken from the module's own
	// providers.
	recommendations.InitTelemetry(deps.Telemetry)

	config.ApplyDefaults()
	if err := config.Validate(); err != nil {
		return nil, err
	}
	if deps.DB == nil || deps.Bus == nil {
		return nil, errors.New("recommendations: a database and a bus are required")
	}

	logger := deps.Logger
	if logger == nil {
		logger = recommendations.Logger
	}
	ob, err := outbox.New(Schema)
	if err != nil {
		return nil, err
	}

	now := time.Now
	metrics := services.NewMetrics()
	store := services.NewStore(deps.DB, config)
	profiles := services.NewProfiles(store, config)
	recommender := services.NewRecommender(config, store, profiles, metrics, now)
	suggestions := services.NewSuggestions(config, store, metrics, now)
	worker := services.NewWorker(config, store, metrics, logger, now)

	return &Module{
		deps:     deps,
		logger:   logger,
		outbox:   ob,
		store:    store,
		metrics:  metrics,
		profiles: profiles,
		worker:   worker,
		port: Port{
			recommender: recommender, suggestions: suggestions, store: store, now: now,
		},
		handler: api.NewService(config, recommender, profiles, store, worker, now),
		now:     now,
	}, nil
}

// Name implements platform.Module.
func (m *Module) Name() string { return Name }

// Migrations are recommendations' schema migrations.
func Migrations() migrate.Module {
	return migrate.Module{Schema: Schema, FS: recommendationsmigrations.FS()}
}

// Port is the local adapter of the published contract.
func (m *Module) Port() contract.Port { return m.port }

// Register implements platform.Module.
func (m *Module) Register(mux *http.ServeMux) {
	api.Register(mux, m.handler, m.deps.Auth)
}

// Subscribe implements platform.Module.
func (m *Module) Subscribe() error {
	for _, s := range m.subscriptions() {
		if err := m.deps.Bus.Subscribe(s.subject, Name, s.handler); err != nil {
			return err
		}
	}

	return nil
}

// Run implements platform.Module: the scheduled rebuilds and their workers.
// recommendations publishes no event, so there is no outbox relay to run.
func (m *Module) Run(ctx context.Context) error {
	if err := m.profiles.Sync(ctx); err != nil {
		m.logger.Warn("could not synchronise ranking profiles; retrying on first use", "error", err)
	}
	group, ctx := errgroup.WithContext(ctx)
	group.Go(func() error { return m.worker.Run(ctx) })

	return group.Wait()
}

// subscriber pairs a subject with its handler.
type subscriber struct {
	subject string
	handler bus.Handler
}
