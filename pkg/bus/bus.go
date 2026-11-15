package bus

import (
	"context"
	"fmt"
	"time"
	"uuid"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/protobuf/proto"
)

// Message is one event as it travels between modules. The payload is the
// protobuf encoding of a message declared in pkg/contracts; the envelope
// carries what every event has regardless of its subject.
type Message struct {
	// ID is the event_id, a UUIDv7, so it doubles as a creation timestamp and
	// is what consumers record to drop redeliveries.
	ID uuid.UUID
	// Subject follows streamy.<module>.<entity>.<verb>.
	Subject string
	// OccurredAt is when the state change the event records was committed.
	// Consumers whose correctness depends on order compare it against what
	// they hold, because arrival order is not promised.
	OccurredAt time.Time
	// Data is the protobuf-encoded payload.
	Data []byte
	// Header carries transport metadata, chiefly the W3C traceparent of the
	// request that caused the event.
	Header map[string]string
	// Attempt is the delivery attempt, starting at 1. It is set by the bus on
	// delivery and ignored on publish.
	Attempt int
}

// Handler consumes one message. Returning an error asks for redelivery.
// Delivery is at-least-once and unordered, so a handler must be idempotent.
type Handler func(ctx context.Context, msg Message) error

// Publisher announces that something happened.
type Publisher interface {
	Publish(ctx context.Context, subject string, payload proto.Message) error
}

// Subscriber registers interest in a subject. Every group receives each
// message once; handlers sharing a group compete for it, which is how a
// scaled-out consumer avoids processing a message once per replica.
type Subscriber interface {
	Subscribe(subject string, group string, handler Handler) error
}

// Bus is both halves, plus the raw publish the outbox relay uses to forward a
// message whose envelope was fixed when it was written.
type Bus interface {
	Publisher
	Subscriber
	PublishMessage(ctx context.Context, msg Message) error
}

// BatchPublisher is what a bus offers when it can publish many messages for
// less than the cost of publishing them one at a time, as a broker client
// that pipelines its acknowledgements can. The outbox relay uses it when the
// bus has it, so a claim of rows costs one round trip rather than one per
// row; the in-memory bus has no such cost, and does not implement it.
type BatchPublisher interface {
	// PublishMessages publishes every message and returns, in the same
	// order, nil for each one the bus accepted and the error for each it
	// did not.
	PublishMessages(ctx context.Context, msgs []Message) []error
}

// Scoped returns b as one module uses it: the consumer spans of its
// subscriptions are started on tp, and the bus metrics of what it publishes
// and consumes are recorded on mp, so they carry that module's service.name.
// In micro-services the module's process owns its connection to the broker,
// and the same holds by construction. A bus that cannot attribute its
// telemetry is returned unchanged.
func Scoped(b Bus, tp trace.TracerProvider, mp metric.MeterProvider) Bus {
	if s, ok := b.(interface {
		Scoped(trace.TracerProvider, metric.MeterProvider) Bus
	}); ok {
		return s.Scoped(tp, mp)
	}

	return b
}

// DeadLetterSuffix is appended to a subject to name where exhausted messages
// go.
const DeadLetterSuffix = ".dlq"

// NewMessage builds the envelope for a payload published now, carrying the
// trace context of ctx so the consumer's span can link back to the producer.
func NewMessage(ctx context.Context, subject string, payload proto.Message) (Message, error) {
	data, err := proto.Marshal(payload)
	if err != nil {
		return Message{}, fmt.Errorf("bus: encode %s: %w", subject, err)
	}

	header := map[string]string{}
	otel.GetTextMapPropagator().Inject(ctx, propagation.MapCarrier(header))

	return Message{
		ID:         uuid.NewV7(),
		Subject:    subject,
		OccurredAt: time.Now().UTC(),
		Data:       data,
		Header:     header,
	}, nil
}

// Decode unmarshals a message's payload into a new T.
func Decode[T any, PT interface {
	*T
	proto.Message
}](msg Message) (PT, error) {
	dst := PT(new(T))
	if err := proto.Unmarshal(msg.Data, dst); err != nil {
		return nil, fmt.Errorf("bus: decode %s: %w", msg.Subject, err)
	}

	return dst, nil
}

// On adapts a typed handler to a Handler, decoding the payload first. A
// payload that does not decode is never going to, so it is reported as
// permanent rather than retried.
func On[T any, PT interface {
	*T
	proto.Message
}](handle func(ctx context.Context, msg Message, payload PT) error) Handler {
	return func(ctx context.Context, msg Message) error {
		payload, err := Decode[T, PT](msg)
		if err != nil {
			return Permanent(err)
		}

		return handle(ctx, msg, payload)
	}
}

// permanentError marks a failure that redelivery cannot fix.
type permanentError struct{ err error }

func (p permanentError) Error() string { return p.err.Error() }
func (p permanentError) Unwrap() error { return p.err }

// Permanent wraps err so the bus dead-letters the message immediately rather
// than spending its remaining attempts.
func Permanent(err error) error {
	if err == nil {
		return nil
	}

	return permanentError{err: err}
}
