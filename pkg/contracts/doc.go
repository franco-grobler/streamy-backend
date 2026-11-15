// Package contracts holds the published surface of every module: the only
// thing one module may import from another.
//
// Each of the thirteen modules has a package here, pkg/contracts/<module>,
// holding:
//
//   - <module>.proto, the source of truth, in the proto package
//     streamy.<module>. It declares a gRPC service for the module's port, a
//     request and a response message per operation, and one message per event
//     the module publishes.
//   - <module>.pb.go and <module>_grpc.pb.go, generated from it by
//     `just gen-contracts` and committed, so that a build needs only Go.
//   - port.go, written by hand: the Port interface a consumer depends on, and
//     the subject constants the module publishes on.
//   - resilient.gen.go and grpc.gen.go, generated from port.go by
//     internal/tools/genports (run by `just gen-contracts`): the resilience
//     decorator every consumer wraps a Port in, and the Port served as, and
//     called over, the module's gRPC service (Register, NewServer, NewClient).
//
// A Port method has exactly the shape of the generated gRPC server method,
// Name(ctx, *NameRequest) (*NameResponse, error). The monolith satisfies a
// Port with a local adapter over the module's real service; the micro-services
// build satisfies it with a gRPC client, and serves it by wrapping the same
// service in the generated server. The module code is identical in both, which
// is the property the thesis comparison depends on. A module whose port is
// empty (playback, feed) has no Port, and feed, which also publishes nothing,
// has no .proto either.
//
// # Shapes
//
// Hydration ports take a slice of identifiers and return a map keyed by them,
// because a page of thirty cards must cost one call per provider rather than
// thirty. An identifier the provider cannot resolve is absent from the map, so
// one missing item degrades a page rather than failing it.
//
// Identifiers are UUID strings, timestamps are google.protobuf.Timestamp, and
// every enum has an UNSPECIFIED zero value so that a field the sender never set
// is distinguishable from a real state.
//
// An event's payload is named after its subject: streamy.video.published
// carries a VideoPublished, streamy.transcode.job.completed a
// TranscodeJobCompleted. Payloads are thin (identifiers and the minimum
// context a consumer needs to act), and a consumer that needs more calls the
// owning port. Where ordering matters the payload carries occurred_at, and a
// consumer compares it against what it stored rather than trusting arrival
// order. The event_id used for deduplication is not in the payload: it belongs
// to the bus envelope, which every subject shares.
//
// # Evolution
//
// These packages are the versioned artefact. A module may reshape its internal
// interfaces and schema whenever it likes; what is here is what other modules
// are entitled to rely on, so it changes only additively:
//
//   - A new field takes a new number and must be safe to leave unset, since
//     an old producer will not set it.
//   - A field number or name is never reused, and a field's meaning never
//     changes. A removed field is reserved, by number and by name.
//   - A new enum value must be safe for an old consumer to treat as unknown.
//   - A change that cannot be made additively gets a new method or subject,
//     suffixed v2, and both run until every consumer has moved. Nothing is
//     versioned until it needs to be, which keeps the common case readable.
//
// `buf breaking`, run against an earlier revision, checks the wire half of
// these rules mechanically. The other half, that a field's meaning is kept,
// is a matter for review.
//
// The packages do not import each other. A contract names another module's
// entities only by identifier, so the port graph, which the design requires
// to be acyclic, is visible in the consumers' imports and nowhere else, and
// the contracts themselves can never be what closes a cycle.
package contracts
