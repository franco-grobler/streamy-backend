package rpc

import (
	"context"
	"fmt"
	"net"
	"sync"
	"time"

	"google.golang.org/grpc/resolver"
)

// Polling intervals of the resolver: how often it looks again while it has
// addresses, while it has none, and at least how long it waits between
// lookups gRPC asks for.
const (
	resolveEvery = 10 * time.Second
	retryEvery   = time.Second
	minLookupGap = 500 * time.Millisecond
)

// pollingBuilder resolves dns:///host:port by looking the host up on a
// short, fixed schedule. It replaces gRPC's own DNS resolver for the
// connections Dial makes, because that one suits the services badly in the
// two moments the thesis measures: after a provider had no addresses (a
// headless Service with no ready pods) it backs off for up to two minutes
// before looking again, and it never looks more often than every 30
// seconds, so a provider replaced by a pod at a new address stays
// unreachable for up to half a minute after the old pod stops.
type pollingBuilder struct {
	lookup func(ctx context.Context, host string) ([]string, error)
}

func (pollingBuilder) Scheme() string { return "dns" }

func (b pollingBuilder) Build(
	target resolver.Target,
	cc resolver.ClientConn,
	_ resolver.BuildOptions,
) (resolver.Resolver, error) {
	host, port, err := net.SplitHostPort(target.Endpoint())
	if err != nil {
		return nil, fmt.Errorf("rpc: target %q needs host:port: %w", target.Endpoint(), err)
	}

	// An address needs no looking up.
	if net.ParseIP(host) != nil {
		err := cc.UpdateState(resolver.State{
			Addresses: []resolver.Address{{Addr: net.JoinHostPort(host, port)}},
		})
		return nopResolver{}, err
	}

	ctx, cancel := context.WithCancel(context.Background())
	r := &pollingResolver{
		host:   host,
		port:   port,
		cc:     cc,
		lookup: b.lookup,
		now:    make(chan struct{}, 1),
		cancel: cancel,
	}
	r.done.Add(1)
	go r.watch(ctx)

	return r, nil
}

type pollingResolver struct {
	host, port string
	cc         resolver.ClientConn
	lookup     func(ctx context.Context, host string) ([]string, error)
	now        chan struct{}
	cancel     context.CancelFunc
	done       sync.WaitGroup
}

// ResolveNow asks for a lookup, which gRPC does when a connection fails.
func (r *pollingResolver) ResolveNow(resolver.ResolveNowOptions) {
	select {
	case r.now <- struct{}{}:
	default:
	}
}

func (r *pollingResolver) Close() {
	r.cancel()
	r.done.Wait()
}

func (r *pollingResolver) watch(ctx context.Context) {
	defer r.done.Done()

	for {
		wait := r.resolve(ctx)
		last := time.Now()

		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		case <-r.now:
			timer.Stop()
			// However often gRPC asks, look no more than every minLookupGap.
			if gap := minLookupGap - time.Since(last); gap > 0 {
				select {
				case <-ctx.Done():
					return
				case <-time.After(gap):
				}
			}
		}
	}
}

// resolve looks the host up once, reports the result to gRPC, and returns
// how long to wait before looking again.
func (r *pollingResolver) resolve(ctx context.Context) time.Duration {
	lookupCtx, cancel := context.WithTimeout(ctx, retryEvery*5)
	ips, err := r.lookup(lookupCtx, r.host)
	cancel()
	if ctx.Err() != nil {
		return 0
	}
	if err == nil && len(ips) == 0 {
		err = fmt.Errorf("rpc: %s has no addresses", r.host)
	}
	if err != nil {
		r.cc.ReportError(err)
		return retryEvery
	}

	addrs := make([]resolver.Address, len(ips))
	for i, ip := range ips {
		addrs[i] = resolver.Address{Addr: net.JoinHostPort(ip, r.port)}
	}
	if err := r.cc.UpdateState(resolver.State{Addresses: addrs}); err != nil {
		return retryEvery
	}

	return resolveEvery
}

type nopResolver struct{}

func (nopResolver) ResolveNow(resolver.ResolveNowOptions) {}
func (nopResolver) Close()                                {}
