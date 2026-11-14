// Command gateway is the edge of the micro-services build: the one base URL
// clients use, proxying each request to the service that owns its route. See
// internal/gateway.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"go.opentelemetry.io/contrib/bridges/otelslog"

	"github.com/franco-grobler/streamy-backend/internal/gateway"
	"github.com/franco-grobler/streamy-backend/pkg/telemetry"
)

// name is the gateway's service.name. It is not a module, and reports as
// itself, so its cost can be read off apart from the modules'.
const name = "gateway"

// shutdownTimeout bounds how long requests in flight have to finish: the
// figure the services and the monolith use.
const shutdownTimeout = 15 * time.Second

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if err := run(); err != nil {
		logger.Error("gateway stopped", "error", err)
		os.Exit(1)
	}
}

func run() (err error) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	sdk, err := telemetry.Setup(ctx, telemetry.Options{
		ServiceName:  name,
		Architecture: telemetry.ArchitectureMicroservices,
	})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, sdk.Shutdown(context.Background())) }()
	providers := sdk.Module(name)

	logger := slog.New(slog.NewMultiHandler(
		slog.NewJSONHandler(os.Stderr, nil),
		otelslog.NewHandler("github.com/franco-grobler/streamy-backend/cmd/gateway",
			otelslog.WithLoggerProvider(providers.OrGlobal().Logger)),
	))

	cfg, err := gateway.Load()
	if err != nil {
		return err
	}

	handler, err := gateway.New(cfg, gateway.Options{Telemetry: providers, Logger: logger})
	if err != nil {
		return err
	}
	defer handler.Close()

	server := &http.Server{
		Addr:              cfg.Address(),
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
	}

	served := make(chan error, 1)
	go func() {
		logger.Info("gateway listening", "address", server.Addr, "routes", len(gateway.Routes))
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			served <- err
		}
	}()

	select {
	case err = <-served:
		return err
	case <-ctx.Done():
		stop()
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()

	return server.Shutdown(shutdownCtx)
}
