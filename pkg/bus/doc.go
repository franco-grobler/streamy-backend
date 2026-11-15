// Package bus is the asynchronous half of inter-module communication: a
// module announces that something happened, and does not know or care who
// reacts.
//
// Two implementations satisfy Bus: Memory serves the monolith, and NATS, over
// NATS JetStream, serves micro-services. Both deliver at least once
// and in no promised order, so consumers must be idempotent; see
// docs/design/inter-module-communication.md. Modules do not usually publish
// directly: they write to their outbox in the same transaction as the state
// change, and the relay in pkg/outbox forwards the message here.
//
// Both record the same metrics and the same consumer span, differing only in
// messaging.system, so a measurement means the same thing in either build.
// NATS also implements BatchPublisher, which the relay uses to forward a
// whole claim of rows for one round trip to the broker.
package bus
