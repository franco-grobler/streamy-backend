// Package resilience wraps every cross-module port call in the behaviour
// docs/design/inter-module-communication.md specifies: a deadline on every
// call, capped jittered retries for idempotent reads only, and a circuit
// breaker per remote port whose state is a metric.
//
// The wrappers are applied in both builds. Over gRPC they do real work; around
// a local adapter they never trip, but the code path is the same, so the two
// builds differ only in the transport and not in what surrounds it.
package resilience

import (
	"context"
	"errors"
	"math/rand/v2"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ErrOpen is returned without calling the port while its breaker is open.
var ErrOpen = status.Error(codes.Unavailable, "resilience: circuit breaker is open")

// Options tunes a Policy. Zero values take the defaults.
type Options struct {
	// Timeout is applied to each attempt when the caller's context has no
	// earlier deadline.
	Timeout time.Duration
	// Retries is how many times an idempotent read is retried after its first
	// attempt.
	Retries int
	// BaseBackoff is the first retry delay, doubled per attempt and jittered.
	BaseBackoff time.Duration
	// MaxBackoff caps a retry delay.
	MaxBackoff time.Duration
	// FailureThreshold is how many consecutive failures open the breaker.
	FailureThreshold int
	// Cooldown is how long the breaker stays open before letting one probe
	// through.
	Cooldown time.Duration
	// MeterProvider records the policy's metrics. A policy guards the calls
	// one module makes, so it is that module's, and the metrics carry the
	// caller's service.name, as they would from its own process. Nil uses
	// the global provider.
	MeterProvider metric.MeterProvider
}

func (o Options) withDefaults() Options {
	if o.Timeout <= 0 {
		o.Timeout = 2 * time.Second
	}
	if o.Retries < 0 {
		o.Retries = 0
	} else if o.Retries == 0 {
		o.Retries = 2
	}
	if o.BaseBackoff <= 0 {
		o.BaseBackoff = 25 * time.Millisecond
	}
	if o.MaxBackoff <= 0 {
		o.MaxBackoff = 500 * time.Millisecond
	}
	if o.FailureThreshold <= 0 {
		o.FailureThreshold = 5
	}
	if o.Cooldown <= 0 {
		o.Cooldown = 5 * time.Second
	}

	return o
}

// NoRetries is the Retries value that disables retrying.
const NoRetries = -1

type state int

const (
	closed state = iota
	open
	halfOpen
)

// Policy guards the calls to one port. It is safe for concurrent use.
type Policy struct {
	name string
	opts Options
	now  func() time.Time

	mu       sync.Mutex
	state    state
	failures int
	openedAt time.Time
	probing  bool
	probe    uint64 // ticket of the latest half-open probe

	calls metric.Int64Counter
	trips metric.Int64Counter
}

// New returns a policy for the port named name, e.g. "users".
func New(name string, opts Options) *Policy {
	p := &Policy{name: name, opts: opts.withDefaults(), now: time.Now}

	mp := p.opts.MeterProvider
	if mp == nil {
		mp = otel.GetMeterProvider()
	}

	meter := mp.Meter("github.com/franco-grobler/streamy-backend/pkg/resilience")
	p.calls, _ = meter.Int64Counter("streamy.port.calls",
		metric.WithDescription("Port calls, by port, operation and outcome."))
	p.trips, _ = meter.Int64Counter("streamy.port.breaker.opened",
		metric.WithDescription("Times a port's circuit breaker opened."))

	// The breaker's state is a metric, not just a log line, so an open
	// breaker is visible on the same dashboards as the latency it causes.
	gauge, _ := meter.Int64ObservableGauge("streamy.port.breaker.state",
		metric.WithDescription("0 closed, 1 open, 2 half-open."))
	_, _ = meter.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		p.mu.Lock()
		s := p.state
		p.mu.Unlock()
		o.ObserveInt64(
			gauge,
			int64(s),
			metric.WithAttributes(attribute.String("streamy.port", p.name)),
		)
		return nil
	}, gauge)

	return p
}

// Read calls fn as an idempotent read: retried on transient failure.
func Read[T any](
	ctx context.Context,
	p *Policy,
	op string,
	fn func(context.Context) (T, error),
) (T, error) {
	return call(ctx, p, op, p.opts.Retries, fn)
}

// Write calls fn as a write: never retried, because a write that timed out
// may still have happened.
func Write[T any](
	ctx context.Context,
	p *Policy,
	op string,
	fn func(context.Context) (T, error),
) (T, error) {
	return call(ctx, p, op, 0, fn)
}

func call[T any](
	ctx context.Context,
	p *Policy,
	op string,
	retries int,
	fn func(context.Context) (T, error),
) (T, error) {
	var zero T

	for attempt := 0; ; attempt++ {
		// A caller with no time left does not call: over gRPC such a call
		// never leaves the client, and it says nothing about the provider.
		if err := errOf(ctx); err != nil {
			p.record(ctx, op, "abandoned")
			return zero, status.FromContextError(err).Err()
		}

		ok, probe := p.allow()
		if !ok {
			p.record(ctx, op, "rejected")
			return zero, ErrOpen
		}

		attemptCtx, cancel := context.WithTimeout(ctx, p.opts.Timeout)
		res, err := fn(attemptCtx)
		// An answer after the deadline, the caller's or the policy's, counts
		// as none, as it does over gRPC, where the deadline ends the call. An
		// in-process call that ignores its context would otherwise succeed
		// late in the monolith where it fails in the micro-services build.
		if cerr := errOf(attemptCtx); err == nil && cerr != nil {
			res, err = zero, status.FromContextError(cerr).Err()
		}
		cancel()

		switch {
		case abandoned(ctx):
			// A call its caller cancelled says nothing about the provider:
			// it fails as Internal in process and as Canceled over gRPC,
			// and neither may open the breaker on every other caller. A
			// caller's deadline that expired does count: it is how a hung
			// provider usually shows up, because callers such as feed and
			// search set deadlines shorter than the policy's timeout.
			p.abandon(probe)
			p.record(ctx, op, "abandoned")
			return res, err
		case errOf(ctx) == nil && status.Code(err) == codes.Canceled:
			// Cancelled on the provider's side, or by this side's connection
			// closing, while the caller waits: no answer about the
			// provider's health either way.
			p.abandon(probe)
			p.record(ctx, op, "error")
			return res, err
		}

		// A call the caller's deadline ended is a failure, whatever the
		// provider's side made of it.
		transient := isTransient(err) || errOf(ctx) != nil
		p.report(ctx, transient, probe)

		switch {
		case err == nil:
			p.record(ctx, op, "ok")
			return res, nil
		case !transient:
			p.record(ctx, op, "error")
			return res, err
		case attempt >= retries || errOf(ctx) != nil:
			p.record(ctx, op, "failed")
			return res, err
		}

		p.record(ctx, op, "retried")
		if !sleep(ctx, p.backoff(attempt)) {
			return res, err
		}
	}
}

// errOf is ctx.Err(), with a deadline that has passed counted as exceeded
// even before the context's timer has fired, which on a busy machine can
// come after the call it bounds has returned.
func errOf(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
		return context.DeadlineExceeded
	}

	return nil
}

// deadlineSlack is how close to its deadline a cancellation counts as the
// deadline. Over gRPC the provider's side learns its caller's deadline has
// passed either from its own deadline or from the caller cancelling the
// call, whichever arrives first, and the two arrive about together.
const deadlineSlack = 10 * time.Millisecond

// abandoned reports whether ctx was cancelled by its caller rather than by
// its deadline, counting a cancellation at the deadline as the deadline.
func abandoned(ctx context.Context) bool {
	if !errors.Is(ctx.Err(), context.Canceled) {
		return false
	}
	deadline, ok := ctx.Deadline()

	return !ok || time.Until(deadline) > deadlineSlack
}

func (p *Policy) backoff(attempt int) time.Duration {
	d := min(p.opts.BaseBackoff<<min(attempt, 16), p.opts.MaxBackoff)
	return d/2 + rand.N(d/2+1)
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()

	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// isTransient reports whether a failure says something about the provider's
// health rather than the request. A NotFound or InvalidArgument is the
// provider working correctly, and must not open its breaker.
func isTransient(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}

	switch status.Code(err) {
	case codes.Unavailable,
		codes.DeadlineExceeded,
		codes.ResourceExhausted,
		codes.Aborted,
		codes.Internal,
		codes.Unknown:
		return true
	default:
		return false
	}
}

// allow reports whether a call may proceed, moving an open breaker to
// half-open once its cooldown has passed and admitting a single probe. A
// probe is identified by a non-zero ticket, so that only its own caller can
// release it.
func (p *Policy) allow() (ok bool, probe uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()

	switch p.state {
	case open:
		if p.now().Sub(p.openedAt) < p.opts.Cooldown {
			return false, 0
		}
		p.state = halfOpen
		return true, p.startProbe()
	case halfOpen:
		if p.probing {
			return false, 0
		}
		return true, p.startProbe()
	default:
		return true, 0
	}
}

func (p *Policy) startProbe() uint64 {
	p.probing = true
	p.probe++
	return p.probe
}

// abandon releases the half-open probe a cancelled call held, so the next
// call probes instead. It changes nothing for a call that was not the probe
// in flight, so it never lets a second probe out alongside another caller's.
func (p *Policy) abandon(probe uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if probe != 0 && probe == p.probe {
		p.probing = false
	}
}

// report feeds an outcome into the breaker. Only the probe decides a
// breaker that is not closed: the outcome of a call admitted before it
// opened says nothing about the provider since, so it neither closes it
// ahead of its cooldown nor pushes the cooldown back.
func (p *Policy) report(ctx context.Context, failed bool, probe uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.state != closed && (probe == 0 || probe != p.probe) {
		return
	}

	if !failed {
		p.state, p.failures, p.probing = closed, 0, false
		return
	}

	p.failures++
	if p.state == halfOpen || p.failures >= p.opts.FailureThreshold {
		if p.state != open {
			p.trips.Add(ctx, 1, metric.WithAttributes(attribute.String("streamy.port", p.name)))
		}
		p.state, p.openedAt, p.probing = open, p.now(), false
	}
}

func (p *Policy) record(ctx context.Context, op, outcome string) {
	p.calls.Add(ctx, 1, metric.WithAttributes(
		attribute.String("streamy.port", p.name),
		attribute.String("streamy.port.operation", op),
		attribute.String("outcome", outcome),
	))
}
