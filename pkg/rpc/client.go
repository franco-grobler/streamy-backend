package rpc

import (
	"context"
	"fmt"
	"net"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/keepalive"

	"github.com/franco-grobler/streamy-backend/pkg/telemetry"
)

// roundRobin balances over every address the target resolves to.
const roundRobin = `{"loadBalancingConfig": [{"round_robin": {}}]}`

// ClientOptions configure Dial.
type ClientOptions struct {
	// Telemetry are the calling module's providers. Zero records through the
	// global providers.
	Telemetry telemetry.Providers
	// Lookup resolves a host to its addresses. Default: the system
	// resolver. Tests stand a DNS of their own in.
	Lookup func(ctx context.Context, host string) ([]string, error)
}

// maxMessageSize is the largest message either end accepts. gRPC's default
// of 4 MiB leaves too little headroom for the largest hydration answers
// (GetViewerSignals at its configured caps is within 0.2% of it), and a call
// the monolith makes in process must not fail across the wire for size.
const maxMessageSize = 32 << 20

// keepalive pings an idle connection, so a peer that vanished without
// closing it (a partition, a lost node) is noticed in seconds rather than
// after TCP gives up. The server permits pings this often.
var clientKeepalive = keepalive.ClientParameters{
	Time:                20 * time.Second,
	Timeout:             10 * time.Second,
	PermitWithoutStream: true,
}

// Dial returns a connection to target, such as dns:///users:9090, for a
// contract's NewClient. A dns:/// target is resolved by pollingBuilder, not
// gRPC's own resolver; see there. It connects lazily: a service starts whether or not
// the services it calls are up yet, and a call made before one is fails
// with Unavailable, which the resilience policy treats as transient.
//
// Traffic is plaintext. Services talk inside one cluster network, and TLS
// between them would be a cost the monolith has no counterpart for.
func Dial(target string, opts ClientOptions) (*grpc.ClientConn, error) {
	providers := opts.Telemetry.OrGlobal()
	lookup := opts.Lookup
	if lookup == nil {
		lookup = net.DefaultResolver.LookupHost
	}

	conn, err := grpc.NewClient(target,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithResolvers(pollingBuilder{lookup: lookup}),
		grpc.WithDefaultServiceConfig(roundRobin),
		grpc.WithKeepaliveParams(clientKeepalive),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(maxMessageSize)),
		grpc.WithStatsHandler(otelgrpc.NewClientHandler(
			otelgrpc.WithTracerProvider(providers.Tracer),
			otelgrpc.WithMeterProvider(providers.Meter),
		)),
	)
	if err != nil {
		return nil, fmt.Errorf("rpc: dial %s: %w", target, err)
	}

	return conn, nil
}
