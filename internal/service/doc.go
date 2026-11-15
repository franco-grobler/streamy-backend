// Package service runs one module as a service of its own: the
// micro-services build's counterpart of cmd/monolith, shared by every
// cmd/<module> entrypoint.
//
// An entrypoint describes its module in a Spec, and its Build reads like the
// part of cmd/monolith/wire.go that constructs that module: the same
// configuration, the same platform.Deps, the same resilience policy around
// every port it consumes. Only the adapters differ. A consumed port is a gRPC
// client (Runtime.Conn) rather than the provider's own Port, a provided port
// is registered on a gRPC server (Runtime.GRPC), events travel over NATS
// JetStream, and tokens are verified against the key set auth publishes.
// The module cannot tell.
//
// Main implements two commands, as the monolith does: serve, the default,
// and migrate, which applies the module's migrations to its own database
// (streamy_<module> unless configured otherwise) and exits.
//
// Configuration is config/service.yaml, overridden by STREAMY_SERVICE_*.
// See docs/design/microservices.md.
package service
