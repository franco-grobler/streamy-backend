package rpc_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/resolver"
	"google.golang.org/grpc/resolver/manual"
	"google.golang.org/grpc/status"

	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	"github.com/franco-grobler/streamy-backend/pkg/rpc"
	"github.com/franco-grobler/streamy-backend/pkg/telemetry"
)

// schemes makes each test's resolver scheme unique.
var schemes atomic.Int64

// users answers GetChannels through fn; the other methods are never called.
type users struct {
	userscontract.Port

	fn func(ctx context.Context) error
}

func (u users) GetChannels(
	ctx context.Context,
	_ *userscontract.GetChannelsRequest,
) (*userscontract.GetChannelsResponse, error) {
	if err := u.fn(ctx); err != nil {
		return nil, err
	}

	return &userscontract.GetChannelsResponse{}, nil
}

// start serves port with rpc.NewServer on a loopback port and returns its
// address.
func start(t *testing.T, opts rpc.ServerOptions, port userscontract.Port) string {
	t.Helper()

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	srv := rpc.NewServer(opts)
	userscontract.Register(srv, port)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	return lis.Addr().String()
}

// over returns a target that resolves to addrs, through a resolver of its
// own registered under a scheme unique to the test.
func over(t *testing.T, addrs ...string) string {
	t.Helper()

	r := manual.NewBuilderWithScheme(fmt.Sprintf("rpctest%d", schemes.Add(1)))
	state := resolver.State{}
	for _, a := range addrs {
		state.Addresses = append(state.Addresses, resolver.Address{Addr: a})
	}
	r.InitialState(state)
	resolver.Register(r)

	return r.Scheme() + ":///peers"
}

func dial(t *testing.T, target string, opts rpc.ClientOptions) userscontract.Port {
	t.Helper()

	conn, err := rpc.Dial(target, opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	return userscontract.NewClient(conn)
}

// A target resolving to several replicas must spread calls over all of them:
// gRPC's default pick_first would send every call to one, and adding replicas
// would add no capacity.
func TestDialSpreadsCallsOverEveryAddress(t *testing.T) {
	var mu sync.Mutex
	hits := map[int]int{}
	addrs := make([]string, 3)
	for i := range addrs {
		addrs[i] = start(t, rpc.ServerOptions{}, users{fn: func(context.Context) error {
			mu.Lock()
			defer mu.Unlock()
			hits[i]++
			return nil
		}})
	}

	port := dial(t, over(t, addrs...), rpc.ClientOptions{})

	for range 300 {
		_, err := port.GetChannels(t.Context(), &userscontract.GetChannelsRequest{})
		require.NoError(t, err)

		mu.Lock()
		all := len(hits) == len(addrs)
		mu.Unlock()
		if all {
			break
		}
	}

	mu.Lock()
	defer mu.Unlock()
	assert.Len(t, hits, len(addrs), "calls reached %v", hits)
}

// The provider's span continues the caller's trace, so a request that crosses
// services is one trace, as it is in the monolith.
func TestCallContinuesTheCallersTrace(t *testing.T) {
	otel.SetTextMapPropagator(propagation.TraceContext{})

	recorder := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
	providers := telemetry.Providers{Tracer: tp}

	seen := make(chan trace.SpanContext, 1)
	addr := start(t, rpc.ServerOptions{Telemetry: providers}, users{
		fn: func(ctx context.Context) error {
			seen <- trace.SpanContextFromContext(ctx)
			return nil
		},
	})
	port := dial(t, "passthrough:///"+addr, rpc.ClientOptions{Telemetry: providers})

	ctx, span := tp.Tracer("test").Start(t.Context(), "caller")
	_, err := port.GetChannels(ctx, &userscontract.GetChannelsRequest{})
	span.End()

	require.NoError(t, err)
	server := <-seen
	assert.Equal(t, span.SpanContext().TraceID(), server.TraceID())

	var kinds []trace.SpanKind
	for _, s := range recorder.Ended() {
		if s.Name() == "streamy.users.UsersService/GetChannels" {
			kinds = append(kinds, s.SpanKind())
		}
	}
	assert.ElementsMatch(t, []trace.SpanKind{trace.SpanKindClient, trace.SpanKindServer}, kinds)
}

// A server ages its connections out so clients re-resolve and find new
// replicas. Calls must keep succeeding while it does.
func TestCallsSurviveConnectionAgeing(t *testing.T) {
	addr := start(t, rpc.ServerOptions{
		MaxConnectionAge:      100 * time.Millisecond,
		MaxConnectionAgeGrace: 100 * time.Millisecond,
	}, users{fn: func(context.Context) error { return nil }})
	port := dial(t, "passthrough:///"+addr, rpc.ClientOptions{})

	deadline := time.Now().Add(time.Second)
	calls := 0
	for time.Now().Before(deadline) {
		_, err := port.GetChannels(t.Context(), &userscontract.GetChannelsRequest{})
		require.NoError(t, err, "call %d", calls)
		calls++
		time.Sleep(10 * time.Millisecond)
	}
	assert.Greater(t, calls, 10)
}

// lookup is a DNS that answers what the test says, or fails while down.
type lookup struct {
	mu    sync.Mutex
	addrs []string
	down  bool
}

func (l *lookup) set(down bool, addrs ...string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.down, l.addrs = down, addrs
}

func (l *lookup) host(context.Context, string) ([]string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.down || len(l.addrs) == 0 {
		return nil, errors.New("no such host")
	}
	return append([]string(nil), l.addrs...), nil
}

// listenOn serves port on ip at a fixed port, so a provider can move to a
// new address and keep its port, as a pod does.
func listenOn(t *testing.T, ip string, port int, p userscontract.Port) func() {
	t.Helper()

	lis, err := net.Listen("tcp", net.JoinHostPort(ip, fmt.Sprint(port)))
	require.NoError(t, err)
	srv := rpc.NewServer(rpc.ServerOptions{})
	userscontract.Register(srv, p)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	return srv.Stop
}

// secondLoopback is a loopback address besides 127.0.0.1 that port can be
// served on, for a provider to move to: 127.0.0.2 where all of 127/8 is
// loopback, as on Linux, or ::1 where only 127.0.0.1 of it is, as on macOS.
func secondLoopback(t *testing.T, port int) string {
	t.Helper()

	for _, ip := range []string{"127.0.0.2", "::1"} {
		lis, err := net.Listen("tcp", net.JoinHostPort(ip, fmt.Sprint(port)))
		if err == nil {
			require.NoError(t, lis.Close())
			return ip
		}
	}
	t.Skip("no loopback address besides 127.0.0.1 to move the provider to")

	return ""
}

func freePort(t *testing.T) int {
	t.Helper()

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := lis.Addr().(*net.TCPAddr).Port
	require.NoError(t, lis.Close())

	return port
}

func ok(context.Context) error { return nil }

// callsSucceedWithin reports how long it took for a call to succeed again.
func callsSucceedWithin(t *testing.T, port userscontract.Port, limit time.Duration) time.Duration {
	t.Helper()

	start := time.Now()
	for time.Since(start) < limit {
		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		_, err := port.GetChannels(ctx, &userscontract.GetChannelsRequest{})
		cancel()
		if err == nil {
			return time.Since(start)
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("calls did not succeed within %v", limit)

	return 0
}

// A provider that had no addresses (a headless Service with no ready pods)
// must be called again soon after it has some. gRPC's own resolver backs off
// for up to two minutes in between.
func TestCallsResumeSoonAfterAProviderComesBack(t *testing.T) {
	port := freePort(t)
	dns := &lookup{}
	dns.set(true)
	client := dial(
		t,
		fmt.Sprintf("dns:///users.test:%d", port),
		rpc.ClientOptions{Lookup: dns.host},
	)

	_, err := client.GetChannels(t.Context(), &userscontract.GetChannelsRequest{})
	require.Error(t, err)
	time.Sleep(3 * time.Second) // long enough for gRPC's resolver to back off past 3s

	listenOn(t, "127.0.0.1", port, users{fn: ok})
	dns.set(false, "127.0.0.1")

	assert.Less(t, callsSucceedWithin(t, client, 10*time.Second), 2*time.Second)
}

// A provider replaced by a pod at a new address (a rolling update of one
// replica) must be found as soon as the old one stops answering. gRPC's own
// resolver refuses to look again for 30 seconds.
func TestCallsFollowAProviderToANewAddress(t *testing.T) {
	port := freePort(t)
	dns := &lookup{}
	dns.set(false, "127.0.0.1")
	stopOld := listenOn(t, "127.0.0.1", port, users{fn: ok})
	client := dial(
		t,
		fmt.Sprintf("dns:///users.test:%d", port),
		rpc.ClientOptions{Lookup: dns.host},
	)
	callsSucceedWithin(t, client, 5*time.Second)

	next := secondLoopback(t, port)
	listenOn(t, next, port, users{fn: ok})
	dns.set(false, next)
	stopOld()

	assert.Less(t, callsSucceedWithin(t, client, 20*time.Second), 3*time.Second)
}

// A port that panics answers Internal and the provider keeps serving, as
// the monolith's error middleware turns the same panic into a 500.
func TestAPanickingPortAnswersInternal(t *testing.T) {
	var calls atomic.Int32
	addr := start(t, rpc.ServerOptions{}, users{fn: func(context.Context) error {
		if calls.Add(1) == 1 {
			panic("a bug in the port")
		}
		return nil
	}})
	client := dial(t, "passthrough:///"+addr, rpc.ClientOptions{})

	_, err := client.GetChannels(t.Context(), &userscontract.GetChannelsRequest{})
	assert.Equal(t, codes.Internal, status.Code(err))

	_, err = client.GetChannels(t.Context(), &userscontract.GetChannelsRequest{})
	assert.NoError(t, err, "the provider is still serving")
}

// A hydration answer can approach gRPC's default 4 MiB limit
// (GetViewerSignals at its configured caps is within 0.2% of it); the
// limit has headroom so the micro-services build does not fail where the
// monolith cannot.
func TestLargeAnswersCrossTheWire(t *testing.T) {
	big := &userscontract.GetChannelsResponse{Channels: map[string]*userscontract.Channel{}}
	for i := range 6000 {
		id := fmt.Sprintf("%036d", i)
		big.Channels[id] = &userscontract.Channel{Id: id, Title: strings.Repeat("t", 1000)}
	}
	srv := grpcServer(t, big)
	client := dial(t, "passthrough:///"+srv, rpc.ClientOptions{})

	res, err := client.GetChannels(t.Context(), &userscontract.GetChannelsRequest{})

	require.NoError(t, err)
	assert.Len(t, res.GetChannels(), 6000)
}

type fixed struct {
	userscontract.Port

	res *userscontract.GetChannelsResponse
}

func (f fixed) GetChannels(
	context.Context,
	*userscontract.GetChannelsRequest,
) (*userscontract.GetChannelsResponse, error) {
	return f.res, nil
}

func grpcServer(t *testing.T, res *userscontract.GetChannelsResponse) string {
	t.Helper()

	return start(t, rpc.ServerOptions{}, fixed{res: res})
}
