// Package module presents auth to the binary that runs it: the monolith,
// alongside every other module, or cmd/auth on its own. It is the reference
// for the platform.Module shape the other modules follow.
package module

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"
	"uuid"

	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/franco-grobler/streamy-backend/internal/auth"
	"github.com/franco-grobler/streamy-backend/internal/auth/api"
	"github.com/franco-grobler/streamy-backend/internal/auth/hashers"
	"github.com/franco-grobler/streamy-backend/internal/auth/models"
	"github.com/franco-grobler/streamy-backend/internal/auth/services"
	authmigrations "github.com/franco-grobler/streamy-backend/migrations/auth"
	"github.com/franco-grobler/streamy-backend/pkg/authn"
	authcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/auth"
	"github.com/franco-grobler/streamy-backend/pkg/migrate"
	"github.com/franco-grobler/streamy-backend/pkg/outbox"
	"github.com/franco-grobler/streamy-backend/pkg/pg"
	"github.com/franco-grobler/streamy-backend/pkg/platform"
)

// keyReloadInterval is how often the signing keys are re-read from disk. The
// key replacer rotates them on a much longer cycle, so this only needs to be
// frequent enough that a new key is picked up well before the old one is
// removed.
const keyReloadInterval = 30 * time.Minute

// Module is the auth module.
type Module struct {
	config  auth.Config
	deps    platform.Deps
	logger  *slog.Logger
	outbox  *outbox.Outbox
	users   models.UserService
	jwt     *services.JwtService
	handler api.Handler
	// authenticator identifies the caller of account deletion, against the
	// very keys this module signs with.
	authenticator *authn.Authenticator
}

var _ platform.Module = (*Module)(nil)

// New builds the module. Auth consumes no ports, and deps.Auth is unused: it
// is the module that authenticates everyone else, so it verifies the one
// token it asks for (on account deletion) against its own keys.
func New(config auth.Config, deps platform.Deps) (*Module, error) {
	// First, so every instrument below is taken from the module's own
	// providers.
	auth.InitTelemetry(deps.Telemetry)

	hasher := hashers.Limit(hashers.NewArgon2ID(
		config.Hasher.Memory,
		config.Hasher.Iterations,
		config.Hasher.Parallelism,
		config.Hasher.SaltLength,
		config.Hasher.KeyLength,
	), config.Hasher.MaxConcurrent)

	jwtService, err := services.NewJwtService()
	if err != nil {
		return nil, fmt.Errorf("auth: load signing keys: %w", err)
	}

	ob, err := outbox.New("auth")
	if err != nil {
		return nil, fmt.Errorf("auth: %w", err)
	}

	logger := deps.Logger
	if logger == nil {
		logger = auth.Logger
	}

	users := services.NewUserService(deps.DB, hasher, ob)

	return &Module{
		config:        config,
		deps:          deps,
		logger:        logger,
		outbox:        ob,
		users:         users,
		jwt:           jwtService,
		handler:       api.NewService(users, jwtService, []string{config.Jwt.Issuer}),
		authenticator: authn.New(jwtService, config.Jwt.Issuer),
	}, nil
}

// Name implements platform.Module.
func (m *Module) Name() string { return "auth" }

// Migrations are auth's schema migrations.
func Migrations() migrate.Module {
	return migrate.Module{Schema: "auth", FS: authmigrations.FS()}
}

// Register implements platform.Module.
func (m *Module) Register(mux *http.ServeMux) {
	api.Register(mux, m.handler, m.authenticator)
}

// Subscribe implements platform.Module. Auth consumes no events.
func (m *Module) Subscribe() error { return nil }

// Run implements platform.Module: the outbox relay, which publishes
// streamy.auth.account.deleted, and picking up rotated signing keys without a
// restart.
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
		m.reloadKeys(ctx)
		return nil
	})

	return g.Wait()
}

// reloadKeys re-reads the signing keys on keyReloadInterval until ctx ends.
func (m *Module) reloadKeys(ctx context.Context) {
	ticker := time.NewTicker(keyReloadInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			if err := m.jwt.Reload(); err != nil {
				// The keys already in memory remain valid, so a failed reload
				// is not fatal.
				m.logger.Error("failed to reload signing keys", "error", err)
			}
		case <-ctx.Done():
			return
		}
	}
}

// Verifier is what pkg/authn checks tokens against. In the monolith it is
// the very key set auth signs with; micro-services fetch the published JWKS.
func (m *Module) Verifier() *services.JwtService { return m.jwt }

// Issuer is the issuer auth stamps on its tokens.
func (m *Module) Issuer() string { return m.config.Jwt.Issuer }

// Port is the local adapter other modules call auth through.
func (m *Module) Port() authcontract.Port { return port{users: m.users} }

// port implements the published contract over the module's own service.
//
// Failures are gRPC status errors, as every port's are, so a caller handles
// them the same whether the call crossed a network or not.
type port struct {
	users models.UserService
}

// CreateCredential mints a credential for registration.
func (p port) CreateCredential(
	_ context.Context,
	req *authcontract.CreateCredentialRequest,
) (*authcontract.CreateCredentialResponse, error) {
	if req.GetUsername() == "" || req.GetPassword() == "" {
		return nil, status.Error(codes.InvalidArgument, "a username and a password are required")
	}

	user, err := p.users.CreateUser(req.GetUsername(), req.GetPassword())
	if err != nil {
		if pg.IsUniqueViolation(err) {
			return nil, status.Error(codes.AlreadyExists, "the username is taken")
		}

		return nil, status.Errorf(codes.Internal, "create credential: %v", err)
	}

	return &authcontract.CreateCredentialResponse{UserId: user.UUID.String()}, nil
}

// DeleteCredential removes a credential, for account deletion and for
// registration's compensation. Deleting one that is already gone succeeds,
// so a retried compensation converges.
func (p port) DeleteCredential(
	_ context.Context,
	req *authcontract.DeleteCredentialRequest,
) (*authcontract.DeleteCredentialResponse, error) {
	id, err := uuid.Parse(req.GetUserId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "user_id is not a UUID")
	}

	if err := p.users.DeleteUser(id); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, status.Errorf(codes.Internal, "delete credential: %v", err)
	}

	return &authcontract.DeleteCredentialResponse{}, nil
}
