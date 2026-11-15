package bus

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"uuid"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/protobuf/proto"
)

// NATSOptions configure a NATS bus.
type NATSOptions struct {
	// URL is the server, e.g. nats://nats:4222.
	URL string
	// Name identifies the connection on the server, e.g. the module.
	Name string
	// Workers bounds the handlers running at once across every
	// subscription, as the in-memory bus's worker pool does. Default 16.
	Workers int
	// MaxAttempts is how many deliveries a message gets before it is
	// dead-lettered. Default 5.
	MaxAttempts int
	// MaxAge is how long a stream keeps an event, and so how far back a
	// consumer created later can read. Default 24h.
	MaxAge time.Duration
	// MaxBytes caps each stream's storage; the oldest events go first once
	// it is reached, read or not, so a group further behind than the cap
	// loses events. streamy.bus.consumer.pending shows how far behind each
	// group is. Zero is no cap.
	MaxBytes int64
	// AckWait is how long the broker waits for a handler before
	// redelivering. A running handler extends it as it works, up to ten
	// times over, so it bounds how long a crashed replica holds a message
	// rather than how long a handler may take. Default 30s.
	AckWait time.Duration
	// Backoff is the delay before redelivery attempt+1. Default
	// DefaultBackoff, as the in-memory bus.
	Backoff func(attempt int) time.Duration
	// Logger receives dead letters and broker errors. Default slog.Default().
	Logger *slog.Logger
}

const (
	defaultMaxAge  = 24 * time.Hour
	defaultAckWait = 30 * time.Second

	// duplicateWindow is how long the broker remembers an event_id, so an
	// outbox row relayed again after a crash is dropped.
	duplicateWindow = 2 * time.Minute

	// maxAckPending bounds the messages a consumer has out at once across
	// every replica of its group.
	maxAckPending = 256

	// pullExpiry is how long one pull request waits for messages. The
	// broker ends an idle pull a little before it; the client's own deadline
	// at pullExpiry ends a pull the two lost track of, which nats.go v1.55
	// does now and then under load, so such a pull stalls a subscription for
	// about two seconds rather than the library's default of thirty.
	pullExpiry = 2 * time.Second

	// handBackGrace is how long a stopping replica keeps receiving on a pull
	// it has open, so that a message the broker had already sent arrives and
	// is handed back rather than waiting out AckWait. It is also the delay
	// handed-back messages are redelivered after, longer than the broker
	// takes to learn the pull was cancelled, so none comes back into it. A
	// message the broker sends in the moment between the grace and the
	// cancellation reaching it waits out AckWait.
	handBackGrace = 100 * time.Millisecond

	// claimFor is how many AckWaits a message may wait for a worker, and
	// then how many its handler may take, with its claim extended. A message
	// held longer goes to another replica.
	claimFor = 10

	// setupTimeout bounds creating a stream or consumer, and resubscribing.
	setupTimeout = 10 * time.Second

	// publishTimeout bounds waiting for the broker to store a message.
	publishTimeout = 5 * time.Second

	// pendingTimeout bounds reading every subscription's consumer from the
	// broker for one metrics collection.
	pendingTimeout = 2 * time.Second

	headerEventID    = "Streamy-Event-Id"
	headerOccurredAt = "Streamy-Occurred-At"
)

// subjectPattern is streamy.<module>.<rest>, where the module names the
// stream the subject belongs to. Underscores are refused, because a consumer
// is named after its subject with dots as underscores, and two subjects must
// not share a name.
var subjectPattern = regexp.MustCompile(`^streamy\.([a-z]+)(\.[a-z0-9-]+)+$`)

// groupPattern keeps a group usable, and unambiguous, in a consumer name.
var groupPattern = regexp.MustCompile(`^[a-z0-9-]+$`)

// NATS is the bus of the micro-services build: the same contract as Memory
// (at-least-once, unordered, redelivered with backoff, dead-lettered after
// MaxAttempts) over NATS JetStream, so that events survive a process and
// reach every replica of a consumer.
//
// Each module's events are a stream, STREAMY_<MODULE>, holding
// streamy.<module>.>, created by whichever process first needs it. A
// (group, subject) pair is a durable consumer that every replica of the group
// shares, so replicas compete for its messages. A consumer created after
// events were published reads them from the start of the stream: services
// start in no particular order, and the processed-event table every consumer
// keeps makes the replay harmless.
//
// A replica pulls messages only while it has workers free, sharing those
// among the subscriptions with traffic, and a subscription that was idle
// asks for one message at a time. So a slow replica sits on few messages a
// faster one could handle: at most one per idle subscription that receives
// one while its workers are busy. A replica that stops hands back everything
// it has not started. A subscription holds no worker while it waits for
// messages; an idle one renews its pull about every two seconds.
type NATS struct {
	opts  NATSOptions
	nc    *nats.Conn
	js    jetstream.JetStream
	scope *scope
	slots chan struct{}

	streams sync.Map // stream name -> struct{}, once created or updated

	mu        sync.Mutex
	closed    bool
	consuming bool
	stopping  chan struct{}
	subs      []*natsSub

	// watched is the pending gauge's registration, per scope. Its own lock,
	// never held with mu, because the gauge's callback takes mu and the
	// metrics SDK holds its own lock both while registering and while
	// calling back.
	watchMu sync.Mutex
	watched map[*scope]metric.Registration

	// active is how many subscriptions received messages on their last pull.
	active atomic.Int64

	loops    sync.WaitGroup // one per subscription
	inflight sync.WaitGroup // one per running handler
}

var (
	_ Bus            = (*NATS)(nil)
	_ BatchPublisher = (*NATS)(nil)
)

// natsSub is one consumer and the loop feeding its handler. Only that loop
// uses consumer and received once it has started; the pending gauge reads
// the rest.
type natsSub struct {
	stream, module, subject, group string
	handler                        Handler
	scope                          *scope
	config                         jetstream.ConsumerConfig
	consumer                       jetstream.Consumer
	received                       int // on the last pull
}

// NewNATS connects to the server at opts.URL. It fails if the server cannot
// be reached or has no JetStream, so a service that cannot carry events does
// not start; once connected, it reconnects for as long as it runs.
func NewNATS(ctx context.Context, opts NATSOptions) (*NATS, error) {
	if opts.Workers <= 0 {
		opts.Workers = defaultWorkers
	}
	if opts.MaxAttempts <= 0 {
		opts.MaxAttempts = defaultMaxAttempts
	}
	if opts.MaxAge <= 0 {
		opts.MaxAge = defaultMaxAge
	}
	if opts.AckWait <= 0 {
		opts.AckWait = defaultAckWait
	}
	if opts.Backoff == nil {
		opts.Backoff = DefaultBackoff
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}

	logger := opts.Logger
	nc, err := nats.Connect(opts.URL,
		nats.Name(opts.Name),
		nats.MaxReconnects(-1),
		nats.ReconnectWait(500*time.Millisecond),
		nats.DisconnectErrHandler(func(_ *nats.Conn, err error) {
			if err != nil {
				logger.Warn("bus: disconnected from nats", "error", err)
			}
		}),
		nats.ReconnectHandler(func(*nats.Conn) {
			logger.Info("bus: reconnected to nats")
		}),
	)
	if err != nil {
		return nil, fmt.Errorf("bus: connect to nats: %w", err)
	}

	js, err := jetstream.New(nc, jetstream.WithPublishAsyncTimeout(publishTimeout))
	if err != nil {
		nc.Close()
		return nil, fmt.Errorf("bus: jetstream: %w", err)
	}
	if _, err := js.AccountInfo(ctx); err != nil {
		nc.Close()
		return nil, fmt.Errorf("bus: jetstream unavailable: %w", err)
	}

	return &NATS{
		opts:      opts,
		nc:        nc,
		js:        js,
		scope:     newScope(nil, nil),
		slots:     make(chan struct{}, opts.Workers),
		consuming: true,
		stopping:  make(chan struct{}),
	}, nil
}

// Connected reports whether the bus holds a connection to the server.
func (b *NATS) Connected() bool {
	b.mu.Lock()
	defer b.mu.Unlock()

	return !b.closed && b.nc.IsConnected()
}

// Scoped returns the bus with its consumer spans and bus metrics recorded on
// tp and mp; see the package function Scoped.
func (b *NATS) Scoped(tp trace.TracerProvider, mp metric.MeterProvider) Bus {
	return scopedNATS{bus: b, scope: newScope(tp, mp)}
}

type scopedNATS struct {
	bus   *NATS
	scope *scope
}

func (s scopedNATS) Subscribe(subject string, group string, handler Handler) error {
	return s.bus.subscribe(subject, group, handler, s.scope)
}

func (s scopedNATS) Publish(ctx context.Context, subject string, payload proto.Message) error {
	msg, err := NewMessage(ctx, subject, payload)
	if err != nil {
		return err
	}

	return s.bus.publishMessage(ctx, msg, s.scope)
}

func (s scopedNATS) PublishMessage(ctx context.Context, msg Message) error {
	return s.bus.publishMessage(ctx, msg, s.scope)
}

func (s scopedNATS) PublishMessages(ctx context.Context, msgs []Message) []error {
	return s.bus.publishMessages(ctx, msgs, s.scope)
}

// Publish announces payload on subject now.
func (b *NATS) Publish(ctx context.Context, subject string, payload proto.Message) error {
	msg, err := NewMessage(ctx, subject, payload)
	if err != nil {
		return err
	}

	return b.publishMessage(ctx, msg, b.scope)
}

// PublishMessage publishes msg with the envelope it already has, waiting for
// the broker to store it.
func (b *NATS) PublishMessage(ctx context.Context, msg Message) error {
	return b.publishMessage(ctx, msg, b.scope)
}

// PublishMessages publishes every message without waiting for each to be
// stored before sending the next, then waits for all of them: one round
// trip for the batch rather than one per message.
func (b *NATS) PublishMessages(ctx context.Context, msgs []Message) []error {
	return b.publishMessages(ctx, msgs, b.scope)
}

// Subscribe consumes subject as group, starting now.
func (b *NATS) Subscribe(subject string, group string, handler Handler) error {
	return b.subscribe(subject, group, handler, b.scope)
}

func (b *NATS) publishMessage(ctx context.Context, msg Message, sc *scope) error {
	return b.publishMessages(ctx, []Message{msg}, sc)[0]
}

func (b *NATS) publishMessages(ctx context.Context, msgs []Message, sc *scope) []error {
	errs := make([]error, len(msgs))
	futures := make([]jetstream.PubAckFuture, len(msgs))

	if b.isClosed() {
		for i := range errs {
			errs[i] = ErrClosed
		}
		return errs
	}

	for i, msg := range msgs {
		err := ctx.Err()
		var stream, module string
		if err == nil {
			stream, module, err = streamOf(msg.Subject)
		}
		if err == nil {
			err = b.ensureStream(ctx, stream, module)
		}
		if err == nil {
			futures[i], err = b.js.PublishMsgAsync(
				toNATS(msg),
				jetstream.WithMsgID(msg.ID.String()),
			)
		}
		if err != nil {
			errs[i] = fmt.Errorf("bus: publish %s: %w", msg.Subject, err)
		}
	}

	for i, f := range futures {
		if f == nil {
			continue
		}

		// An acknowledgement already in hand counts, whatever ctx says: a
		// stored message reported as failed would be relayed again.
		var err error
		select {
		case <-f.Ok():
		case err = <-f.Err():
		default:
			select {
			case <-f.Ok():
			case err = <-f.Err():
			case <-ctx.Done():
				err = ctx.Err()
			}
		}

		if err != nil {
			b.forgetStreamIfGone(msgs[i].Subject, err)
			errs[i] = fmt.Errorf("bus: publish %s: %w", msgs[i].Subject, err)
			continue
		}
		sc.metrics.published.Add(ctx, 1, metric.WithAttributes(
			attribute.String("messaging.destination.name", msgs[i].Subject),
		))
	}

	return errs
}

// forgetStreamIfGone drops a stream from the cache when the broker says it
// is not there, so the next publish creates it again: a stream deleted
// between experiment runs comes back by itself.
func (b *NATS) forgetStreamIfGone(subject string, err error) {
	if !errors.Is(err, nats.ErrNoResponders) && !errors.Is(err, jetstream.ErrNoStreamResponse) &&
		!errors.Is(err, jetstream.ErrStreamNotFound) {
		return
	}
	if stream, _, serr := streamOf(subject); serr == nil {
		b.streams.Delete(stream)
	}
}

// ensureStream creates or updates a module's stream the first time this
// process needs it. Every process declares the same configuration, so the
// update a later process makes changes nothing.
func (b *NATS) ensureStream(ctx context.Context, stream, module string) error {
	if _, ok := b.streams.Load(stream); ok {
		return nil
	}

	ctx, cancel := context.WithTimeout(ctx, setupTimeout)
	defer cancel()

	maxBytes := b.opts.MaxBytes
	if maxBytes <= 0 {
		maxBytes = -1
	}

	_, err := b.js.CreateOrUpdateStream(ctx, jetstream.StreamConfig{
		Name:        stream,
		Description: "Events published by the " + module + " module.",
		Subjects:    []string{"streamy." + module + ".>"},
		Retention:   jetstream.LimitsPolicy,
		Discard:     jetstream.DiscardOld,
		Storage:     jetstream.FileStorage,
		MaxAge:      b.opts.MaxAge,
		MaxBytes:    maxBytes,
		Duplicates:  duplicateWindow,
	})
	if err != nil {
		return fmt.Errorf("stream %s: %w", stream, err)
	}
	b.streams.Store(stream, struct{}{})

	return nil
}

func (b *NATS) subscribe(subject string, group string, handler Handler, sc *scope) error {
	if handler == nil || !groupPattern.MatchString(group) {
		return errors.New("bus: subscribe needs a subject, a group of [a-z0-9-] and a handler")
	}
	stream, module, err := streamOf(subject)
	if err != nil {
		return err
	}

	sub := &natsSub{
		stream:  stream,
		module:  module,
		subject: subject,
		group:   group,
		handler: handler,
		scope:   sc,
		config: jetstream.ConsumerConfig{
			Durable:       group + "__" + strings.ReplaceAll(subject, ".", "_"),
			Description:   group + " consuming " + subject,
			FilterSubject: subject,
			DeliverPolicy: jetstream.DeliverAllPolicy,
			AckPolicy:     jetstream.AckExplicitPolicy,
			AckWait:       b.opts.AckWait,
			// Attempts are counted here, so the broker never gives up on
			// its own: a message is terminated only after its dead letter is
			// stored.
			MaxDeliver:    -1,
			MaxAckPending: maxAckPending,
		},
	}

	consumer, err := b.consume(context.Background(), sub)
	if err != nil {
		return err
	}
	sub.consumer = consumer

	b.mu.Lock()
	if b.closed || !b.consuming {
		b.mu.Unlock()
		return ErrClosed
	}
	b.subs = append(b.subs, sub)
	b.loops.Add(1)
	go b.loop(sub)
	b.mu.Unlock()

	b.watchPending(sc)

	return nil
}

// watchPending reports, for every subscription made through sc, how many of
// its group's messages the broker holds unacknowledged: not yet delivered,
// or delivered and not settled. It is read from the broker at each
// collection rather than from what is delivered, so a consumer that has
// stalled shows too, before the stream's limits evict what it has not read.
// b.mu must not be held.
func (b *NATS) watchPending(sc *scope) {
	b.watchMu.Lock()
	defer b.watchMu.Unlock()

	if _, ok := b.watched[sc]; ok || b.isClosed() {
		return
	}

	gauge, err := sc.meter.Int64ObservableGauge("streamy.bus.consumer.pending",
		metric.WithDescription(
			"Messages the broker holds for a group unacknowledged: undelivered, or delivered and not settled.",
		))
	if err != nil {
		return
	}
	reg, err := sc.meter.RegisterCallback(func(ctx context.Context, o metric.Observer) error {
		ctx, cancel := context.WithTimeout(ctx, pendingTimeout)
		defer cancel()

		for _, sub := range b.subscriptionsOf(sc) {
			consumer, err := b.js.Consumer(ctx, sub.stream, sub.config.Durable)
			if err != nil {
				continue
			}
			info := consumer.CachedInfo()
			o.ObserveInt64(gauge, int64(info.NumPending)+int64(info.NumAckPending),
				metric.WithAttributes(
					attribute.String("messaging.destination.name", sub.subject),
					attribute.String("messaging.consumer.group.name", sub.group),
				))
		}

		return nil
	}, gauge)
	if err != nil {
		return
	}
	if b.watched == nil {
		b.watched = map[*scope]metric.Registration{}
	}
	b.watched[sc] = reg
}

func (b *NATS) subscriptionsOf(sc *scope) []*natsSub {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.closed {
		return nil
	}
	var subs []*natsSub
	for _, sub := range b.subs {
		if sub.scope == sc {
			subs = append(subs, sub)
		}
	}

	return subs
}

// consume creates the subscription's consumer, if it does not exist.
func (b *NATS) consume(ctx context.Context, sub *natsSub) (jetstream.Consumer, error) {
	ctx, cancel := context.WithTimeout(ctx, setupTimeout)
	defer cancel()

	if err := b.ensureStream(ctx, sub.stream, sub.module); err != nil {
		return nil, fmt.Errorf("bus: subscribe %s: %w", sub.subject, err)
	}
	consumer, err := b.js.CreateOrUpdateConsumer(ctx, sub.stream, sub.config)
	if err != nil {
		return nil, fmt.Errorf("bus: subscribe %s as %s: %w", sub.subject, sub.group, err)
	}

	return consumer, nil
}

// loop feeds a subscription's messages to the workers until the bus stops
// consuming. It pulls only while a worker is free, and holds no worker
// while it waits for messages: a subscription takes a worker only to run
// its handler.
func (b *NATS) loop(sub *natsSub) {
	defer b.loops.Done()
	defer b.setReceived(sub, 0)

	for failures := 0; ; {
		free, ok := b.awaitWorker()
		if !ok {
			return
		}

		received, err := b.pull(sub, b.pullSize(sub, free))
		b.setReceived(sub, received)
		if b.isStopping() {
			return
		}
		if err == nil {
			failures = 0
			continue
		}

		failures++
		if !b.recover(sub, err, failures) {
			return
		}
	}
}

// awaitWorker waits until a worker is free, without taking it, and returns
// how many are. It returns false once the bus stops consuming.
func (b *NATS) awaitWorker() (int, bool) {
	select {
	case b.slots <- struct{}{}:
		<-b.slots
	case <-b.stopping:
		return 0, false
	}

	return max(cap(b.slots)-len(b.slots), 1), true
}

// pullSize is how many messages a subscription asks for. One, if its last
// pull brought none: an idle subscription then holds at most one message
// that arrives while another has taken the workers. Otherwise twice what it
// last received, so a backlog is drained in growing batches, up to its
// share of the free workers among the subscriptions with traffic.
func (b *NATS) pullSize(sub *natsSub, free int) int {
	if sub.received == 0 {
		return 1
	}
	share := max(free/int(max(b.active.Load(), 1)), 1)

	return min(2*sub.received, share)
}

// setReceived records how many messages sub's last pull brought, and keeps
// the count of subscriptions with traffic.
func (b *NATS) setReceived(sub *natsSub, n int) {
	switch {
	case sub.received == 0 && n > 0:
		b.active.Add(1)
	case sub.received > 0 && n == 0:
		b.active.Add(-1)
	}
	sub.received = n
}

// held is a message waiting for a worker, and the claim that keeps the
// broker from redelivering it meanwhile.
type held struct {
	msg   jetstream.Msg
	claim *claim
}

// pull asks the broker for up to n messages and claims each one as it
// arrives, so that one waiting for a worker is neither redelivered nor
// charged an attempt it never had, and hands it to a worker as one frees up.
// It returns how many messages arrived, once the pull has ended and every
// message has a worker, or the bus stops consuming.
func (b *NATS) pull(sub *natsSub, n int) (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), pullExpiry)
	// Ending the pull unsubscribes its inbox, so the broker drops it rather
	// than deliver to it.
	defer cancel()

	batch, err := sub.consumer.Fetch(n, jetstream.FetchContext(ctx))
	if err != nil {
		return 0, err
	}

	var queue []held
	received := 0
	msgs := batch.Messages()

	for msgs != nil || len(queue) > 0 {
		if b.isStopping() {
			b.handBack(queue, msgs, cancel)
			return received, nil
		}

		var slots chan<- struct{}
		if len(queue) > 0 {
			slots = b.slots
		}

		select {
		case m, ok := <-msgs:
			if !ok {
				msgs = nil
				continue
			}
			received++
			queue = append(queue, held{msg: m, claim: b.keepClaim(m)})
		case slots <- struct{}{}:
			h := queue[0]
			queue = queue[1:]
			b.inflight.Add(1)
			go func() {
				defer b.inflight.Done()
				defer func() { <-b.slots }()

				b.handle(h.msg, sub, h.claim)
			}()
		case <-b.stopping:
		}
	}

	// The broker ends an idle pull just before its deadline; the client's
	// own deadline is the backstop for a pull the two lost track of.
	if err := batch.Error(); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		return received, err
	}

	return received, nil
}

// handBack returns the messages a stopping replica holds but has not
// started, so another replica takes them now rather than after AckWait:
// those queued, and any the broker sends to the pull within handBackGrace.
// It cancels the pull before returning any, and returns them with a delay of
// handBackGrace, so that none is redelivered into the pull it came from,
// where every return would count as another delivery.
func (b *NATS) handBack(queue []held, msgs <-chan jetstream.Msg, cancel func()) {
	var late []jetstream.Msg
	collect := func(m jetstream.Msg) { late = append(late, m) }

	grace := time.NewTimer(handBackGrace)
	defer grace.Stop()
	drain(msgs, grace.C, collect)

	cancel()
	// What reached the pull's buffer before it was cancelled. The channel
	// closes once the cancellation is seen.
	closing := time.NewTimer(time.Second)
	defer closing.Stop()
	drain(msgs, closing.C, collect)

	for _, h := range queue {
		h.claim.release()
		_ = h.msg.NakWithDelay(handBackGrace)
	}
	for _, m := range late {
		_ = m.NakWithDelay(handBackGrace)
	}
}

// drain receives from msgs until it closes or until fires.
func drain(msgs <-chan jetstream.Msg, until <-chan time.Time, each func(jetstream.Msg)) {
	for msgs != nil {
		select {
		case m, ok := <-msgs:
			if !ok {
				return
			}
			each(m)
		case <-until:
			return
		}
	}
}

// recover handles a failed pull. A consumer or stream that was deleted is
// created again; anything else is logged and pulling goes on after a
// backoff. It returns false once the bus stops.
func (b *NATS) recover(sub *natsSub, err error, failures int) bool {
	// A pull for a consumer that does not exist reaches no one.
	gone := errors.Is(err, nats.ErrNoResponders) ||
		errors.Is(err, jetstream.ErrConsumerDeleted) ||
		errors.Is(err, jetstream.ErrConsumerNotFound)
	if !gone {
		b.opts.Logger.Warn("bus: consume", "subject", sub.subject, "group", sub.group, "error", err)
		return b.wait(b.opts.Backoff(failures))
	}

	b.streams.Delete(sub.stream)
	for attempt := 1; ; attempt++ {
		b.opts.Logger.Warn("bus: consumer is gone; subscribing again",
			"subject", sub.subject, "group", sub.group, "error", err)
		if !b.wait(b.opts.Backoff(attempt)) {
			return false
		}

		consumer, cerr := b.consume(context.Background(), sub)
		if cerr == nil {
			sub.consumer = consumer
			return !b.isStopping()
		}
		err = cerr
	}
}

// wait sleeps for d, and reports false if the bus stops consuming first.
func (b *NATS) wait(d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()

	select {
	case <-t.C:
		return true
	case <-b.stopping:
		return false
	}
}

// claim keeps the broker from redelivering a message this replica holds,
// telling it every half AckWait that the message is still in hand: first
// while it waits for a worker, then while its handler runs. Each of the two
// may last claimFor AckWaits; past that the claim lapses and the broker may
// give the message to another replica.
type claim struct {
	started  chan struct{}
	done     chan struct{}
	finished chan struct{}
	once     sync.Once
}

func (b *NATS) keepClaim(m jetstream.Msg) *claim {
	c := &claim{
		started:  make(chan struct{}),
		done:     make(chan struct{}),
		finished: make(chan struct{}),
	}
	budget := claimFor * b.opts.AckWait

	go func() {
		defer close(c.finished)
		ticker := time.NewTicker(b.opts.AckWait / 2)
		defer ticker.Stop()
		deadline := time.NewTimer(budget)
		defer deadline.Stop()

		tick, started := ticker.C, c.started
		for {
			select {
			case <-c.done:
				return
			case <-started:
				// The handler gets a budget of its own.
				started = nil
				tick = ticker.C
				deadline.Reset(budget)
			case <-deadline.C:
				tick = nil
			case <-tick:
				_ = m.InProgress()
			}
		}
	}()

	return c
}

// start marks the handler as started, renewing the claim's budget.
func (c *claim) start() { close(c.started) }

// release ends the claim and waits until it has sent its last progress
// report, so none reaches the broker after the message is settled and
// undoes a redelivery delay.
func (c *claim) release() {
	c.once.Do(func() { close(c.done) })
	<-c.finished
}

// handle runs the handler for m and settles it. The claim pull took on m
// when it arrived is released before m is settled.
func (b *NATS) handle(m jetstream.Msg, sub *natsSub, c *claim) {
	release := c.release
	meta, err := m.Metadata()
	if err != nil {
		release()
		// Not a JetStream message; nothing to acknowledge.
		b.opts.Logger.Error("bus: message without metadata", "subject", m.Subject(), "error", err)
		return
	}

	msg, err := fromNATS(m, int(meta.NumDelivered))
	if err != nil {
		release()
		b.giveUp(context.Background(), m, meta, sub, msg, Permanent(err))
		return
	}
	// A message redelivered after its last attempt (its dead letter could
	// not be stored, or a replica died holding it) is not handled again.
	if msg.Attempt > b.opts.MaxAttempts {
		release()
		b.giveUp(context.Background(), m, meta, sub, msg, errors.New("attempts exhausted"))
		return
	}

	c.start()
	ctx, span := sub.scope.consumerSpan("nats", msg, sub.group)
	err = invoke(ctx, sub.handler, msg)
	release()

	attrs := metric.WithAttributes(
		attribute.String("messaging.destination.name", msg.Subject),
		attribute.String("messaging.consumer.group.name", sub.group),
	)

	if err == nil {
		sub.scope.metrics.delivered.Add(ctx, 1, attrs)
		sub.scope.metrics.lag.Record(ctx, time.Since(msg.OccurredAt).Seconds(), attrs)
		span.End()
		if err := m.Ack(); err != nil {
			b.opts.Logger.Warn("bus: ack", "subject", msg.Subject, "group", sub.group, "error", err)
		}
		return
	}

	span.RecordError(err)
	span.End()
	sub.scope.metrics.failed.Add(ctx, 1, attrs)

	var permanent permanentError
	if errors.As(err, &permanent) || msg.Attempt >= b.opts.MaxAttempts {
		b.giveUp(ctx, m, meta, sub, msg, err)
		return
	}

	_ = m.NakWithDelay(b.opts.Backoff(msg.Attempt))
}

// giveUp stores the message on <subject>.dlq and then terminates it, so the
// broker stops redelivering only once the dead letter is safe. If the dead
// letter cannot be stored, the message is redelivered and tried again.
func (b *NATS) giveUp(
	ctx context.Context,
	m jetstream.Msg,
	meta *jetstream.MsgMetadata,
	sub *natsSub,
	msg Message,
	cause error,
) {
	attrs := metric.WithAttributes(
		attribute.String("messaging.destination.name", m.Subject()),
		attribute.String("messaging.consumer.group.name", sub.group),
	)
	sub.scope.metrics.deadLetter.Add(ctx, 1, attrs)
	b.opts.Logger.Error("bus: message dead-lettered",
		"subject", m.Subject(),
		"group", sub.group,
		"event_id", msg.ID.String(),
		"attempts", meta.NumDelivered,
		"error", cause,
	)

	dlq := nats.NewMsg(m.Subject() + DeadLetterSuffix)
	dlq.Data = m.Data()
	for k, v := range m.Headers() {
		if k != jetstream.MsgIDHeader {
			dlq.Header[k] = v
		}
	}
	dlq.Header["streamy-dlq-group"] = []string{sub.group}
	dlq.Header["streamy-dlq-error"] = []string{cause.Error()}

	// One dead letter per stored message and group, however often this is
	// retried: the stream drops a repeat of the ID.
	id := fmt.Sprintf("%s.%d.%s.dlq", sub.stream, meta.Sequence.Stream, sub.group)
	pubCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), setupTimeout)
	defer cancel()

	if _, err := b.js.PublishMsg(pubCtx, dlq, jetstream.WithMsgID(id)); err != nil {
		b.opts.Logger.Error(
			"bus: failed to publish dead letter",
			"subject",
			m.Subject(),
			"error",
			err,
		)
		_ = m.NakWithDelay(b.opts.Backoff(int(meta.NumDelivered)))

		return
	}
	sub.scope.metrics.published.Add(ctx, 1, metric.WithAttributes(
		attribute.String("messaging.destination.name", dlq.Subject),
	))

	_ = m.Term()
}

// StopConsuming stops taking messages, hands back those taken but not
// started, and waits until ctx ends for the handlers still running. A
// service calls it before stopping its module's background work, which
// handlers may depend on, and Close calls it if the service did not.
// Publishing goes on until Close.
func (b *NATS) StopConsuming(ctx context.Context) error {
	b.mu.Lock()
	if !b.consuming {
		b.mu.Unlock()
		return nil
	}
	b.consuming = false
	close(b.stopping)
	b.mu.Unlock()

	stopped := make(chan struct{})
	go func() {
		// Every loop has exited before the handlers are waited for, so no
		// handler can start once the wait has begun.
		b.loops.Wait()
		b.inflight.Wait()
		close(stopped)
	}()

	select {
	case <-stopped:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("bus: stop consuming: %w", ctx.Err())
	}
}

// Close stops consuming as StopConsuming does, then closes the connection.
// Messages not yet handled stay with the broker for another replica, or for
// this service's next start.
func (b *NATS) Close(ctx context.Context) error {
	err := b.StopConsuming(ctx)

	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return err
	}
	b.closed = true
	b.mu.Unlock()

	b.watchMu.Lock()
	watched := b.watched
	b.watched = nil
	b.watchMu.Unlock()
	for _, reg := range watched {
		_ = reg.Unregister()
	}

	if flushErr := b.nc.FlushTimeout(time.Second); flushErr != nil && err == nil &&
		b.nc.IsConnected() {
		err = fmt.Errorf("bus: close: %w", flushErr)
	}
	b.nc.Close()

	return err
}

func (b *NATS) isClosed() bool {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.closed
}

func (b *NATS) isStopping() bool {
	select {
	case <-b.stopping:
		return true
	default:
		return false
	}
}

// streamOf returns the stream holding subject and the module it is named
// after, or an error if subject is not streamy.<module>.<event>.
func streamOf(subject string) (stream, module string, err error) {
	match := subjectPattern.FindStringSubmatch(subject)
	if match == nil {
		return "", "", fmt.Errorf("bus: subject %q is not streamy.<module>.<event>", subject)
	}

	return "STREAMY_" + strings.ToUpper(match[1]), match[1], nil
}

// toNATS carries the envelope in headers: the event_id is also the
// broker's deduplication ID, and every header the outbox wrote (the trace
// context) travels as it was written.
func toNATS(msg Message) *nats.Msg {
	m := nats.NewMsg(msg.Subject)
	m.Data = msg.Data
	for k, v := range msg.Header {
		m.Header[k] = []string{v}
	}
	m.Header[headerEventID] = []string{msg.ID.String()}
	m.Header[headerOccurredAt] = []string{msg.OccurredAt.UTC().Format(time.RFC3339Nano)}

	return m
}

func fromNATS(m jetstream.Msg, attempt int) (Message, error) {
	msg := Message{
		Subject: m.Subject(),
		Data:    m.Data(),
		Attempt: attempt,
		Header:  map[string]string{},
	}

	for k, v := range m.Headers() {
		if len(v) == 0 {
			continue
		}
		switch {
		case k == headerEventID:
			id, err := uuid.Parse(v[0])
			if err != nil {
				return msg, fmt.Errorf("bus: event id %q: %w", v[0], err)
			}
			msg.ID = id
		case k == headerOccurredAt:
			at, err := time.Parse(time.RFC3339Nano, v[0])
			if err != nil {
				return msg, fmt.Errorf("bus: occurred at %q: %w", v[0], err)
			}
			msg.OccurredAt = at
		case strings.HasPrefix(k, "Nats-"):
		default:
			msg.Header[k] = v[0]
		}
	}

	if msg.ID == (uuid.UUID{}) {
		return msg, errors.New("bus: message has no event id")
	}

	return msg, nil
}

// invoke runs a handler, turning a panic into an error as the in-memory bus
// does.
func invoke(ctx context.Context, h Handler, msg Message) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("bus: handler panicked: %v", r)
		}
	}()

	return h(ctx, msg)
}
