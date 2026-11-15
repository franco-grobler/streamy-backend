package bus_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/franco-grobler/streamy-backend/pkg/bus"
)

const subject = "streamy.demo.thing.created"

// runNATS starts a JetStream server for one test and returns its URL.
func runNATS(t *testing.T) string {
	t.Helper()

	s, err := server.NewServer(&server.Options{
		Host:      "127.0.0.1",
		Port:      server.RANDOM_PORT,
		JetStream: true,
		StoreDir:  t.TempDir(),
		NoLog:     true,
		NoSigs:    true,
	})
	require.NoError(t, err)
	go s.Start()
	require.True(t, s.ReadyForConnections(10*time.Second), "nats did not start")
	t.Cleanup(s.Shutdown)

	return s.ClientURL()
}

func fastBackoff(int) time.Duration { return 10 * time.Millisecond }

// newNATS connects a bus as one process would. Several on one URL are
// several processes, or replicas.
func newNATS(t *testing.T, url string, opts bus.NATSOptions) *bus.NATS {
	t.Helper()

	opts.URL = url
	if opts.Backoff == nil {
		opts.Backoff = fastBackoff
	}
	b, err := bus.NewNATS(t.Context(), opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = b.Close(context.Background()) })

	return b
}

// recorder collects what a handler saw.
type recorder struct {
	mu   sync.Mutex
	msgs []bus.Message
}

func (r *recorder) handle(_ context.Context, msg bus.Message) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.msgs = append(r.msgs, msg)
	return nil
}

func (r *recorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.msgs)
}

func (r *recorder) all() []bus.Message {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]bus.Message(nil), r.msgs...)
}

func eventually(t *testing.T, cond func() bool) {
	t.Helper()
	require.Eventually(t, cond, 10*time.Second, 5*time.Millisecond)
}

// settle gives a broker time to deliver anything it was going to, before a
// test asserts that something did not arrive.
func settle() { time.Sleep(300 * time.Millisecond) }

func TestNATSDeliversThePublishedMessage(t *testing.T) {
	b := newNATS(t, runNATS(t), bus.NATSOptions{})
	got := &recorder{}
	require.NoError(t, b.Subscribe(subject, "test", got.handle))

	before := time.Now()
	require.NoError(t, b.Publish(t.Context(), subject, wrapperspb.String("hello")))

	eventually(t, func() bool { return got.count() == 1 })
	msg := got.all()[0]
	assert.Equal(t, subject, msg.Subject)
	assert.NotEqual(t, uuid.UUID{}, msg.ID)
	assert.WithinDuration(t, before, msg.OccurredAt, time.Second)
	assert.Equal(t, 1, msg.Attempt)
	payload, err := bus.Decode[wrapperspb.StringValue](msg)
	require.NoError(t, err)
	assert.Equal(t, "hello", payload.GetValue())
}

// The envelope written by the outbox (its event_id, occurred_at and trace
// headers) must arrive as it was written, not as the moment it was relayed.
func TestNATSKeepsTheEnvelope(t *testing.T) {
	b := newNATS(t, runNATS(t), bus.NATSOptions{})
	got := &recorder{}
	require.NoError(t, b.Subscribe(subject, "test", got.handle))

	msg, err := bus.NewMessage(t.Context(), subject, wrapperspb.String("x"))
	require.NoError(t, err)
	msg.OccurredAt = time.Date(2026, 1, 2, 3, 4, 5, 6000, time.UTC)
	msg.Header = map[string]string{
		"traceparent": "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01",
	}
	require.NoError(t, b.PublishMessage(t.Context(), msg))

	eventually(t, func() bool { return got.count() == 1 })
	in := got.all()[0]
	assert.Equal(t, msg.ID, in.ID)
	assert.True(t, msg.OccurredAt.Equal(in.OccurredAt), "occurred_at %v", in.OccurredAt)
	assert.Equal(t, msg.Header["traceparent"], in.Header["traceparent"])
	assert.Equal(t, msg.Data, in.Data)
}

// Replicas of one service share a group, and each message must be handled by
// one of them, once.
func TestNATSGroupCompetes(t *testing.T) {
	url := runNATS(t)
	publisher := newNATS(t, url, bus.NATSOptions{})
	replicas := []*bus.NATS{newNATS(t, url, bus.NATSOptions{}), newNATS(t, url, bus.NATSOptions{})}
	got := []*recorder{{}, {}}
	for i, r := range replicas {
		require.NoError(t, r.Subscribe(subject, "analytics", got[i].handle))
	}

	const n = 60
	for i := range n {
		require.NoError(t, publisher.Publish(t.Context(), subject, wrapperspb.Int64(int64(i))))
	}

	eventually(t, func() bool { return got[0].count()+got[1].count() == n })
	settle()
	seen := map[uuid.UUID]int{}
	for _, r := range got {
		for _, m := range r.all() {
			seen[m.ID]++
		}
	}
	assert.Len(t, seen, n)
	for id, times := range seen {
		assert.Equal(t, 1, times, "message %s handled %d times", id, times)
	}
}

func TestNATSEveryGroupGetsEveryMessage(t *testing.T) {
	b := newNATS(t, runNATS(t), bus.NATSOptions{})
	search, feed := &recorder{}, &recorder{}
	require.NoError(t, b.Subscribe(subject, "search", search.handle))
	require.NoError(t, b.Subscribe(subject, "feed", feed.handle))

	for i := range 5 {
		require.NoError(t, b.Publish(t.Context(), subject, wrapperspb.Int64(int64(i))))
	}

	eventually(t, func() bool { return search.count() == 5 && feed.count() == 5 })
}

func TestNATSRedeliversAFailedMessage(t *testing.T) {
	b := newNATS(t, runNATS(t), bus.NATSOptions{})
	var attempts []int
	var mu sync.Mutex
	require.NoError(t, b.Subscribe(subject, "test", func(_ context.Context, msg bus.Message) error {
		mu.Lock()
		defer mu.Unlock()
		attempts = append(attempts, msg.Attempt)
		if msg.Attempt == 1 {
			return errors.New("not yet")
		}
		return nil
	}))

	require.NoError(t, b.Publish(t.Context(), subject, wrapperspb.String("x")))

	eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(attempts) == 2
	})
	settle()
	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, []int{1, 2}, attempts)
}

func deadLetters(t *testing.T, b *bus.NATS) *recorder {
	t.Helper()

	dlq := &recorder{}
	require.NoError(t, b.Subscribe(subject+bus.DeadLetterSuffix, "inspector", dlq.handle))

	return dlq
}

func TestNATSDeadLettersAPermanentError(t *testing.T) {
	b := newNATS(t, runNATS(t), bus.NATSOptions{})
	dlq := deadLetters(t, b)
	var calls atomic.Int32
	require.NoError(t, b.Subscribe(subject, "search", func(context.Context, bus.Message) error {
		calls.Add(1)
		return bus.Permanent(errors.New("cannot apply"))
	}))

	require.NoError(t, b.Publish(t.Context(), subject, wrapperspb.String("x")))

	eventually(t, func() bool { return dlq.count() == 1 })
	settle()
	assert.Equal(t, int32(1), calls.Load(), "a permanent error is not retried")
	letter := dlq.all()[0]
	assert.Equal(t, "search", letter.Header["streamy-dlq-group"])
	assert.Equal(t, "cannot apply", letter.Header["streamy-dlq-error"])
}

func TestNATSDeadLettersAfterTheLastAttempt(t *testing.T) {
	b := newNATS(t, runNATS(t), bus.NATSOptions{MaxAttempts: 3})
	dlq := deadLetters(t, b)
	var calls atomic.Int32
	require.NoError(t, b.Subscribe(subject, "search", func(context.Context, bus.Message) error {
		calls.Add(1)
		return errors.New("still failing")
	}))

	require.NoError(t, b.Publish(t.Context(), subject, wrapperspb.String("x")))

	eventually(t, func() bool { return dlq.count() == 1 })
	settle()
	assert.Equal(t, int32(3), calls.Load())
	assert.Equal(t, 1, dlq.count(), "one dead letter per message and group")
}

// Services start in no particular order, so a consumer's first start may come
// after events it must see were published.
func TestNATSLateConsumerReadsBacklog(t *testing.T) {
	url := runNATS(t)
	publisher := newNATS(t, url, bus.NATSOptions{})
	for i := range 3 {
		require.NoError(t, publisher.Publish(t.Context(), subject, wrapperspb.Int64(int64(i))))
	}

	late := newNATS(t, url, bus.NATSOptions{})
	got := &recorder{}
	require.NoError(t, late.Subscribe(subject, "analytics", got.handle))

	eventually(t, func() bool { return got.count() == 3 })
}

// A consumer that restarts resumes where its group left off rather than
// reading the stream again.
func TestNATSRestartedConsumerResumes(t *testing.T) {
	url := runNATS(t)
	first := newNATS(t, url, bus.NATSOptions{})
	got := &recorder{}
	require.NoError(t, first.Subscribe(subject, "analytics", got.handle))
	require.NoError(t, first.Publish(t.Context(), subject, wrapperspb.String("before")))
	eventually(t, func() bool { return got.count() == 1 })
	require.NoError(t, first.Close(t.Context()))

	second := newNATS(t, url, bus.NATSOptions{})
	again := &recorder{}
	require.NoError(t, second.Subscribe(subject, "analytics", again.handle))
	require.NoError(t, second.Publish(t.Context(), subject, wrapperspb.String("after")))

	eventually(t, func() bool { return again.count() == 1 })
	settle()
	require.Equal(t, 1, again.count())
	payload, err := bus.Decode[wrapperspb.StringValue](again.all()[0])
	require.NoError(t, err)
	assert.Equal(t, "after", payload.GetValue())
}

// The outbox relays a row again if it crashed between publishing and
// deleting it; the broker drops the repeat by its event_id.
func TestNATSDropsARepublishedEvent(t *testing.T) {
	b := newNATS(t, runNATS(t), bus.NATSOptions{})
	got := &recorder{}
	require.NoError(t, b.Subscribe(subject, "test", got.handle))

	msg, err := bus.NewMessage(t.Context(), subject, wrapperspb.String("x"))
	require.NoError(t, err)
	require.NoError(t, b.PublishMessage(t.Context(), msg))
	require.NoError(t, b.PublishMessage(t.Context(), msg))

	eventually(t, func() bool { return got.count() == 1 })
	settle()
	assert.Equal(t, 1, got.count())
}

func TestNATSRefusesASubjectOutsideAModule(t *testing.T) {
	b := newNATS(t, runNATS(t), bus.NATSOptions{})

	for _, s := range []string{
		"", "streamy", "streamy.", "other.demo.created", "streamy.Demo.x", "streamy.demo",
		// Underscores would make two subjects one consumer name.
		"streamy.demo.a_b.c",
	} {
		assert.Error(t, b.Publish(t.Context(), s, wrapperspb.String("x")), s)
		assert.Error(t, b.Subscribe(s, "test", (&recorder{}).handle), s)
	}
	assert.Error(t, b.Subscribe(subject, "", (&recorder{}).handle), "a group is required")
	assert.Error(t, b.Subscribe(subject, "test", nil), "a handler is required")
}

func TestNATSPublishMessagesReportsEachMessage(t *testing.T) {
	b := newNATS(t, runNATS(t), bus.NATSOptions{})
	got := &recorder{}
	require.NoError(t, b.Subscribe(subject, "test", got.handle))

	var msgs []bus.Message
	for _, s := range []string{subject, "not a subject", subject} {
		msg, err := bus.NewMessage(t.Context(), subject, wrapperspb.String("x"))
		require.NoError(t, err)
		msg.Subject = s
		msgs = append(msgs, msg)
	}

	errs := b.PublishMessages(t.Context(), msgs)

	require.Len(t, errs, 3)
	assert.NoError(t, errs[0])
	assert.Error(t, errs[1])
	assert.NoError(t, errs[2])
	eventually(t, func() bool { return got.count() == 2 })
}

// A handler slower than the ack wait must not see its message redelivered to
// another replica while it is still working.
func TestNATSKeepsASlowHandlersMessage(t *testing.T) {
	b := newNATS(t, runNATS(t), bus.NATSOptions{AckWait: 200 * time.Millisecond})
	var calls atomic.Int32
	require.NoError(t, b.Subscribe(subject, "test", func(context.Context, bus.Message) error {
		calls.Add(1)
		time.Sleep(700 * time.Millisecond)
		return nil
	}))

	require.NoError(t, b.Publish(t.Context(), subject, wrapperspb.String("x")))

	eventually(t, func() bool { return calls.Load() >= 1 })
	time.Sleep(time.Second)
	assert.Equal(t, int32(1), calls.Load())
}

// Workers bounds the handlers running at once across the whole process, as
// the in-memory bus's worker pool does.
func TestNATSBoundsConcurrentHandlers(t *testing.T) {
	b := newNATS(t, runNATS(t), bus.NATSOptions{Workers: 2})
	var running, peak atomic.Int32
	var done atomic.Int32
	handler := func(context.Context, bus.Message) error {
		n := running.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		time.Sleep(30 * time.Millisecond)
		running.Add(-1)
		done.Add(1)
		return nil
	}
	require.NoError(t, b.Subscribe(subject, "a", handler))
	require.NoError(t, b.Subscribe(subject, "b", handler))

	for i := range 10 {
		require.NoError(t, b.Publish(t.Context(), subject, wrapperspb.Int64(int64(i))))
	}

	eventually(t, func() bool { return done.Load() == 20 })
	assert.Equal(t, int32(2), peak.Load())
}

func TestNATSCloseWaitsForInFlightHandlers(t *testing.T) {
	b := newNATS(t, runNATS(t), bus.NATSOptions{})
	started := make(chan struct{})
	release := make(chan struct{})
	var finished atomic.Bool
	require.NoError(t, b.Subscribe(subject, "test", func(context.Context, bus.Message) error {
		close(started)
		<-release
		finished.Store(true)
		return nil
	}))
	require.NoError(t, b.Publish(t.Context(), subject, wrapperspb.String("x")))
	<-started

	closed := make(chan error, 1)
	go func() { closed <- b.Close(context.Background()) }()

	select {
	case <-closed:
		t.Fatal("Close returned while a handler was running")
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	require.NoError(t, <-closed)
	assert.True(t, finished.Load())

	assert.ErrorIs(t, b.Publish(t.Context(), subject, wrapperspb.String("y")), bus.ErrClosed)
}

func TestNATSCloseGivesUpAtItsDeadline(t *testing.T) {
	b := newNATS(t, runNATS(t), bus.NATSOptions{})
	started := make(chan struct{})
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	require.NoError(t, b.Subscribe(subject, "test", func(context.Context, bus.Message) error {
		close(started)
		<-release
		return nil
	}))
	require.NoError(t, b.Publish(t.Context(), subject, wrapperspb.String("x")))
	<-started

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()

	assert.ErrorIs(t, b.Close(ctx), context.DeadlineExceeded)
}

// The consumer span links to the producer, exactly as the in-memory bus's
// does, so the span graph has the same shape in both builds.
func TestNATSLinksTheConsumerSpanToTheProducer(t *testing.T) {
	otel.SetTextMapPropagator(propagation.TraceContext{})
	spans := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })

	b := newNATS(t, runNATS(t), bus.NATSOptions{})
	scoped := bus.Scoped(b, tp, nil)
	got := &recorder{}
	require.NoError(t, scoped.Subscribe(subject, "test", got.handle))

	ctx, producer := tp.Tracer("test").Start(t.Context(), "request")
	require.NoError(t, scoped.Publish(ctx, subject, wrapperspb.String("x")))
	producer.End()

	eventually(t, func() bool {
		for _, s := range spans.Ended() {
			if s.Name() == "process "+subject {
				return true
			}
		}
		return false
	})
	for _, s := range spans.Ended() {
		if s.Name() != "process "+subject {
			continue
		}
		require.Len(t, s.Links(), 1)
		assert.Equal(t, producer.SpanContext().TraceID(), s.Links()[0].SpanContext.TraceID())
		assert.NotEqual(t, producer.SpanContext().TraceID(), s.SpanContext().TraceID(),
			"the consumer starts a trace of its own")
		assert.Contains(t, s.Attributes(), attribute.String("messaging.system", "nats"))
		assert.Contains(
			t,
			s.Attributes(),
			attribute.String("messaging.consumer.group.name", "test"),
		)
	}
}

func TestNATSReportsItsConnection(t *testing.T) {
	b := newNATS(t, runNATS(t), bus.NATSOptions{})
	assert.True(t, b.Connected())
	require.NoError(t, b.Close(t.Context()))
	assert.False(t, b.Connected())
}

func TestNewNATSFailsWithoutAServer(t *testing.T) {
	_, err := bus.NewNATS(t.Context(), bus.NATSOptions{URL: "nats://127.0.0.1:1"})
	assert.Error(t, err)
}

func benchMessages(b *testing.B, n int) []bus.Message {
	b.Helper()

	msgs := make([]bus.Message, n)
	for i := range msgs {
		msg, err := bus.NewMessage(b.Context(), subject, wrapperspb.Int64(int64(i)))
		require.NoError(b, err)
		msgs[i] = msg
	}

	return msgs
}

func benchNATS(b *testing.B) *bus.NATS {
	b.Helper()

	return benchNATSWith(b, bus.NATSOptions{})
}

func benchNATSWith(b *testing.B, opts bus.NATSOptions) *bus.NATS {
	b.Helper()

	s, err := server.NewServer(&server.Options{
		Host: "127.0.0.1", Port: server.RANDOM_PORT, JetStream: true,
		StoreDir: b.TempDir(), NoLog: true, NoSigs: true,
	})
	require.NoError(b, err)
	go s.Start()
	require.True(b, s.ReadyForConnections(10*time.Second))
	b.Cleanup(s.Shutdown)

	opts.URL = s.ClientURL()
	nb, err := bus.NewNATS(b.Context(), opts)
	require.NoError(b, err)
	b.Cleanup(func() { _ = nb.Close(context.Background()) })

	return nb
}

// What the outbox relay paid per row before it could batch: one stored
// acknowledgement per message.
func BenchmarkNATSPublishMessageOneAtATime(b *testing.B) {
	nb := benchNATS(b)
	msgs := benchMessages(b, b.N)

	b.ResetTimer()
	for i := range b.N {
		if err := nb.PublishMessage(b.Context(), msgs[i]); err != nil {
			b.Fatal(err)
		}
	}
}

// What a relay claim of 256 rows costs per row.
func BenchmarkNATSPublishMessagesInBatchesOf256(b *testing.B) {
	nb := benchNATS(b)
	msgs := benchMessages(b, b.N)

	b.ResetTimer()
	for start := 0; start < b.N; start += 256 {
		for _, err := range nb.PublishMessages(b.Context(), msgs[start:min(start+256, b.N)]) {
			if err != nil {
				b.Fatal(err)
			}
		}
	}
}

func publishN(t *testing.T, b *bus.NATS, n int) {
	t.Helper()

	msgs := make([]bus.Message, n)
	for i := range msgs {
		m, err := bus.NewMessage(t.Context(), subject, wrapperspb.Int64(int64(i)))
		require.NoError(t, err)
		msgs[i] = m
	}
	for _, err := range b.PublishMessages(t.Context(), msgs) {
		require.NoError(t, err)
	}
}

func jetStream(t *testing.T, url string) jetstream.JetStream {
	t.Helper()

	nc, err := nats.Connect(url)
	require.NoError(t, err)
	t.Cleanup(nc.Close)
	js, err := jetstream.New(nc)
	require.NoError(t, err)

	return js
}

// A replica takes a message only when it has a worker free for it, so a
// slow replica holds a handful and the rest of the group's work goes to the
// replicas that can do it.
func TestNATSASlowReplicaDoesNotThrottleItsGroup(t *testing.T) {
	url := runNATS(t)
	publisher := newNATS(t, url, bus.NATSOptions{})
	slow := newNATS(t, url, bus.NATSOptions{Workers: 1})
	fast := newNATS(t, url, bus.NATSOptions{Workers: 16})
	var nSlow, nFast atomic.Int32
	require.NoError(t, slow.Subscribe(subject, "g", func(context.Context, bus.Message) error {
		time.Sleep(10 * time.Millisecond)
		nSlow.Add(1)
		return nil
	}))
	require.NoError(t, fast.Subscribe(subject, "g", func(context.Context, bus.Message) error {
		nFast.Add(1)
		return nil
	}))

	const n = 1000
	start := time.Now()
	publishN(t, publisher, n)
	eventually(t, func() bool { return nSlow.Load()+nFast.Load() >= n })

	// Without the fix the group ran at the slow replica's pace and split the
	// work evenly (about 5.5 s, 500 each). nats.go occasionally stalls a
	// pull for one pullExpiry under load, which this allows for.
	assert.Less(t, time.Since(start), 4*time.Second)
	assert.Greater(t, nFast.Load(), int32(700), "slow %d, fast %d", nSlow.Load(), nFast.Load())
}

// Stopping hands back the messages a replica holds but has not started, so
// another replica takes them at once rather than after AckWait, and no
// handler starts once StopConsuming has returned.
func TestNATSStopConsumingHandsBackWhatItHasNotStarted(t *testing.T) {
	url := runNATS(t)
	publisher := newNATS(t, url, bus.NATSOptions{})
	leaving := newNATS(t, url, bus.NATSOptions{Workers: 1})
	var handledByLeaving, startedAfterStop atomic.Int32
	var stopped atomic.Bool
	require.NoError(t, leaving.Subscribe(subject, "g", func(context.Context, bus.Message) error {
		if stopped.Load() {
			startedAfterStop.Add(1)
		}
		time.Sleep(20 * time.Millisecond)
		handledByLeaving.Add(1)
		return nil
	}))
	publishN(t, publisher, 100)
	eventually(t, func() bool { return handledByLeaving.Load() >= 1 })

	start := time.Now()
	require.NoError(t, leaving.StopConsuming(t.Context()))
	stopped.Store(true)
	assert.Less(t, time.Since(start), time.Second, "only the running handler is waited for")

	staying := newNATS(t, url, bus.NATSOptions{})
	got := &recorder{}
	require.NoError(t, staying.Subscribe(subject, "g", got.handle))
	require.Eventually(t, func() bool { return int(handledByLeaving.Load())+got.count() >= 100 },
		10*time.Second, 5*time.Millisecond, "the rest arrive well before AckWait (30 s)")
	assert.Zero(t, startedAfterStop.Load())
}

// Streams are created by whichever process needs them, so one deleted
// between experiment runs comes back on the next publish, and a consumer
// whose stream or durable was deleted resubscribes.
func TestNATSRecoversADeletedStreamAndConsumer(t *testing.T) {
	url := runNATS(t)
	b := newNATS(t, url, bus.NATSOptions{})
	got := &recorder{}
	require.NoError(t, b.Subscribe(subject, "g", got.handle))
	require.NoError(t, b.Publish(t.Context(), subject, wrapperspb.String("before")))
	eventually(t, func() bool { return got.count() == 1 })

	require.NoError(t, jetStream(t, url).DeleteStream(t.Context(), "STREAMY_DEMO"))

	require.Eventually(t, func() bool {
		return b.Publish(t.Context(), subject, wrapperspb.String("after")) == nil
	}, 10*time.Second, 200*time.Millisecond, "publishing works again")
	require.Eventually(t, func() bool { return got.count() >= 2 },
		15*time.Second, 50*time.Millisecond, "the consumer is back")
}

// A message the broker stored is reported as stored, even when the caller's
// context ended while the acknowledgements were in flight: reporting it as
// failed would have the relay publish it again.
func TestNATSPublishMessagesReportsWhatWasStored(t *testing.T) {
	url := runNATS(t)
	b := newNATS(t, url, bus.NATSOptions{})
	require.NoError(t, b.Publish(t.Context(), subject, wrapperspb.String("warm")))

	msgs := make([]bus.Message, 256)
	for i := range msgs {
		m, err := bus.NewMessage(t.Context(), subject, wrapperspb.Int64(int64(i)))
		require.NoError(t, err)
		msgs[i] = m
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	reported := 0
	for _, err := range b.PublishMessages(ctx, msgs) {
		if err == nil {
			reported++
		}
	}
	time.Sleep(300 * time.Millisecond)

	stream, err := jetStream(t, url).Stream(t.Context(), "STREAMY_DEMO")
	require.NoError(t, err)
	info, err := stream.Info(t.Context())
	require.NoError(t, err)
	assert.Equal(t, int(info.State.Msgs)-1, reported, "reported stored = actually stored")
}

// subscribeIdle subscribes n subjects nothing is published on, as analytics
// (14 subscriptions) and recommendations (10) have many that are quiet.
func subscribeIdle(t *testing.T, b *bus.NATS, n int) {
	t.Helper()

	for i := range n {
		require.NoError(t, b.Subscribe(fmt.Sprintf("streamy.demo.idle.n%d", i), "g",
			func(context.Context, bus.Message) error { return nil }))
	}
	settle() // every idle loop is waiting for messages
}

// An idle subscription holds no worker while it waits for messages, so a
// service with more subscriptions than workers still serves the busy ones.
func TestNATSIdleSubscriptionsHoldNoWorker(t *testing.T) {
	b := newNATS(t, runNATS(t), bus.NATSOptions{Workers: 4})
	subscribeIdle(t, b, 4)
	got := &recorder{}
	require.NoError(t, b.Subscribe(subject, "g", got.handle))

	publishN(t, b, 5)

	require.Eventually(t, func() bool { return got.count() == 5 },
		5*time.Second, 5*time.Millisecond, "handled %d of 5", got.count())
}

// Idle subscriptions leave every worker to a busy one: analytics' shape,
// thirteen quiet subjects and one with traffic.
func TestNATSIdleSubscriptionsLeaveEveryWorkerToABusyOne(t *testing.T) {
	b := newNATS(t, runNATS(t), bus.NATSOptions{Workers: 16})
	subscribeIdle(t, b, 13)
	var running, peak, done atomic.Int32
	require.NoError(t, b.Subscribe(subject, "g", func(context.Context, bus.Message) error {
		n := running.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		time.Sleep(200 * time.Millisecond)
		running.Add(-1)
		done.Add(1)
		return nil
	}))

	publishN(t, b, 48)

	eventually(t, func() bool { return done.Load() == 48 })
	assert.Equal(t, int32(16), peak.Load())
}

// A message a replica holds while it waits for a worker stays claimed, so
// the broker neither redelivers it nor charges it an attempt it never had,
// and it is never dead-lettered unhandled.
func TestNATSAMessageWaitingForAWorkerIsNotRedelivered(t *testing.T) {
	b := newNATS(t, runNATS(t), bus.NATSOptions{
		Workers:     1,
		AckWait:     200 * time.Millisecond,
		MaxAttempts: 2,
	})
	subjects := []string{"streamy.demo.a", "streamy.demo.b"}
	dlq := &recorder{}
	got := &recorder{}
	for _, s := range subjects {
		require.NoError(t, b.Subscribe(s+bus.DeadLetterSuffix, "inspector", dlq.handle))
		require.NoError(t, b.Subscribe(s, "g", func(ctx context.Context, msg bus.Message) error {
			time.Sleep(150 * time.Millisecond)
			return got.handle(ctx, msg)
		}))
	}

	for range 3 {
		for _, s := range subjects {
			require.NoError(t, b.Publish(t.Context(), s, wrapperspb.String("x")))
		}
	}

	eventually(t, func() bool { return got.count()+dlq.count() >= 6 })
	settle()
	assert.Zero(t, dlq.count(), "nothing was dead-lettered")
	seen := map[uuid.UUID]int{}
	for _, msg := range got.all() {
		seen[msg.ID]++
		assert.Equal(t, 1, msg.Attempt, "%s was redelivered while it waited", msg.Subject)
	}
	assert.Len(t, seen, 6)
	for id, n := range seen {
		assert.Equal(t, 1, n, "%s handled once", id)
	}
}

// How fast a service drains a backlog with handlers that cost nothing: the
// bus's own overhead per message, at the services' 8 workers.
func BenchmarkNATSConsumeBacklog(b *testing.B) {
	for _, idle := range []int{0, 13} {
		b.Run(fmt.Sprintf("idle=%d", idle), func(b *testing.B) {
			nb := benchNATSWith(b, bus.NATSOptions{Workers: 8})
			for i := range idle {
				require.NoError(b, nb.Subscribe(fmt.Sprintf("streamy.demo.idle.n%d", i), "g",
					func(context.Context, bus.Message) error { return nil }))
			}
			msgs := benchMessages(b, b.N)
			for start := 0; start < b.N; start += 256 {
				for _, err := range nb.PublishMessages(b.Context(), msgs[start:min(start+256, b.N)]) {
					require.NoError(b, err)
				}
			}
			var done atomic.Int64
			all := make(chan struct{})

			b.ResetTimer()
			require.NoError(b, nb.Subscribe(subject, "g", func(context.Context, bus.Message) error {
				if done.Add(1) == int64(b.N) {
					close(all)
				}
				return nil
			}))
			<-all
		})
	}
}

// How long one event takes from publish to its handler when the consumer is
// waiting for it: the delivery latency a request's side effects see.
func BenchmarkNATSDeliveryLatency(b *testing.B) {
	nb := benchNATSWith(b, bus.NATSOptions{Workers: 8})
	got := make(chan struct{}, 1)
	require.NoError(b, nb.Subscribe(subject, "g", func(context.Context, bus.Message) error {
		got <- struct{}{}
		return nil
	}))
	msgs := benchMessages(b, b.N)
	time.Sleep(300 * time.Millisecond)

	b.ResetTimer()
	for i := range b.N {
		require.NoError(b, nb.PublishMessage(b.Context(), msgs[i]))
		<-got
	}
}

// pendingOf reads the streamy.bus.consumer.pending gauge for one subject and
// group, or -1 if it was not reported.
func pendingOf(t *testing.T, reader *sdkmetric.ManualReader, subject, group string) int64 {
	t.Helper()

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			gauge, ok := m.Data.(metricdata.Gauge[int64])
			if m.Name != "streamy.bus.consumer.pending" || !ok {
				continue
			}
			for _, dp := range gauge.DataPoints {
				s, _ := dp.Attributes.Value("messaging.destination.name")
				g, _ := dp.Attributes.Value("messaging.consumer.group.name")
				if s.AsString() == subject && g.AsString() == group {
					return dp.Value
				}
			}
		}
	}

	return -1
}

// How much of a group's work is still with the broker is a metric read from
// the broker, so a consumer that has stalled, which nothing it delivers
// would show, is visible before the stream's limits evict what it has not
// read.
func TestNATSReportsWhatEachGroupHasNotHandled(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	b := newNATS(t, runNATS(t), bus.NATSOptions{Workers: 1})
	release := make(chan struct{})
	t.Cleanup(func() { close(release) }) // runs before the bus is closed

	stuck := func(context.Context, bus.Message) error {
		<-release
		return nil
	}
	require.NoError(t, bus.Scoped(b, nil, mp).Subscribe(subject, "stuck", stuck))
	publishN(t, b, 10)

	eventually(t, func() bool { return pendingOf(t, reader, subject, "stuck") == 10 })
}

func publishTo(t *testing.T, b *bus.NATS, subject string, n int) {
	t.Helper()

	msgs := make([]bus.Message, n)
	for i := range msgs {
		m, err := bus.NewMessage(t.Context(), subject, wrapperspb.Int64(int64(i)))
		require.NoError(t, err)
		msgs[i] = m
	}
	for _, err := range b.PublishMessages(t.Context(), msgs) {
		require.NoError(t, err)
	}
}

// A replica that stops while a message waits for a worker hands it back
// without it bouncing into the subscription's own pull, still open, where
// every bounce is a delivery: the next replica handles it once, on its
// second delivery, rather than dead-lettering it as attempts exhausted.
func TestNATSStoppingHandsBackWithoutChargingAttempts(t *testing.T) {
	url := runNATS(t)
	const workers = 8
	leaving := newNATS(t, url, bus.NATSOptions{Workers: workers, MaxAttempts: 5})
	release := make(chan struct{})
	var armed atomic.Bool
	var running atomic.Int32
	block := func(context.Context, bus.Message) error {
		if armed.Load() {
			running.Add(1)
			<-release
		}
		return nil
	}
	a, b := "streamy.demo.a", "streamy.demo.b"
	require.NoError(t, leaving.Subscribe(a, "g", block))
	require.NoError(t, leaving.Subscribe(b, "g", block))

	// b has had traffic, so its next pull asks for more than one message.
	publishTo(t, leaving, b, workers)
	settle()
	armed.Store(true)
	// a takes every worker; then one message reaches b's open pull, which
	// has room for more, and waits for a worker.
	publishTo(t, leaving, a, workers)
	eventually(t, func() bool { return running.Load() == workers })
	publishTo(t, leaving, b, 1)
	time.Sleep(100 * time.Millisecond)

	stopped := make(chan error, 1)
	go func() { stopped <- leaving.StopConsuming(context.Background()) }()
	time.Sleep(400 * time.Millisecond)
	close(release)
	require.NoError(t, <-stopped)

	staying := newNATS(t, url, bus.NATSOptions{Workers: workers, MaxAttempts: 5})
	got, dlq := &recorder{}, &recorder{}
	require.NoError(t, staying.Subscribe(b, "g", got.handle))
	require.NoError(t, staying.Subscribe(b+bus.DeadLetterSuffix, "inspector", dlq.handle))
	eventually(t, func() bool { return got.count()+dlq.count() >= 1 })
	settle()

	assert.Zero(t, dlq.count(), "a message never handled was dead-lettered")
	require.Equal(t, 1, got.count())
	assert.Equal(t, 2, got.all()[0].Attempt, "one delivery to the replica that left, one here")
}

// A replica whose workers are busy on one subject holds at most one message
// of another subject that was idle until then, rather than as many as it
// had workers free when that subject's pull opened; the rest go to a
// replica that can run them.
func TestNATSABusyReplicaHoldsLittleOfAnotherSubject(t *testing.T) {
	url := runNATS(t)
	publisher := newNATS(t, url, bus.NATSOptions{})
	slow := newNATS(t, url, bus.NATSOptions{Workers: 8})
	fast := newNATS(t, url, bus.NATSOptions{Workers: 16})
	a, b := "streamy.demo.a", "streamy.demo.b"
	var running atomic.Int32
	require.NoError(t, slow.Subscribe(a, "g", func(context.Context, bus.Message) error {
		running.Add(1)
		time.Sleep(1500 * time.Millisecond)
		return nil
	}))
	var bySlow, byFast atomic.Int32
	count := func(c *atomic.Int32) bus.Handler {
		return func(context.Context, bus.Message) error {
			c.Add(1)
			return nil
		}
	}
	require.NoError(t, slow.Subscribe(b, "g", count(&bySlow)))
	require.NoError(t, fast.Subscribe(b, "g", count(&byFast)))
	settle()

	publishTo(t, publisher, a, 8)
	eventually(t, func() bool { return running.Load() == 8 })
	publishTo(t, publisher, b, 40)
	eventually(t, func() bool { return bySlow.Load()+byFast.Load() >= 40 })

	assert.LessOrEqual(t, bySlow.Load(), int32(1), "the busy replica held %d", bySlow.Load())
}

// The pending gauge's callback, which takes the bus's lock, must not
// deadlock with a subscription registering the gauge for another scope
// while a collection runs.
func TestNATSCollectingWhileSubscribingDoesNotDeadlock(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	b := newNATS(t, runNATS(t), bus.NATSOptions{})
	noop := func(context.Context, bus.Message) error { return nil }
	require.NoError(t, bus.Scoped(b, nil, mp).Subscribe("streamy.demo.a", "one", noop))

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range 20 {
			var rm metricdata.ResourceMetrics
			_ = reader.Collect(context.Background(), &rm)
			require.NoError(t, bus.Scoped(b, nil, mp).Subscribe(
				fmt.Sprintf("streamy.demo.s%d", i), "two", noop))
		}
	}()
	go func() {
		for {
			select {
			case <-done:
				return
			default:
				var rm metricdata.ResourceMetrics
				_ = reader.Collect(context.Background(), &rm)
			}
		}
	}()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("collecting and subscribing deadlocked")
	}
}

// Releasing a claim waits for its last progress report, so none reaches the
// broker after the message is settled and undoes a redelivery delay. Each
// handler ends around the claim's tick, at half the AckWait, so a report
// sent after the negative acknowledgement would have the broker redeliver
// after AckWait rather than after the backoff. The AckWait is long enough
// that a busy machine delaying a tick does not redeliver early on its own.
func TestNATSAProgressReportNeverUndoesARedeliveryDelay(t *testing.T) {
	const ackWait = 200 * time.Millisecond
	b := newNATS(t, runNATS(t), bus.NATSOptions{
		Workers: 8, AckWait: ackWait, MaxAttempts: 3,
		Backoff: func(int) time.Duration { return 3 * time.Second },
	})
	var seq atomic.Int32
	var early atomic.Int32
	firsts := sync.Map{}
	require.NoError(t, b.Subscribe(subject, "g", func(_ context.Context, m bus.Message) error {
		if m.Attempt == 1 {
			firsts.Store(m.ID, time.Now())
			// straddle the claim's tick at AckWait/2
			offset := time.Duration(seq.Add(1)%5) * 500 * time.Microsecond
			time.Sleep(ackWait/2 - time.Millisecond + offset)
			return errors.New("again")
		}
		if at, ok := firsts.Load(m.ID); ok && time.Since(at.(time.Time)) < 1500*time.Millisecond {
			early.Add(1)
		}
		return nil
	}))

	publishN(t, b, 128)
	// 16 rounds of 100ms first attempts, then the window an early
	// redelivery would land in.
	time.Sleep(3500 * time.Millisecond)

	assert.Zero(t, early.Load(), "redelivered before its backoff")
}
