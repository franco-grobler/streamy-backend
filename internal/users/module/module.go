// Package module presents users to the binary that runs it: the monolith,
// alongside every other module, or a users service on its own.
package module

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/franco-grobler/streamy-backend/internal/users"
	"github.com/franco-grobler/streamy-backend/internal/users/api"
	"github.com/franco-grobler/streamy-backend/internal/users/models"
	"github.com/franco-grobler/streamy-backend/internal/users/services"
	usersmigrations "github.com/franco-grobler/streamy-backend/migrations/users"
	authcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/auth"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	"github.com/franco-grobler/streamy-backend/pkg/migrate"
	"github.com/franco-grobler/streamy-backend/pkg/outbox"
	"github.com/franco-grobler/streamy-backend/pkg/platform"
)

// schema is the module's catalogue name and its schema.
const schema = "users"

// Ports are the contracts users consumes.
type Ports struct {
	// Auth creates and deletes credentials: during registration, and once an
	// account its holder deleted has been erased here.
	Auth authcontract.Port
}

// Module is the users module.
type Module struct {
	config   users.Config
	deps     platform.Deps
	logger   *slog.Logger
	outbox   *outbox.Outbox
	store    *services.Store
	accounts *services.Accounts
	handler  api.Handler
	// defaults are the preferences of a viewer who has never saved any.
	defaults models.Preferences
}

var _ platform.Module = (*Module)(nil)

// New builds the module.
func New(config users.Config, deps platform.Deps, ports Ports) (*Module, error) {
	// First, so every instrument below is taken from the module's own
	// providers.
	users.InitTelemetry(deps.Telemetry)

	switch {
	case deps.DB == nil:
		return nil, errors.New("users: a database is required")
	case deps.Bus == nil:
		return nil, errors.New("users: a bus is required for its events")
	case deps.Blob == nil:
		return nil, errors.New("users: object storage is required for channel branding")
	case deps.Auth == nil:
		return nil, errors.New("users: an authenticator is required")
	case ports.Auth == nil:
		return nil, errors.New("users: the auth port is required")
	}

	ob, err := outbox.New(schema)
	if err != nil {
		return nil, fmt.Errorf("users: %w", err)
	}

	logger := deps.Logger
	if logger == nil {
		logger = users.Logger
	}

	store := services.NewStore(deps.DB, ob, services.HandleRules{
		Reserved:  config.Handles.Reserved,
		Retention: config.Handles.ReleaseRetention,
	})
	accounts := services.NewAccounts(deps.DB, ob, ports.Auth, deps.Blob, services.AccountsOptions{
		OrphanGrace:     config.Registration.OrphanGrace,
		CleanupInterval: config.Cleanup.Interval,
	})

	defaults := models.Preferences{
		Language:       config.Preferences.Language,
		Region:         config.Preferences.Region,
		RestrictedMode: config.Preferences.RestrictedMode,
		Autoplay:       config.Preferences.Autoplay,
	}
	if defaults.Language == "" {
		defaults.Language = "en"
	}
	if defaults.Region == "" {
		defaults.Region = "US"
	}

	return &Module{
		config:   config,
		deps:     deps,
		logger:   logger,
		outbox:   ob,
		store:    store,
		accounts: accounts,
		handler: api.NewService(accounts, store, store, deps.Blob, deps.Auth, defaults,
			api.WithUploadTTL(config.Branding.UploadTTL)),
		defaults: defaults,
	}, nil
}

// Name implements platform.Module.
func (m *Module) Name() string { return schema }

// Migrations are users' schema migrations.
func Migrations() migrate.Module {
	return migrate.Module{Schema: schema, FS: usersmigrations.FS()}
}

// Register implements platform.Module.
func (m *Module) Register(mux *http.ServeMux) {
	api.Register(mux, m.handler, m.deps.Auth)
}

// Subscribe implements platform.Module. users is a source of identity, not a
// follower of it, with one exception: an account is deleted in auth, the one
// module that can check the password the deletion asks for, and erased here
// on the event auth publishes.
func (m *Module) Subscribe() error {
	return m.deps.Bus.Subscribe(authcontract.SubjectAccountDeleted, schema,
		m.accounts.AccountDeleted())
}

// Run implements platform.Module: the outbox relay, and the sweep that
// retries credential deletions auth did not accept.
func (m *Module) Run(ctx context.Context) error {
	g, ctx := errgroup.WithContext(ctx)

	g.Go(func() error {
		return m.outbox.Relay(m.deps.DB, m.deps.Bus, outbox.RelayOptions{
			DSN:           m.deps.DSN,
			Logger:        m.logger,
			MeterProvider: m.deps.Telemetry.Meter,
		}).Run(ctx)
	})

	g.Go(func() error {
		m.sweep(ctx)
		return nil
	})

	return g.Wait()
}

// sweep runs the credential cleanup until ctx ends.
func (m *Module) sweep(ctx context.Context) {
	interval := m.config.Cleanup.Interval
	if interval <= 0 {
		interval = time.Minute
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if _, err := m.accounts.Sweep(
				ctx,
				m.config.Cleanup.Batch,
			); err != nil &&
				ctx.Err() == nil {
				m.logger.ErrorContext(ctx, "credential cleanup failed", "error", err)
			}
		}
	}
}

// Port is the local adapter other modules call users through.
func (m *Module) Port() userscontract.Port {
	return NewPort(m.store, m.store, m.deps.Blob, m.defaults)
}
