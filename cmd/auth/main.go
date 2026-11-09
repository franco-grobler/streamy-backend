// Package main is the entrypoint for the authentication service.
package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"os"
	"os/signal"
	"time"

	_ "github.com/lib/pq"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"github.com/franco-grobler/streamy-backend/internal/auth"
	"github.com/franco-grobler/streamy-backend/internal/auth/api"
	"github.com/franco-grobler/streamy-backend/internal/auth/hashers"
	"github.com/franco-grobler/streamy-backend/internal/auth/services"
	"github.com/franco-grobler/streamy-backend/pkg/authn"
	"github.com/franco-grobler/streamy-backend/pkg/outbox"
	"github.com/franco-grobler/streamy-backend/pkg/telemetry"
)

// keyReloadInterval is how often the signing keys are re-read from disk. The
// key replacer rotates them on a much longer cycle, so this only needs to be
// frequent enough that a new key is picked up well before the old one is
// removed.
const keyReloadInterval = 30 * time.Minute

// shutdownTimeout bounds how long in-flight requests have to finish.
const shutdownTimeout = 10 * time.Second

func main() {
	if err := run(); err != nil {
		auth.Logger.Error("auth service stopped", "error", err)
		os.Exit(1)
	}
}

func run() (err error) {
	config := auth.GetConfig()

	// Handle SIGINT (CTRL+C) gracefully.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	// Set up OpenTelemetry. The service reports as the auth module, as auth
	// does inside the monolith, so traces have the same topology in both
	// builds.
	sdk, err := telemetry.Setup(ctx, telemetry.Options{
		ServiceName:  "auth",
		Architecture: telemetry.ArchitectureMicroservices,
	})
	if err != nil {
		return err
	}
	defer func() {
		err = errors.Join(err, sdk.Shutdown(context.Background()))
	}()

	providers := sdk.Module("auth")
	auth.InitTelemetry(providers)

	db, err := sql.Open("postgres", config.DSN())
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()

	if err := db.PingContext(ctx); err != nil {
		return err
	}

	hasher := hashers.Limit(hashers.NewArgon2ID(
		config.Hasher.Memory,
		config.Hasher.Iterations,
		config.Hasher.Parallelism,
		config.Hasher.SaltLength,
		config.Hasher.KeyLength,
	), config.Hasher.MaxConcurrent)

	// Account deletion writes streamy.auth.account.deleted to auth.outbox.
	// This service has no bus to relay it onto until the micro-services
	// transport lands, so the rows wait there, delayed rather than lost. A
	// deletion here disables the credential and stops: the profile is not
	// erased until something relays the event, so say so at startup.
	ob, err := outbox.New("auth")
	if err != nil {
		return err
	}
	auth.Logger.WarnContext(ctx, "account deletion events are not relayed in this build",
		"outbox", "auth.outbox",
		"effect", "a deleted account cannot sign in, but users does not erase its profile")

	userService := services.NewUserService(db, hasher, ob)

	jwtService, err := services.NewJwtService()
	if err != nil {
		return err
	}

	handler := api.NewHandler(
		api.NewService(userService, jwtService, []string{config.Jwt.Issuer}),
		authn.New(jwtService, config.Jwt.Issuer),
	)

	// Server spans and HTTP metrics are the auth module's, as they are when
	// the monolith routes a request to it.
	instrumented := otelhttp.NewHandler(handler, "auth",
		otelhttp.WithTracerProvider(providers.Tracer),
		otelhttp.WithMeterProvider(providers.Meter),
	)

	server := &http.Server{
		Addr:              config.Address(),
		Handler:           instrumented,
		ReadHeaderTimeout: 10 * time.Second,
	}

	// Pick up rotated signing keys without a restart.
	go reloadKeys(ctx, jwtService)

	srvErr := make(chan error, 1)
	go func() {
		auth.Logger.Info("auth service listening", "address", server.Addr)
		if err := server.ListenAndServe(); err != nil &&
			!errors.Is(err, http.ErrServerClosed) {
			srvErr <- err
		}
	}()

	select {
	case err := <-srvErr:
		return err
	case <-ctx.Done():
		// Stop receiving signal notifications as soon as possible, so a second
		// interrupt can still kill the process.
		stop()
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()

	return server.Shutdown(shutdownCtx)
}

// reloadKeys periodically re-reads the signing keys until the context ends.
func reloadKeys(ctx context.Context, jwtService *services.JwtService) {
	ticker := time.NewTicker(keyReloadInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			if err := jwtService.Reload(); err != nil {
				// The keys already in memory remain valid, so a failed reload
				// is not fatal.
				auth.Logger.Error("failed to reload signing keys", "error", err)
			}
		case <-ctx.Done():
			return
		}
	}
}
