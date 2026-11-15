package bus

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/protobuf/proto"
)

// ErrClosed is returned when publishing to a bus that has been closed.
var ErrClosed = errors.New("bus: closed")

// MemoryOptions tunes the in-memory bus. Zero values take the defaults.
type MemoryOptions struct {
	// Workers is the number of goroutines delivering messages.
	Workers int
	// Buffer is how many deliveries may wait for a worker before Publish
	// blocks. Blocking is deliberate: it is backpressure, the same thing a
	// broker applies when a stream's limits are reached.
	Buffer int
	// MaxAttempts bounds delivery attempts before a message is dead-lettered.
	MaxAttempts int
	// Backoff returns the delay before the given redelivery attempt.
	Backoff func(attempt int) time.Duration
	// Logger receives dead-letter reports. Defaults to slog.Default.
	Logger *slog.Logger
}

const (
	defaultWorkers     = 16
	defaultBuffer      = 4096
	defaultMaxAttempts = 5
)

// DefaultBackoff is jittered exponential backoff from 100ms, capped at 10s.
func DefaultBackoff(attempt int) time.Duration {
	const (
		base    = 100 * time.Millisecond
		ceiling = 10 * time.Second
	)

	d := base << min(attempt-1, 16)
	d = min(d, ceiling)

	// Full jitter over the upper half, so retries from a burst of failures
	// do not arrive back in lockstep.
	return d/2 + rand.N(d/2+1)
}

// Memory is the monolith's bus.
//
// It is still asynchronous and still at-least-once, as
// docs/design/inter-module-communication.md requires: delivery happens on a
// worker pool, after Publish has returned, and a handler error causes
// redelivery. A subscriber that was accidentally relied upon to have run
// before the publisher returned would work here only by luck, exactly as it
// would against JetStream.
type Memory struct {
	opts MemoryOptions

	mu   sync.RWMutex
	subs map[string]map[string]*group

	queue    chan delivery
	inflight sync.WaitGroup
	workers  sync.WaitGroup
	closed   atomic.Bool
	stop     chan struct{}

	// scope records what is done on no module's behalf: Subscribe and
	// PublishMessage called on the bus itself rather than through Scoped.
	scope *scope
}

// scope is the telemetry one module's use of the bus records through: its
// tracer for the consumer spans of its subscriptions, and its meter for
// what it publishes and consumes.
type scope struct {
	tracer  trace.Tracer
	meter   metric.Meter
	metrics busMetrics
}

func newScope(tp trace.TracerProvider, mp metric.MeterProvider) *scope {
	if tp == nil {
		tp = otel.GetTracerProvider()
	}
	if mp == nil {
		mp = otel.GetMeterProvider()
	}

	meter := mp.Meter(instrumentationName)

	return &scope{
		tracer:  tp.Tracer(instrumentationName),
		meter:   meter,
		metrics: newBusMetrics(meter),
	}
}

const instrumentationName = "github.com/franco-grobler/streamy-backend/pkg/bus"

// subscription is one handler, and the scope of the module that registered
// it.
type subscription struct {
	handler Handler
	scope   *scope
}

// group is a set of handlers that compete for each message.
type group struct {
	name     string
	handlers []subscription
	next     atomic.Uint64
}

func (g *group) pick() subscription {
	n := g.next.Add(1)

	return g.handlers[int(n%uint64(len(g.handlers)))]
}

type delivery struct {
	msg   Message
	group *group
}

type busMetrics struct {
	published  metric.Int64Counter
	delivered  metric.Int64Counter
	failed     metric.Int64Counter
	deadLetter metric.Int64Counter
	lag        metric.Float64Histogram
}

// NewMemory builds an in-memory bus and starts its workers. Close stops it.
func NewMemory(opts MemoryOptions) *Memory {
	if opts.Workers <= 0 {
		opts.Workers = defaultWorkers
	}
	if opts.Buffer <= 0 {
		opts.Buffer = defaultBuffer
	}
	if opts.MaxAttempts <= 0 {
		opts.MaxAttempts = defaultMaxAttempts
	}
	if opts.Backoff == nil {
		opts.Backoff = DefaultBackoff
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}

	b := &Memory{
		opts:  opts,
		subs:  map[string]map[string]*group{},
		queue: make(chan delivery, opts.Buffer),
		stop:  make(chan struct{}),
		scope: newScope(nil, nil),
	}

	for range opts.Workers {
		b.workers.Go(b.work)
	}

	return b
}

func newBusMetrics(meter metric.Meter) busMetrics {
	// Instrument creation only fails on an invalid name, which these are
	// not, so the errors are dropped and a no-op instrument is used instead.
	published, _ := meter.Int64Counter("streamy.bus.published",
		metric.WithDescription("Messages published, by subject."))
	delivered, _ := meter.Int64Counter("streamy.bus.delivered",
		metric.WithDescription("Messages handled successfully, by subject and group."))
	failed, _ := meter.Int64Counter("streamy.bus.failed",
		metric.WithDescription("Handler failures that caused a redelivery."))
	deadLetter, _ := meter.Int64Counter("streamy.bus.dead_lettered",
		metric.WithDescription("Messages moved to <subject>.dlq after exhausting their attempts."))
	lag, _ := meter.Float64Histogram("streamy.bus.lag",
		metric.WithUnit("s"),
		metric.WithDescription("Time from an event occurring to a consumer handling it."))

	return busMetrics{
		published:  published,
		delivered:  delivered,
		failed:     failed,
		deadLetter: deadLetter,
		lag:        lag,
	}
}

// Scoped returns a view of the bus that records on behalf of one module:
// consumer spans of the subscriptions made through it are started on tp, and
// the bus metrics for what it publishes and consumes are recorded on mp. The
// view shares the bus; closing remains the owner's job.
func (b *Memory) Scoped(tp trace.TracerProvider, mp metric.MeterProvider) Bus {
	return scopedMemory{bus: b, scope: newScope(tp, mp)}
}

// scopedMemory is Memory as one module sees it.
type scopedMemory struct {
	bus   *Memory
	scope *scope
}

func (s scopedMemory) Subscribe(subject string, groupName string, handler Handler) error {
	return s.bus.subscribe(subject, groupName, handler, s.scope)
}

func (s scopedMemory) Publish(ctx context.Context, subject string, payload proto.Message) error {
	msg, err := NewMessage(ctx, subject, payload)
	if err != nil {
		return err
	}

	return s.bus.publishMessage(ctx, msg, s.scope)
}

func (s scopedMemory) PublishMessage(ctx context.Context, msg Message) error {
	return s.bus.publishMessage(ctx, msg, s.scope)
}

// Subscribe registers handler under group for subject.
func (b *Memory) Subscribe(subject string, groupName string, handler Handler) error {
	return b.subscribe(subject, groupName, handler, b.scope)
}

func (b *Memory) subscribe(subject string, groupName string, handler Handler, sc *scope) error {
	if subject == "" || groupName == "" || handler == nil {
		return fmt.Errorf("bus: subscribe needs a subject, a group and a handler")
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	groups, ok := b.subs[subject]
	if !ok {
		groups = map[string]*group{}
		b.subs[subject] = groups
	}

	g, ok := groups[groupName]
	if !ok {
		g = &group{name: groupName}
		groups[groupName] = g
	}
	g.handlers = append(g.handlers, subscription{handler: handler, scope: sc})

	return nil
}

// Publish encodes payload and delivers it to every group subscribed to
// subject.
func (b *Memory) Publish(ctx context.Context, subject string, payload proto.Message) error {
	msg, err := NewMessage(ctx, subject, payload)
	if err != nil {
		return err
	}

	return b.PublishMessage(ctx, msg)
}

// PublishMessage delivers a message whose envelope is already fixed. It
// returns once the message is queued, not once it is handled.
func (b *Memory) PublishMessage(ctx context.Context, msg Message) error {
	return b.publishMessage(ctx, msg, b.scope)
}

func (b *Memory) publishMessage(ctx context.Context, msg Message, sc *scope) error {
	if b.closed.Load() {
		return ErrClosed
	}

	b.mu.RLock()
	groups := make([]*group, 0, len(b.subs[msg.Subject]))
	for _, g := range b.subs[msg.Subject] {
		groups = append(groups, g)
	}
	b.mu.RUnlock()

	sc.metrics.published.Add(ctx, 1, metric.WithAttributes(
		attribute.String("messaging.destination.name", msg.Subject),
	))

	for _, g := range groups {
		m := msg
		m.Attempt = 1
		if err := b.enqueue(ctx, delivery{msg: m, group: g}); err != nil {
			return err
		}
	}

	return nil
}

func (b *Memory) enqueue(ctx context.Context, d delivery) error {
	b.inflight.Add(1)

	select {
	case b.queue <- d:
		return nil
	case <-ctx.Done():
		b.inflight.Done()
		return ctx.Err()
	case <-b.stop:
		b.inflight.Done()
		return ErrClosed
	}
}

func (b *Memory) work() {
	for {
		select {
		case d := <-b.queue:
			b.handle(d)
		case <-b.stop:
			return
		}
	}
}

func (b *Memory) handle(d delivery) {
	defer b.inflight.Done()

	msg := d.msg
	sub := d.group.pick()
	ctx, span := sub.scope.consumerSpan("memory", msg, d.group.name)

	err := b.invoke(ctx, sub.handler, msg)
	attrs := metric.WithAttributes(
		attribute.String("messaging.destination.name", msg.Subject),
		attribute.String("messaging.consumer.group.name", d.group.name),
	)

	if err == nil {
		sub.scope.metrics.delivered.Add(ctx, 1, attrs)
		sub.scope.metrics.lag.Record(ctx, time.Since(msg.OccurredAt).Seconds(), attrs)
		span.End()

		return
	}

	span.RecordError(err)
	span.End()
	sub.scope.metrics.failed.Add(ctx, 1, attrs)

	var permanent permanentError
	if errors.As(err, &permanent) || msg.Attempt >= b.opts.MaxAttempts {
		b.deadLetter(ctx, msg, d.group.name, err, sub.scope)
		return
	}

	b.redeliver(d)
}

// invoke runs the handler, turning a panic into an error so one bad message
// cannot take a worker down with it.
func (b *Memory) invoke(ctx context.Context, h Handler, msg Message) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("bus: handler panicked: %v", r)
		}
	}()

	return h(ctx, msg)
}

func (b *Memory) redeliver(d delivery) {
	delay := b.opts.Backoff(d.msg.Attempt)
	d.msg.Attempt++

	// The redelivery stays in flight while it waits, so Close drains it
	// rather than dropping it.
	b.inflight.Add(1)
	time.AfterFunc(delay, func() {
		defer b.inflight.Done()

		if err := b.enqueue(context.Background(), d); err != nil {
			b.opts.Logger.Warn("bus: redelivery dropped on close",
				"subject", d.msg.Subject, "event_id", d.msg.ID.String())
		}
	})
}

func (b *Memory) deadLetter(
	ctx context.Context,
	msg Message,
	groupName string,
	cause error,
	sc *scope,
) {
	sc.metrics.deadLetter.Add(ctx, 1, metric.WithAttributes(
		attribute.String("messaging.destination.name", msg.Subject),
		attribute.String("messaging.consumer.group.name", groupName),
	))
	b.opts.Logger.Error("bus: message dead-lettered",
		"subject", msg.Subject,
		"group", groupName,
		"event_id", msg.ID.String(),
		"attempts", msg.Attempt,
		"error", cause,
	)

	dlq := msg
	dlq.Subject = msg.Subject + DeadLetterSuffix
	dlq.Header = map[string]string{}
	for k, v := range msg.Header {
		dlq.Header[k] = v
	}
	dlq.Header["streamy-dlq-group"] = groupName
	dlq.Header["streamy-dlq-error"] = cause.Error()

	if err := b.publishMessage(ctx, dlq, sc); err != nil && !errors.Is(err, ErrClosed) {
		b.opts.Logger.Error("bus: failed to publish dead letter", "error", err)
	}
}

// consumerSpan starts the processing span, on the tracer of the subscribing
// module, as the consumer's own process would in micro-services. It links to
// the producer rather than nesting under it, because the consumer outlives
// the request that caused it; the in-memory and JetStream buses must give the
// span graph the same shape.
func (sc *scope) consumerSpan(
	system string,
	msg Message,
	groupName string,
) (context.Context, trace.Span) {
	producer := otel.GetTextMapPropagator().Extract(
		context.Background(), propagation.MapCarrier(msg.Header),
	)

	opts := []trace.SpanStartOption{
		trace.WithSpanKind(trace.SpanKindConsumer),
		trace.WithAttributes(
			attribute.String("messaging.system", system),
			attribute.String("messaging.operation.type", "process"),
			attribute.String("messaging.destination.name", msg.Subject),
			attribute.String("messaging.consumer.group.name", groupName),
			attribute.String("messaging.message.id", msg.ID.String()),
			attribute.Int("messaging.delivery.attempt", msg.Attempt),
		),
	}
	if sc := trace.SpanContextFromContext(producer); sc.IsValid() {
		opts = append(opts, trace.WithLinks(trace.Link{SpanContext: sc}))
	}

	// Baggage still flows; only the parent relationship is cut.
	ctx := trace.ContextWithSpanContext(producer, trace.SpanContext{})

	return sc.tracer.Start(ctx, "process "+msg.Subject, opts...)
}

// Close stops accepting messages, waits for queued and pending deliveries to
// finish or ctx to end, and stops the workers.
func (b *Memory) Close(ctx context.Context) error {
	if !b.closed.CompareAndSwap(false, true) {
		return nil
	}

	drained := make(chan struct{})
	go func() {
		b.inflight.Wait()
		close(drained)
	}()

	var err error
	select {
	case <-drained:
	case <-ctx.Done():
		err = fmt.Errorf("bus: close: %w", ctx.Err())
	}

	close(b.stop)
	b.workers.Wait()

	return err
}
