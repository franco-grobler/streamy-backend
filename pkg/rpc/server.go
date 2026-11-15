package rpc

import (
	"context"
	"log/slog"
	"runtime/debug"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/status"

	"github.com/franco-grobler/streamy-backend/pkg/telemetry"
)

// ServerOptions configure NewServer.
type ServerOptions struct {
	// Telemetry are the providing module's providers. Zero records through
	// the global providers.
	Telemetry telemetry.Providers
	// MaxConnectionAge is how long a client connection lives before the
	// server asks the client to reconnect, and so to re-resolve its target.
	// Zero leaves connections open indefinitely.
	MaxConnectionAge time.Duration
	// MaxConnectionAgeGrace is how long calls in flight on an aged-out
	// connection have to finish. Zero is gRPC's default, which is forever.
	MaxConnectionAgeGrace time.Duration
	// Logger receives recovered panics. Default slog.Default().
	Logger *slog.Logger
}

// NewServer returns a gRPC server instrumented on opts.Telemetry. Register a
// contract on it with that contract's Register.
func NewServer(opts ServerOptions) *grpc.Server {
	providers := opts.Telemetry.OrGlobal()

	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}

	return grpc.NewServer(
		grpc.StatsHandler(otelgrpc.NewServerHandler(
			otelgrpc.WithTracerProvider(providers.Tracer),
			otelgrpc.WithMeterProvider(providers.Meter),
		)),
		grpc.KeepaliveParams(keepalive.ServerParameters{
			MaxConnectionAge:      opts.MaxConnectionAge,
			MaxConnectionAgeGrace: opts.MaxConnectionAgeGrace,
		}),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{
			MinTime:             clientKeepalive.Time / 2,
			PermitWithoutStream: true,
		}),
		grpc.MaxRecvMsgSize(maxMessageSize),
		grpc.ChainUnaryInterceptor(recoverPanics(logger)),
	)
}

// recoverPanics turns a panic in a port into Internal, as the monolith's
// error middleware turns the same panic into a 500. Without it a panic in
// one call would end the provider's process, and every consumer's calls
// with it: a failure the monolith cannot have.
func recoverPanics(logger *slog.Logger) grpc.UnaryServerInterceptor {
	return func(
		ctx context.Context,
		req any,
		info *grpc.UnaryServerInfo,
		handler grpc.UnaryHandler,
	) (res any, err error) {
		defer func() {
			if p := recover(); p != nil {
				logger.ErrorContext(ctx, "panic serving a port call",
					"method", info.FullMethod, "panic", p, "stack", string(debug.Stack()))
				err = status.Error(codes.Internal, "internal error")
			}
		}()

		return handler(ctx, req)
	}
}
