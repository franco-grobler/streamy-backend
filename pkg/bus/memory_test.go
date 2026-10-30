package bus

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

func noBackoff(int) time.Duration { return time.Millisecond }

func newTestBus(t *testing.T, opts MemoryOptions) *Memory {
	t.Helper()

	if opts.Backoff == nil {
		opts.Backoff = noBackoff
	}
	b := NewMemory(opts)
	t.Cleanup(func() { _ = b.Close(context.Background()) })

	return b
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	require.Eventually(t, cond, 2*time.Second, time.Millisecond)
}

func TestMemoryDeliversOncePerGroup(t *testing.T) {
	b := newTestBus(t, MemoryOptions{})

	var search, feed atomic.Int32
	var feedReplicaA, feedReplicaB atomic.Int32

	require.NoError(t, b.Subscribe("streamy.video.published", "search",
		func(context.Context, Message) error { search.Add(1); return nil }))
	require.NoError(t, b.Subscribe("streamy.video.published", "feed",
		func(context.Context, Message) error { feed.Add(1); feedReplicaA.Add(1); return nil }))
	require.NoError(t, b.Subscribe("streamy.video.published", "feed",
		func(context.Context, Message) error { feed.Add(1); feedReplicaB.Add(1); return nil }))

	for range 10 {
		require.NoError(
			t,
			b.Publish(t.Context(), "streamy.video.published", wrapperspb.String("v")),
		)
	}

	waitFor(t, func() bool { return search.Load() == 10 && feed.Load() == 10 })
	// Competing handlers in one group share the work.
	assert.Positive(t, feedReplicaA.Load())
	assert.Positive(t, feedReplicaB.Load())
}

func TestMemoryIgnoresOtherSubjects(t *testing.T) {
	b := newTestBus(t, MemoryOptions{})

	var got atomic.Int32
	require.NoError(
		t,
		b.Subscribe("a", "g", func(context.Context, Message) error { got.Add(1); return nil }),
	)

	require.NoError(t, b.Publish(t.Context(), "b", wrapperspb.String("x")))
	require.NoError(t, b.Close(t.Context()))
	assert.Zero(t, got.Load())
}

func TestMemoryRedeliversUntilSuccess(t *testing.T) {
	b := newTestBus(t, MemoryOptions{MaxAttempts: 5})

	var attempts []int
	var mu sync.Mutex
	done := make(chan struct{})

	require.NoError(t, b.Subscribe("s", "g", func(_ context.Context, m Message) error {
		mu.Lock()
		defer mu.Unlock()
		attempts = append(attempts, m.Attempt)
		if m.Attempt < 3 {
			return errors.New("transient")
		}
		close(done)
		return nil
	}))

	require.NoError(t, b.Publish(t.Context(), "s", wrapperspb.String("x")))

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("message was not redelivered")
	}
	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, []int{1, 2, 3}, attempts)
}

func TestMemoryDeadLettersAfterMaxAttempts(t *testing.T) {
	b := newTestBus(t, MemoryOptions{MaxAttempts: 3})

	var attempts atomic.Int32
	dead := make(chan Message, 1)

	require.NoError(t, b.Subscribe("s", "g", func(context.Context, Message) error {
		attempts.Add(1)
		return errors.New("always")
	}))
	require.NoError(
		t,
		b.Subscribe("s"+DeadLetterSuffix, "ops", func(_ context.Context, m Message) error {
			dead <- m
			return nil
		}),
	)

	require.NoError(t, b.Publish(t.Context(), "s", wrapperspb.String("x")))

	select {
	case m := <-dead:
		assert.Equal(t, "s.dlq", m.Subject)
		assert.Equal(t, "g", m.Header["streamy-dlq-group"])
		assert.Equal(t, "always", m.Header["streamy-dlq-error"])
	case <-time.After(2 * time.Second):
		t.Fatal("message was not dead-lettered")
	}
	assert.Equal(t, int32(3), attempts.Load())
}

func TestMemoryPermanentErrorSkipsRetries(t *testing.T) {
	b := newTestBus(t, MemoryOptions{MaxAttempts: 10})

	var attempts atomic.Int32
	dead := make(chan struct{}, 1)
	require.NoError(t, b.Subscribe("s", "g", func(context.Context, Message) error {
		attempts.Add(1)
		return Permanent(errors.New("malformed"))
	}))
	require.NoError(t, b.Subscribe("s.dlq", "ops", func(context.Context, Message) error {
		dead <- struct{}{}
		return nil
	}))

	require.NoError(t, b.Publish(t.Context(), "s", wrapperspb.String("x")))

	select {
	case <-dead:
	case <-time.After(2 * time.Second):
		t.Fatal("permanent failure was not dead-lettered")
	}
	assert.Equal(t, int32(1), attempts.Load())
}

func TestMemoryRecoversFromPanics(t *testing.T) {
	b := newTestBus(t, MemoryOptions{MaxAttempts: 2})

	var attempts atomic.Int32
	require.NoError(t, b.Subscribe("s", "g", func(context.Context, Message) error {
		if attempts.Add(1) == 1 {
			panic("boom")
		}
		return nil
	}))

	require.NoError(t, b.Publish(t.Context(), "s", wrapperspb.String("x")))
	waitFor(t, func() bool { return attempts.Load() == 2 })
}

func TestMemoryCloseDrainsAndRejects(t *testing.T) {
	b := NewMemory(MemoryOptions{Backoff: noBackoff, Workers: 2})

	var handled atomic.Int32
	require.NoError(t, b.Subscribe("s", "g", func(context.Context, Message) error {
		time.Sleep(5 * time.Millisecond)
		handled.Add(1)
		return nil
	}))

	for range 20 {
		require.NoError(t, b.Publish(t.Context(), "s", wrapperspb.String("x")))
	}
	require.NoError(t, b.Close(t.Context()))

	assert.Equal(t, int32(20), handled.Load(), "close drains queued deliveries")
	assert.ErrorIs(t, b.Publish(t.Context(), "s", wrapperspb.String("x")), ErrClosed)
	assert.NoError(t, b.Close(t.Context()), "closing twice is harmless")
}

func TestMemoryCloseTimesOut(t *testing.T) {
	b := NewMemory(MemoryOptions{Backoff: noBackoff, Workers: 1})

	release := make(chan struct{})
	require.NoError(t, b.Subscribe("s", "g", func(context.Context, Message) error {
		<-release
		return nil
	}))
	require.NoError(t, b.Publish(t.Context(), "s", wrapperspb.String("x")))

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()

	go func() {
		time.Sleep(50 * time.Millisecond)
		close(release)
	}()
	assert.ErrorIs(t, b.Close(ctx), context.DeadlineExceeded)
}

func TestSubscribeValidatesArguments(t *testing.T) {
	b := newTestBus(t, MemoryOptions{})
	h := func(context.Context, Message) error { return nil }

	assert.Error(t, b.Subscribe("", "g", h))
	assert.Error(t, b.Subscribe("s", "", h))
	assert.Error(t, b.Subscribe("s", "g", nil))
}

func TestOnDecodesPayload(t *testing.T) {
	b := newTestBus(t, MemoryOptions{})

	got := make(chan string, 1)
	require.NoError(
		t,
		b.Subscribe(
			"s",
			"g",
			On(func(_ context.Context, _ Message, p *wrapperspb.StringValue) error {
				got <- p.GetValue()
				return nil
			}),
		),
	)

	require.NoError(t, b.Publish(t.Context(), "s", wrapperspb.String("hello")))

	select {
	case v := <-got:
		assert.Equal(t, "hello", v)
	case <-time.After(2 * time.Second):
		t.Fatal("not delivered")
	}
}

func TestOnTreatsUndecodablePayloadAsPermanent(t *testing.T) {
	h := On(func(context.Context, Message, *wrapperspb.StringValue) error { return nil })

	err := h(t.Context(), Message{Subject: "s", Data: []byte{0xff, 0xff}})

	var permanent permanentError
	assert.ErrorAs(t, err, &permanent)
}

func TestPermanentNil(t *testing.T) {
	assert.NoError(t, Permanent(nil))
}

func TestNewMessageEnvelope(t *testing.T) {
	msg, err := NewMessage(t.Context(), "s", wrapperspb.String("x"))
	require.NoError(t, err)

	assert.Equal(t, "s", msg.Subject)
	assert.Equal(t, byte(7), msg.ID[6]>>4, "event ids are UUIDv7")
	assert.WithinDuration(t, time.Now(), msg.OccurredAt, time.Second)

	decoded, err := Decode[wrapperspb.StringValue](msg)
	require.NoError(t, err)
	assert.Equal(t, "x", decoded.GetValue())
}

func TestDefaultBackoffGrowsAndCaps(t *testing.T) {
	for attempt := 1; attempt < 40; attempt++ {
		d := DefaultBackoff(attempt)
		assert.Positive(t, d)
		assert.LessOrEqual(t, d, 10*time.Second)
	}
	assert.LessOrEqual(t, DefaultBackoff(1), 100*time.Millisecond)
	assert.GreaterOrEqual(t, DefaultBackoff(20), 5*time.Second)
}

func TestConsumerSpanLinksToProducer(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	prevProvider, prevPropagator := otel.GetTracerProvider(), otel.GetTextMapPropagator()
	otel.SetTracerProvider(provider)
	otel.SetTextMapPropagator(propagation.TraceContext{})
	t.Cleanup(func() {
		otel.SetTracerProvider(prevProvider)
		otel.SetTextMapPropagator(prevPropagator)
	})

	b := newTestBus(t, MemoryOptions{})
	done := make(chan struct{})
	require.NoError(t, b.Subscribe("s", "g", func(context.Context, Message) error {
		close(done)
		return nil
	}))

	ctx, producer := provider.Tracer("test").Start(t.Context(), "request")
	require.NoError(t, b.Publish(ctx, "s", wrapperspb.String("x")))
	producer.End()
	<-done
	require.NoError(t, b.Close(t.Context()))

	var consumer sdktrace.ReadOnlySpan
	for _, s := range recorder.Ended() {
		if s.Name() == "process s" {
			consumer = s
		}
	}
	require.NotNil(t, consumer)
	assert.False(t, consumer.Parent().IsValid(), "the consumer does not nest under the request")
	require.Len(t, consumer.Links(), 1)
	assert.Equal(t, producer.SpanContext().TraceID(), consumer.Links()[0].SpanContext.TraceID())
}

// moduleProviders is a tracer and meter provider whose resource names one
// module, as telemetry.SDK.Module builds them, recording into rec and a
// manual reader.
func moduleProviders(
	name string,
	rec *tracetest.SpanRecorder,
) (*sdktrace.TracerProvider, *sdkmetric.MeterProvider, *sdkmetric.ManualReader) {
	res := resource.NewSchemaless(attribute.String("service.name", name))
	reader := sdkmetric.NewManualReader()

	return sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec), sdktrace.WithResource(res)),
		sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader), sdkmetric.WithResource(res)),
		reader
}

func metricNames(t *testing.T, reader *sdkmetric.ManualReader) map[string]bool {
	t.Helper()

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))

	names := map[string]bool{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			names[m.Name] = true
		}
	}

	return names
}

func TestScopedRecordsAsTheModuleUsingTheBus(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	videoTP, videoMP, videoReader := moduleProviders("video", recorder)
	searchTP, searchMP, searchReader := moduleProviders("search", recorder)

	b := newTestBus(t, MemoryOptions{})
	video := Scoped(b, videoTP, videoMP)
	search := Scoped(b, searchTP, searchMP)

	done := make(chan struct{})
	require.NoError(t, search.Subscribe("streamy.video.published", "search",
		func(context.Context, Message) error {
			close(done)
			return nil
		}))

	require.NoError(
		t,
		video.Publish(t.Context(), "streamy.video.published", wrapperspb.String("v")),
	)
	<-done
	require.NoError(t, b.Close(t.Context()))

	var consumer sdktrace.ReadOnlySpan
	for _, s := range recorder.Ended() {
		if s.Name() == "process streamy.video.published" {
			consumer = s
		}
	}
	require.NotNil(t, consumer)
	name, _ := consumer.Resource().Set().Value("service.name")
	assert.Equal(t, "search", name.AsString(), "the consumer span is the subscriber's")

	assert.True(
		t,
		metricNames(t, videoReader)["streamy.bus.published"],
		"the publisher records the publish",
	)
	assert.False(t, metricNames(t, videoReader)["streamy.bus.delivered"])
	assert.True(
		t,
		metricNames(t, searchReader)["streamy.bus.delivered"],
		"the subscriber records the delivery",
	)
	assert.False(t, metricNames(t, searchReader)["streamy.bus.published"])
}

func TestScopedLeavesOtherBusesAlone(t *testing.T) {
	var other struct{ Bus }
	assert.Equal(t, Bus(other), Scoped(other, nil, nil))
}
