// Package main is the entrypoint of the monolith: every module in one
// process, one database with a schema per module, and in-process adapters
// between them.
//
// Usage:
//
//	monolith [serve]   serve every module's API
//	monolith migrate   apply every module's migrations, then exit
package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	_ "github.com/lib/pq"
	"github.com/valkey-io/valkey-go"
	"go.opentelemetry.io/contrib/bridges/otelslog"
	"golang.org/x/sync/errgroup"

	"github.com/franco-grobler/streamy-backend/internal/monolith"
	"github.com/franco-grobler/streamy-backend/pkg/blob"
	"github.com/franco-grobler/streamy-backend/pkg/bus"
	"github.com/franco-grobler/streamy-backend/pkg/migrate"
	"github.com/franco-grobler/streamy-backend/pkg/telemetry"
)

// shutdownTimeout bounds how long in-flight requests, and then queued
// events, have to finish.
const shutdownTimeout = 15 * time.Second

// logger writes to stderr as well as through OpenTelemetry. The OTel bridge
// alone loses everything when the SDK is not set up, which is the case for
// migrate, and for an error that stops the process before or after it is.
var logger = slog.New(slog.NewMultiHandler(
	slog.NewJSONHandler(os.Stderr, nil),
	otelslog.NewHandler("github.com/franco-grobler/streamy-backend/cmd/monolith"),
))

func main() {
	command := "serve"
	if len(os.Args) > 1 {
		command = os.Args[1]
	}

	var err error
	switch command {
	case "serve":
		err = serve()
	case "migrate":
		err = migrateAll()
	default:
		err = fmt.Errorf("unknown command %q; expected serve or migrate", command)
	}

	if err != nil {
		logger.Error("monolith stopped", "command", command, "error", err)
		os.Exit(1)
	}
}

func openDB(ctx context.Context, cfg monolith.Config) (*sql.DB, error) {
	db, err := sql.Open("postgres", cfg.DSN())
	if err != nil {
		return nil, err
	}

	if cfg.Database.MaxOpenConns > 0 {
		db.SetMaxOpenConns(cfg.Database.MaxOpenConns)
	}
	if cfg.Database.MaxIdleConns > 0 {
		db.SetMaxIdleConns(cfg.Database.MaxIdleConns)
	}

	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("reach database: %w", err)
	}

	return db, nil
}

func migrateAll() error {
	ctx := context.Background()

	cfg, err := monolith.Load()
	if err != nil {
		return err
	}

	db, err := openDB(ctx, cfg)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()

	for _, m := range migrations() {
		applied, err := migrate.Apply(ctx, db, m)
		if err != nil {
			return err
		}
		for _, version := range applied {
			logger.Info("applied migration", "schema", m.Schema, "version", version)
		}
	}

	logger.Info("database is up to date")

	return nil
}

func newStore(ctx context.Context, cfg monolith.Config) (blob.Store, http.Handler, error) {
	switch cfg.Storage.Backend {
	case "s3":
		s3cfg := cfg.Storage.S3
		store, err := blob.NewS3(blob.S3Config{
			Endpoint:       s3cfg.Endpoint,
			PublicEndpoint: s3cfg.PublicEndpoint,
			PublicUseSSL:   s3cfg.PublicUseSSL,
			AccessKey:      s3cfg.AccessKey,
			SecretKey:      s3cfg.SecretKey,
			Bucket:         s3cfg.Bucket,
			Region:         s3cfg.Region,
			UseSSL:         s3cfg.UseSSL,
			PublicBucket:   s3cfg.PublicBucket,
			PublicBaseURL:  s3cfg.PublicBaseURL,
		})
		if err != nil {
			return nil, nil, err
		}
		if s3cfg.EnsureBucket {
			if err := store.EnsureBucket(ctx); err != nil {
				return nil, nil, err
			}
		}

		return store, nil, nil
	case "local":
		local := cfg.Storage.Local
		if local.Secret == "" {
			return nil, nil, errors.New("storage.local.secret must be set to sign URLs")
		}

		store, err := blob.NewLocal(local.Directory, local.BaseURL, []byte(local.Secret))
		if err != nil {
			return nil, nil, err
		}

		return store, http.StripPrefix("/blob", store.Handler()), nil
	default:
		return nil, nil, fmt.Errorf(
			"unknown storage backend %q; expected s3 or local",
			cfg.Storage.Backend,
		)
	}
}

// openValkey connects to the configured Valkey, or returns nil when none is.
func openValkey(cfg monolith.Config) (valkey.Client, error) {
	if cfg.Valkey.Address == "" {
		return nil, nil //nolint:nilnil // None configured is not an error.
	}

	client, err := valkey.NewClient(valkey.ClientOption{
		InitAddress: []string{cfg.Valkey.Address},
		Password:    cfg.Valkey.Password,
		SelectDB:    cfg.Valkey.DB,
		// Modules use scripts and sorted sets, not cached reads.
		DisableCache: true,
	})
	if err != nil {
		return nil, fmt.Errorf("reach valkey: %w", err)
	}

	return client, nil
}

func serve() (err error) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	sdk, err := telemetry.Setup(ctx, telemetry.Options{
		ServiceName:  serviceName,
		Architecture: telemetry.ArchitectureMonolith,
	})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, sdk.Shutdown(context.Background())) }()

	cfg, err := monolith.Load()
	if err != nil {
		return err
	}

	db, err := openDB(ctx, cfg)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()

	store, storeHandler, err := newStore(ctx, cfg)
	if err != nil {
		return err
	}

	valkeyClient, err := openValkey(cfg)
	if err != nil {
		return err
	}
	if valkeyClient != nil {
		defer valkeyClient.Close()
	}

	eventBus := bus.NewMemory(bus.MemoryOptions{
		Workers:     cfg.Bus.Workers,
		Buffer:      cfg.Bus.Buffer,
		MaxAttempts: cfg.Bus.MaxAttempts,
		Logger:      logger,
	})

	modules, err := wire(infra{
		db:     db,
		dsn:    cfg.DSN(),
		bus:    eventBus,
		blob:   store,
		valkey: valkeyClient,
		logger: func(name string) *slog.Logger {
			return moduleLogger(name, sdk.Module(name))
		},
		moduleTelemetry: sdk.Module,
	})
	if err != nil {
		return err
	}

	// Every module subscribes before any starts, so an event published
	// during startup never finds its consumer missing.
	for _, m := range modules {
		if err := m.Subscribe(); err != nil {
			return fmt.Errorf("%s: subscribe: %w", m.Name(), err)
		}
	}

	mux := http.NewServeMux()
	for _, m := range modules {
		m.Register(mux)
	}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		if err := db.PingContext(r.Context()); err != nil {
			http.Error(w, "database unreachable", http.StatusServiceUnavailable)
			return
		}
		if valkeyClient != nil {
			if err := valkeyClient.Do(r.Context(), valkeyClient.B().Ping().Build()).
				Error(); err != nil {
				http.Error(w, "valkey unreachable", http.StatusServiceUnavailable)
				return
			}
		}
		w.WriteHeader(http.StatusNoContent)
	})
	if storeHandler != nil {
		mux.Handle("/blob/", storeHandler)
	}

	server := &http.Server{
		Addr:              cfg.Address(),
		Handler:           instrument(mux, modules, sdk.Module, sdk.Global()),
		ReadHeaderTimeout: 10 * time.Second,
	}

	moduleCtx, cancelModules := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelModules()

	group, groupCtx := errgroup.WithContext(moduleCtx)
	for _, m := range modules {
		group.Go(func() error {
			if err := m.Run(groupCtx); err != nil {
				return fmt.Errorf("%s: %w", m.Name(), err)
			}
			return nil
		})
	}

	serveErr := make(chan error, 1)
	go func() {
		logger.Info("monolith listening", "address", server.Addr, "modules", len(modules))
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveErr <- err
		}
	}()

	select {
	case err = <-serveErr:
	case <-groupCtx.Done():
		err = errors.New("a module stopped unexpectedly")
	case <-ctx.Done():
		// Stop receiving signals as soon as possible, so a second interrupt
		// still kills the process.
		stop()
	}

	// Stop taking requests, then stop the modules' background work, then
	// drain whatever the bus still holds.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()

	err = errors.Join(err, server.Shutdown(shutdownCtx))
	cancelModules()
	err = errors.Join(err, group.Wait(), eventBus.Close(shutdownCtx))

	return err
}
