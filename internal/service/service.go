package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	_ "github.com/lib/pq" // The database/sql driver every module uses.
	"github.com/valkey-io/valkey-go"
	"go.opentelemetry.io/contrib/bridges/otelslog"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"

	"github.com/franco-grobler/streamy-backend/pkg/authn"
	"github.com/franco-grobler/streamy-backend/pkg/blob"
	"github.com/franco-grobler/streamy-backend/pkg/bus"
	"github.com/franco-grobler/streamy-backend/pkg/migrate"
	"github.com/franco-grobler/streamy-backend/pkg/platform"
	"github.com/franco-grobler/streamy-backend/pkg/resilience"
	"github.com/franco-grobler/streamy-backend/pkg/rpc"
	"github.com/franco-grobler/streamy-backend/pkg/telemetry"
)

// shutdownTimeout bounds how long in-flight requests, and then in-flight
// event handlers, have to finish: the monolith's figure.
const shutdownTimeout = 15 * time.Second

// Spec is one module, as its entrypoint describes it.
type Spec struct {
	// Name is the module's catalogue name.
	Name string
	// Migrations returns the module's migrations.
	Migrations func() migrate.Module
	// Build constructs the module on rt, as cmd/monolith/wire.go constructs
	// it on the monolith's infrastructure: the module's configuration, its
	// dependencies (rt.Deps), the ports it consumes (rt.Conn and rt.Policy)
	// and, if it provides a port, its registration on rt.GRPC.
	Build func(rt *Runtime) (platform.Module, error)
}

// Main runs the command in os.Args for spec and exits: serve (the default)
// or migrate.
func Main(spec Spec) {
	logger := slog.New(slog.NewMultiHandler(
		slog.NewJSONHandler(os.Stderr, nil),
		otelslog.NewHandler("github.com/franco-grobler/streamy-backend/cmd/"+spec.Name),
	)).With("module", spec.Name)

	command := "serve"
	if len(os.Args) > 1 {
		command = os.Args[1]
	}

	var err error
	switch command {
	case "serve":
		err = serve(spec)
	case "migrate":
		err = migrateOnly(spec, logger)
	default:
		err = fmt.Errorf("unknown command %q; expected serve or migrate", command)
	}

	if err != nil {
		logger.Error("service stopped", "command", command, "error", err)
		os.Exit(1)
	}
}

func openDB(ctx context.Context, cfg Config) (*sql.DB, error) {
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
		return nil, fmt.Errorf("reach database %s: %w", cfg.Database.Name, err)
	}

	return db, nil
}

func migrateOnly(spec Spec, logger *slog.Logger) error {
	ctx := context.Background()

	cfg, err := Load(spec.Name)
	if err != nil {
		return err
	}

	db, err := openDB(ctx, cfg)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()

	applied, err := migrate.Apply(ctx, db, spec.Migrations())
	if err != nil {
		return err
	}
	for _, version := range applied {
		logger.Info("applied migration", "database", cfg.Database.Name, "version", version)
	}
	logger.Info("database is up to date", "database", cfg.Database.Name)

	return nil
}

func newStore(ctx context.Context, cfg Config) (blob.Store, error) {
	s3 := cfg.Storage.S3
	store, err := blob.NewS3(blob.S3Config{
		Endpoint:       s3.Endpoint,
		PublicEndpoint: s3.PublicEndpoint,
		PublicUseSSL:   s3.PublicUseSSL,
		AccessKey:      s3.AccessKey,
		SecretKey:      s3.SecretKey,
		Bucket:         s3.Bucket,
		Region:         s3.Region,
		UseSSL:         s3.UseSSL,
		PublicBucket:   s3.PublicBucket,
		PublicBaseURL:  s3.PublicBaseURL,
	})
	if err != nil {
		return nil, err
	}
	if s3.EnsureBucket {
		if err := store.EnsureBucket(ctx); err != nil {
			return nil, err
		}
	}

	return store, nil
}

func openValkey(cfg Config) (valkey.Client, error) {
	if cfg.Valkey.Address == "" {
		return nil, nil //nolint:nilnil // None configured is not an error.
	}

	client, err := valkey.NewClient(valkey.ClientOption{
		InitAddress:  []string{cfg.Valkey.Address},
		Password:     cfg.Valkey.Password,
		SelectDB:     cfg.Valkey.DB,
		DisableCache: true,
	})
	if err != nil {
		return nil, fmt.Errorf("reach valkey: %w", err)
	}

	return client, nil
}

// Runtime is the infrastructure one service's module is built on: what the
// monolith's infra is for every module at once.
type Runtime struct {
	name      string
	cfg       Config
	db        *sql.DB
	bus       *bus.NATS
	blob      blob.Store
	valkey    valkey.Client
	providers telemetry.Providers
	logger    *slog.Logger

	jwks  *authn.JWKS
	conns map[string]*grpc.ClientConn
	grpc  *grpc.Server
	err   error
}

// Deps returns the module's dependencies, with tokens verified against the
// key set auth publishes.
func (rt *Runtime) Deps() platform.Deps {
	deps := rt.DepsWithoutAuth()
	if rt.jwks == nil {
		rt.jwks = authn.NewJWKS(authn.JWKSOptions{URL: rt.cfg.Auth.JWKSURL, Logger: rt.logger})
	}
	deps.Auth = authn.New(rt.jwks, rt.cfg.Auth.Issuer)

	return deps
}

// DepsWithoutAuth returns the module's dependencies with no authenticator:
// for auth, which verifies with the keys it signs with, as in the monolith.
func (rt *Runtime) DepsWithoutAuth() platform.Deps {
	return platform.Deps{
		DB:        rt.db,
		DSN:       rt.cfg.DSN(),
		Bus:       bus.Scoped(rt.bus, rt.providers.Tracer, rt.providers.Meter),
		Blob:      rt.blob,
		Logger:    rt.logger,
		Valkey:    rt.valkey,
		Telemetry: rt.providers,
	}
}

// Conn returns the connection to provider's port, for that contract's
// NewClient. It connects lazily, so a service starts whatever the state of
// the services it calls. A target that cannot be parsed fails the service
// once Build returns.
func (rt *Runtime) Conn(provider string) grpc.ClientConnInterface {
	if conn, ok := rt.conns[provider]; ok {
		return conn
	}

	target, ok := rt.cfg.Peers[provider]
	if !ok || target == "" {
		rt.fail(fmt.Errorf("no peers.%s target is configured", provider))
		target = "passthrough:///unconfigured-" + provider
	}

	conn, err := rpc.Dial(target, rpc.ClientOptions{Telemetry: rt.providers})
	if err != nil {
		rt.fail(err)
		return nil
	}
	rt.conns[provider] = conn

	return conn
}

// Policy returns the resilience policy for this module's calls to provider,
// recorded as this module: what the monolith gives each consumer per
// provider.
func (rt *Runtime) Policy(provider string) *resilience.Policy {
	return resilience.New(provider, resilience.Options{MeterProvider: rt.providers.Meter})
}

// GRPC returns the server the module's port is registered on. A module that
// provides no port never asks for it, and serves no gRPC.
func (rt *Runtime) GRPC() *grpc.Server {
	if rt.grpc == nil {
		rt.grpc = rpc.NewServer(rpc.ServerOptions{
			Telemetry:             rt.providers,
			MaxConnectionAge:      rt.cfg.GRPC.MaxConnectionAge,
			MaxConnectionAgeGrace: rt.cfg.GRPC.MaxConnectionAgeGrace,
		})
	}

	return rt.grpc
}

func (rt *Runtime) fail(err error) {
	if rt.err == nil {
		rt.err = err
	}
}

func (rt *Runtime) closeConns() {
	for _, conn := range rt.conns {
		_ = conn.Close()
	}
}

func serve(spec Spec) (err error) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// The global providers name the process; the module's providers, which
	// everything the module records goes through, name the module, as in the
	// monolith.
	sdk, err := telemetry.Setup(ctx, telemetry.Options{
		ServiceName:  spec.Name,
		Architecture: telemetry.ArchitectureMicroservices,
	})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, sdk.Shutdown(context.Background())) }()
	providers := sdk.Module(spec.Name)

	logger := slog.New(slog.NewMultiHandler(
		slog.NewJSONHandler(os.Stderr, nil),
		otelslog.NewHandler("github.com/franco-grobler/streamy-backend/cmd/"+spec.Name,
			otelslog.WithLoggerProvider(providers.OrGlobal().Logger)),
	)).With("module", spec.Name)

	cfg, err := Load(spec.Name)
	if err != nil {
		return err
	}

	rt, err := connect(ctx, spec.Name, cfg, providers, logger)
	if err != nil {
		return err
	}
	defer rt.close()

	module, err := spec.Build(rt)
	if err == nil {
		err = rt.err
	}
	if err != nil {
		return fmt.Errorf("%s: %w", spec.Name, err)
	}

	if err := module.Subscribe(); err != nil {
		return fmt.Errorf("%s: subscribe: %w", spec.Name, err)
	}

	return run(ctx, stop, rt, module)
}

// connect reaches everything the module is built on, failing if the
// database, object storage or bus cannot be reached: an orchestrator
// restarts the service until they can.
func connect(
	ctx context.Context,
	name string,
	cfg Config,
	providers telemetry.Providers,
	logger *slog.Logger,
) (rt *Runtime, err error) {
	rt = &Runtime{
		name:      name,
		cfg:       cfg,
		providers: providers,
		logger:    logger,
		conns:     map[string]*grpc.ClientConn{},
	}
	defer func() {
		if err != nil {
			rt.close()
		}
	}()

	if rt.db, err = openDB(ctx, cfg); err != nil {
		return rt, err
	}
	if rt.blob, err = newStore(ctx, cfg); err != nil {
		return rt, err
	}
	if rt.valkey, err = openValkey(cfg); err != nil {
		return rt, err
	}
	rt.bus, err = bus.NewNATS(ctx, bus.NATSOptions{
		URL:         cfg.NATS.URL,
		Name:        name,
		Workers:     cfg.NATS.Workers,
		MaxAttempts: cfg.NATS.MaxAttempts,
		MaxAge:      cfg.NATS.MaxAge,
		MaxBytes:    cfg.NATS.MaxBytes,
		AckWait:     cfg.NATS.AckWait,
		Logger:      logger,
	})

	return rt, err
}

// close releases what connect reached. The bus is closed by run, which
// waits for its handlers first; closing it again is a no-op.
func (rt *Runtime) close() {
	rt.closeConns()
	if rt.bus != nil {
		ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		_ = rt.bus.Close(ctx)
		cancel()
	}
	if rt.valkey != nil {
		rt.valkey.Close()
	}
	if rt.db != nil {
		_ = rt.db.Close()
	}
}

func (rt *Runtime) checks() []check {
	// The bus is not among them: requests write events to the outbox, which
	// the relay forwards once the broker is back, so a broker outage must
	// not take the service out of rotation.
	checks := []check{
		{"database", rt.db.PingContext},
	}
	if rt.valkey != nil {
		checks = append(checks, check{"valkey", func(ctx context.Context) error {
			return rt.valkey.Do(ctx, rt.valkey.B().Ping().Build()).Error()
		}})
	}
	if rt.jwks != nil {
		checks = append(checks, check{"key set", func(context.Context) error {
			if !rt.jwks.Ready() {
				return errors.New("auth's key set has not been fetched yet")
			}
			return nil
		}})
	}

	return checks
}

// run serves the module until ctx ends or something stops, then shuts down
// in the monolith's order: stop taking requests, stop the module's
// background work, then drain the bus.
func run(ctx context.Context, stop func(), rt *Runtime, module platform.Module) error {
	mux := http.NewServeMux()
	module.Register(mux)

	server := &http.Server{
		Addr:              rt.cfg.Address(),
		Handler:           newHandler(mux, rt.name, rt.providers, rt.logger, rt.checks()),
		ReadHeaderTimeout: 10 * time.Second,
	}

	var grpcListener net.Listener
	if rt.grpc != nil {
		var err error
		if grpcListener, err = net.Listen("tcp", rt.cfg.GRPCAddress()); err != nil {
			return fmt.Errorf("listen for grpc: %w", err)
		}
	}

	moduleCtx, cancelModule := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelModule()

	group, groupCtx := errgroup.WithContext(moduleCtx)
	group.Go(func() error {
		if err := module.Run(groupCtx); err != nil {
			return fmt.Errorf("%s: %w", rt.name, err)
		}
		return nil
	})
	if rt.jwks != nil {
		group.Go(func() error { return rt.jwks.Run(groupCtx) })
	}

	served := make(chan error, 2)
	go func() {
		rt.logger.Info("service listening", "address", server.Addr)
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			served <- err
		}
	}()
	if grpcListener != nil {
		go func() {
			rt.logger.Info("port listening", "address", grpcListener.Addr().String())
			if err := rt.grpc.Serve(grpcListener); err != nil {
				served <- fmt.Errorf("grpc: %w", err)
			}
		}()
	}

	var err error
	select {
	case err = <-served:
	case <-groupCtx.Done():
		err = errors.New("the module stopped unexpectedly")
	case <-ctx.Done():
		// A second interrupt still kills the process.
		stop()
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()

	err = errors.Join(err, server.Shutdown(shutdownCtx))
	if rt.grpc != nil {
		stopGRPC(shutdownCtx, rt.grpc)
	}
	// Stop taking events before the module's background work stops:
	// handlers may depend on it, and an event taken now would fail and be
	// redelivered to this same, stopping, process.
	err = errors.Join(err, rt.bus.StopConsuming(shutdownCtx))
	cancelModule()
	err = errors.Join(err, group.Wait(), rt.bus.Close(shutdownCtx))

	return err
}

// stopGRPC lets calls in flight finish, until ctx ends.
func stopGRPC(ctx context.Context, s *grpc.Server) {
	done := make(chan struct{})
	go func() {
		s.GracefulStop()
		close(done)
	}()

	select {
	case <-done:
	case <-ctx.Done():
		s.Stop()
	}
}
