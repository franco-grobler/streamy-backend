// Package rpc is the gRPC plumbing every service in the micro-services build
// shares: the server a module's port is served on, and the connection a
// module's consumers call it over.
//
// The adapters between a contract's Port and its gRPC service are generated
// into each pkg/contracts/<module> package (grpc.gen.go). This package only
// decides how the bytes move, identically for every port:
//
//   - Both ends record through otelgrpc on the providers of the module at
//     that end, so a call is a client span in the caller's service and a
//     server span in the provider's, continuing the caller's trace.
//   - A client resolves its target to every address behind it and balances
//     calls round robin over them. gRPC's default would send every call to
//     the first address, so replicas behind a headless Service would add no
//     capacity.
//   - A server ages each connection out after MaxConnectionAge, which makes
//     clients re-resolve and start calling replicas added since they
//     connected.
//
// Deadlines, retries and the circuit breaker are not here: they are the
// resilience policy every consumer wraps a port in, in both builds.
package rpc
